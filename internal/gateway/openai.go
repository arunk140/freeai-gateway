package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Provider is one keyless upstream. Providers are independent: each has its
// own model catalog, timeout and circuit breaker.
type Provider interface {
	ID() string
	Kind() string
	BaseURL() string
	Timeout() time.Duration
	DefaultModel() string
	Models() []ModelInfo
	OwnsModel(model string) bool
	CandidateModels(requested string) []string
	Probe(ctx context.Context) ([]ModelInfo, error)
	Chat(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError)
	OpenStream(ctx context.Context, req *ChatRequest, model string, timeout time.Duration) (*Stream, *AttemptError)
}

type openAIProviderConfig struct {
	id               string
	baseURL          string
	apiKey           string
	defaultModel     string
	staticModels     []ModelInfo
	timeout          time.Duration
	parseModels      func(data []byte, providerID string) ([]ModelInfo, error)
	selectCandidates func(p *OpenAIProvider, requested string) []string
	extraHeaders     map[string]string
}

// OpenAIProvider adapts an OpenAI-compatible /chat/completions endpoint.
type OpenAIProvider struct {
	id           string
	baseURL      string
	apiKey       string
	defaultModel string
	staticModels []ModelInfo
	timeout      time.Duration
	client       *http.Client
	parseModels  func(data []byte, providerID string) ([]ModelInfo, error)
	selectFn     func(p *OpenAIProvider, requested string) []string
	extraHeaders map[string]string

	mu            sync.RWMutex
	models        []ModelInfo
	modelsUpdated time.Time
}

func newOpenAIProvider(cfg openAIProviderConfig, client *http.Client) *OpenAIProvider {
	if cfg.timeout <= 0 {
		cfg.timeout = 60 * time.Second
	}
	if cfg.parseModels == nil {
		cfg.parseModels = parseGenericModels
	}
	if cfg.selectCandidates == nil {
		cfg.selectCandidates = defaultSelectCandidates
	}
	staticCopy := append([]ModelInfo(nil), cfg.staticModels...)
	return &OpenAIProvider{
		id:           cfg.id,
		baseURL:      strings.TrimRight(cfg.baseURL, "/"),
		apiKey:       cfg.apiKey,
		defaultModel: cfg.defaultModel,
		staticModels: staticCopy,
		timeout:      cfg.timeout,
		client:       client,
		parseModels:  cfg.parseModels,
		selectFn:     cfg.selectCandidates,
		extraHeaders: cfg.extraHeaders,
		models:       append([]ModelInfo(nil), staticCopy...),
	}
}

func (p *OpenAIProvider) ID() string             { return p.id }
func (p *OpenAIProvider) Kind() string           { return "openai" }
func (p *OpenAIProvider) BaseURL() string        { return p.baseURL }
func (p *OpenAIProvider) Timeout() time.Duration { return p.timeout }

func (p *OpenAIProvider) DefaultModel() string {
	if p.defaultModel != "" {
		return p.defaultModel
	}
	models := p.Models()
	if len(models) > 0 {
		return models[0].ID
	}
	return ""
}

func (p *OpenAIProvider) Models() []ModelInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]ModelInfo, len(p.models))
	copy(out, p.models)
	return out
}

func (p *OpenAIProvider) setModels(models []ModelInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.models = append([]ModelInfo(nil), models...)
	p.modelsUpdated = time.Now()
}

func (p *OpenAIProvider) ModelsUpdated() time.Time {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.modelsUpdated
}

func (p *OpenAIProvider) OwnsModel(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" || strings.EqualFold(model, "auto") || strings.EqualFold(model, "gateway") {
		return false
	}
	if model == p.defaultModel {
		return true
	}
	for _, m := range p.Models() {
		if m.ID == model {
			return true
		}
	}
	for _, m := range p.staticModels {
		if m.ID == model {
			return true
		}
	}
	return false
}

func (p *OpenAIProvider) CandidateModels(requested string) []string {
	if p.selectFn != nil {
		return p.selectFn(p, requested)
	}
	return defaultSelectCandidates(p, requested)
}

func defaultSelectCandidates(p *OpenAIProvider, requested string) []string {
	requested = strings.TrimSpace(requested)
	if requested != "" && !strings.EqualFold(requested, "auto") {
		return []string{requested}
	}
	if def := p.DefaultModel(); def != "" {
		return []string{def}
	}
	return nil
}

func (p *OpenAIProvider) endpoint(path string) string {
	return p.baseURL + path
}

func (p *OpenAIProvider) newRequest(ctx context.Context, method, url string, body []byte, accept string) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "freeai-gateway/1.0")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	for k, v := range p.extraHeaders {
		req.Header.Set(k, v)
	}
	return req, nil
}

// Probe refreshes the provider's live model catalog from GET /models.
func (p *OpenAIProvider) Probe(ctx context.Context) ([]ModelInfo, error) {
	req, err := p.newRequest(ctx, http.MethodGet, p.endpoint("/models"), nil, "application/json")
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("models request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("models body read failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("models endpoint HTTP %d: %s", resp.StatusCode, extractErrorMessage(body))
	}
	models, err := p.parseModels(body, p.id)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("models endpoint returned no usable models")
	}
	p.setModels(models)
	return models, nil
}

func (p *OpenAIProvider) buildBody(req *ChatRequest, model string, stream bool) ([]byte, error) {
	body := cloneMap(req.Raw)
	body["model"] = model
	if stream {
		body["stream"] = true
	} else {
		delete(body, "stream")
		delete(body, "stream_options")
	}
	return json.Marshal(body)
}

// Chat performs one non-streaming attempt.
func (p *OpenAIProvider) Chat(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError) {
	body, err := p.buildBody(req, model, false)
	if err != nil {
		return nil, &AttemptError{Kind: "internal", Message: "failed to encode request: " + err.Error()}
	}
	httpReq, err := p.newRequest(ctx, http.MethodPost, p.endpoint("/chat/completions"), body, "application/json")
	if err != nil {
		return nil, &AttemptError{Kind: "internal", Message: err.Error()}
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, p.requestError(ctx, err, false)
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if readErr != nil {
		return nil, p.requestError(ctx, readErr, false)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &AttemptError{
			Kind:       "http",
			Status:     resp.StatusCode,
			Message:    extractErrorMessage(data),
			RetryAfter: parseRetryAfter(resp.Header, time.Now()),
		}
	}
	m, derr := decodeJSONMap(data)
	if derr != nil {
		return nil, &AttemptError{Kind: "parse", Message: "invalid JSON response: " + derr.Error()}
	}
	actual, aerr := normalizeCompletion(m, model, time.Now())
	if aerr != nil {
		return nil, aerr
	}
	return &ChatResult{Completion: m, Model: actual}, nil
}

func (p *OpenAIProvider) requestError(ctx context.Context, err error, timedOut bool) *AttemptError {
	if timedOut || errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &AttemptError{Kind: "timeout", Message: "upstream request timed out"}
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return &AttemptError{Kind: "canceled", Message: "request canceled"}
	}
	return &AttemptError{Kind: "network", Message: "upstream request failed: " + err.Error()}
}

// OpenStream starts a streaming attempt. It reads until the first meaningful
// chunk so that a broken upstream can still be failed over before anything is
// written to the client.
func (p *OpenAIProvider) OpenStream(ctx context.Context, req *ChatRequest, model string, timeout time.Duration) (*Stream, *AttemptError) {
	attemptCtx, cancel := context.WithCancel(ctx)
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		timedOut.Store(true)
		cancel()
	})
	fail := func(aerr *AttemptError) (*Stream, *AttemptError) {
		timer.Stop()
		cancel()
		return nil, aerr
	}

	body, err := p.buildBody(req, model, true)
	if err != nil {
		return fail(&AttemptError{Kind: "internal", Message: "failed to encode request: " + err.Error()})
	}
	httpReq, err := p.newRequest(attemptCtx, http.MethodPost, p.endpoint("/chat/completions"), body, "text/event-stream")
	if err != nil {
		return fail(&AttemptError{Kind: "internal", Message: err.Error()})
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return fail(p.requestError(attemptCtx, err, timedOut.Load()))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return fail(&AttemptError{
			Kind:       "http",
			Status:     resp.StatusCode,
			Message:    extractErrorMessage(data),
			RetryAfter: parseRetryAfter(resp.Header, time.Now()),
		})
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(contentType, "text/event-stream") {
		// Some gateways ignore "stream": if they return a complete JSON
		// completion, synthesize an OpenAI SSE stream from it.
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			return fail(p.requestError(attemptCtx, readErr, timedOut.Load()))
		}
		if timedOut.Load() {
			return fail(&AttemptError{Kind: "timeout", Message: "upstream timed out before responding"})
		}
		m, derr := decodeJSONMap(data)
		if derr != nil {
			return fail(&AttemptError{Kind: "parse", Message: "invalid JSON response: " + derr.Error()})
		}
		actual, aerr := normalizeCompletion(m, model, time.Now())
		if aerr != nil {
			return fail(aerr)
		}
		timer.Stop()
		cancel()
		return &Stream{
			ProviderID: p.id,
			Model:      actual,
			Initial:    synthStreamEvents(m),
			closeFn:    func() error { return nil },
		}, nil
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 8<<20)

	var initial [][]byte
	meaningfulSeen := false
	finished := false
	actualModel := model

	nextEvent := func() ([]byte, bool, *AttemptError) {
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, ":") {
				continue
			}
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			if payload == "[DONE]" {
				return []byte("data: [DONE]\n\n"), true, nil
			}
			m, derr := decodeJSONMap([]byte(payload))
			if derr != nil {
				return nil, false, &AttemptError{Kind: "parse", Message: "invalid SSE chunk: " + derr.Error()}
			}
			delete(m, "related_apis")
			if served, _ := m["model"].(string); strings.TrimSpace(served) != "" {
				actualModel = served
			} else {
				m["model"] = model
			}
			if errVal, ok := m["error"]; ok && errVal != nil {
				return nil, false, &AttemptError{Kind: "upstream", Message: extractErrFromAny(errVal)}
			}
			if s, _ := m["id"].(string); strings.TrimSpace(s) == "" {
				m["id"] = randomID("chatcmpl-", 24)
			}
			if _, ok := m["created"]; !ok {
				m["created"] = time.Now().Unix()
			}
			m["object"] = "chat.completion.chunk"
			meaningful := chunkHasOutput(m)
			if meaningful {
				meaningfulSeen = true
			}
			b, merr := json.Marshal(m)
			if merr != nil {
				return nil, false, &AttemptError{Kind: "parse", Message: "failed to encode SSE chunk: " + merr.Error()}
			}
			ev := sseData(b)
			if !meaningfulSeen {
				if chunkIsFinishOnly(m) {
					continue
				}
				initial = append(initial, ev)
				continue
			}
			return ev, false, nil
		}
		if serr := scanner.Err(); serr != nil {
			return nil, false, &AttemptError{Kind: "stream", Message: serr.Error()}
		}
		return nil, true, nil
	}

	var first []byte
	for {
		ev, done, aerr := nextEvent()
		if aerr != nil {
			resp.Body.Close()
			return fail(aerr)
		}
		if done {
			resp.Body.Close()
			return fail(&AttemptError{Kind: "empty", Message: "upstream closed the stream without content"})
		}
		if ev != nil {
			first = ev
			break
		}
	}
	if !timer.Stop() {
		resp.Body.Close()
		cancel()
		return nil, &AttemptError{Kind: "timeout", Message: "upstream timed out before the first token"}
	}
	if timedOut.Load() {
		resp.Body.Close()
		cancel()
		return nil, &AttemptError{Kind: "timeout", Message: "upstream timed out before the first token"}
	}

	initial = append(initial, first)
	next := func() ([]byte, error) {
		if finished {
			return nil, io.EOF
		}
		ev, done, aerr := nextEvent()
		if aerr != nil {
			finished = true
			return nil, errors.New(aerr.Message)
		}
		if done {
			finished = true
			return nil, io.EOF
		}
		if isDoneEvent(ev) {
			finished = true
		}
		return ev, nil
	}
	closeFn := func() error {
		finished = true
		timer.Stop()
		cancel()
		return resp.Body.Close()
	}
	return &Stream{
		ProviderID: p.id,
		Model:      actualModel,
		Initial:    initial,
		next:       next,
		closeFn:    closeFn,
	}, nil
}

// chunkHasOutput reports whether a streaming chunk delta contains real output.
func chunkHasOutput(m map[string]any) bool {
	choices, _ := m["choices"].([]any)
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if delta, ok := cm["delta"].(map[string]any); ok && messageHasOutput(delta) {
			return true
		}
	}
	return false
}

// chunkIsFinishOnly reports whether a chunk only carries finish_reason/usage.
func chunkIsFinishOnly(m map[string]any) bool {
	choices, _ := m["choices"].([]any)
	if len(choices) == 0 {
		return true
	}
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if delta, ok := cm["delta"].(map[string]any); ok && messageHasOutput(delta) {
			return false
		}
		if fr, ok := cm["finish_reason"]; !ok || fr == nil || fr == "" {
			if delta, ok := cm["delta"].(map[string]any); ok && len(delta) > 0 {
				return false
			}
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Model list parsing and provider-specific selection
// ---------------------------------------------------------------------------

func modelsFromIDs(providerID string, ids ...string) []ModelInfo {
	now := time.Now().Unix()
	out := make([]ModelInfo, 0, len(ids))
	for _, id := range ids {
		out = append(out, newModelInfo(id, providerID, now))
	}
	return out
}

func parseGenericModels(data []byte, providerID string) ([]ModelInfo, error) {
	var root struct {
		Data []struct {
			ID      string `json:"id"`
			Created int64  `json:"created"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("invalid models JSON: %w", err)
	}
	out := make([]ModelInfo, 0, len(root.Data))
	for _, m := range root.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		mi := newModelInfo(id, providerID, m.Created)
		if mi.Created <= 0 || mi.Created > time.Now().Add(24*time.Hour).Unix() {
			mi.Created = time.Now().Unix()
		}
		out = append(out, mi)
	}
	return out, nil
}

func parseHordeModels(data []byte, providerID string) ([]ModelInfo, error) {
	var root struct {
		Data []struct {
			ID      string `json:"id"`
			Created int64  `json:"created"`
			XHorde  *struct {
				Workers int     `json:"workers"`
				Queued  float64 `json:"queued"`
			} `json:"x_horde"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("invalid AI Horde models JSON: %w", err)
	}
	out := make([]ModelInfo, 0, len(root.Data))
	for _, m := range root.Data {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		mi := newModelInfo(m.ID, providerID, m.Created)
		if mi.Created <= 0 || mi.Created > time.Now().Add(24*time.Hour).Unix() {
			mi.Created = time.Now().Unix()
		}
		if m.XHorde != nil {
			mi.Workers = m.XHorde.Workers
			mi.Queued = m.XHorde.Queued
		}
		out = append(out, mi)
	}
	return out, nil
}

func parseKiloModels(data []byte, providerID string) ([]ModelInfo, error) {
	var root struct {
		Data []struct {
			ID      string `json:"id"`
			Created int64  `json:"created"`
			IsFree  bool   `json:"isFree"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("invalid Kilo models JSON: %w", err)
	}
	out := make([]ModelInfo, 0, len(root.Data))
	for _, m := range root.Data {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		if !m.IsFree && !strings.HasSuffix(m.ID, ":free") && m.ID != "kilo-auto/free" {
			continue
		}
		out = append(out, newModelInfo(m.ID, providerID, m.Created))
	}
	return out, nil
}

func parseBlockRunModels(data []byte, providerID string) ([]ModelInfo, error) {
	var root struct {
		Data []struct {
			ID          string `json:"id"`
			Created     int64  `json:"created"`
			BillingMode string `json:"billing_mode"`
			Pricing     *struct {
				Input  *float64 `json:"input"`
				Output *float64 `json:"output"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("invalid BlockRun models JSON: %w", err)
	}
	out := make([]ModelInfo, 0, len(root.Data))
	for _, m := range root.Data {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		free := m.BillingMode == "free" ||
			(m.Pricing != nil && m.Pricing.Input != nil && m.Pricing.Output != nil &&
				*m.Pricing.Input == 0 && *m.Pricing.Output == 0)
		if !free {
			continue
		}
		out = append(out, newModelInfo(m.ID, providerID, m.Created))
	}
	return out, nil
}

func allowlistParser(allow map[string]bool) func([]byte, string) ([]ModelInfo, error) {
	return func(data []byte, providerID string) ([]ModelInfo, error) {
		models, err := parseGenericModels(data, providerID)
		if err != nil {
			return nil, err
		}
		out := make([]ModelInfo, 0, len(models))
		for _, m := range models {
			if allow[m.ID] {
				out = append(out, m)
			}
		}
		return out, nil
	}
}

func prefixParser(prefix string) func([]byte, string) ([]ModelInfo, error) {
	return func(data []byte, providerID string) ([]ModelInfo, error) {
		models, err := parseGenericModels(data, providerID)
		if err != nil {
			return nil, err
		}
		out := make([]ModelInfo, 0, len(models))
		for _, m := range models {
			if strings.HasPrefix(m.ID, prefix) {
				out = append(out, m)
			}
		}
		return out, nil
	}
}

func staticParser(static []ModelInfo) func([]byte, string) ([]ModelInfo, error) {
	return func(_ []byte, _ string) ([]ModelInfo, error) {
		return append([]ModelInfo(nil), static...), nil
	}
}

func hordeCandidates(p *OpenAIProvider, requested string) []string {
	requested = strings.TrimSpace(requested)
	if strings.EqualFold(requested, "auto") {
		requested = ""
	}
	type ranked struct {
		id      string
		workers int
		queued  float64
		score   int
	}
	var candidates []ranked
	for _, m := range p.Models() {
		if m.Workers <= 0 {
			continue
		}
		candidates = append(candidates, ranked{id: m.ID, workers: m.Workers, queued: m.Queued, score: uncensoredScore(m.ID)})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].queued != candidates[j].queued {
			return candidates[i].queued < candidates[j].queued
		}
		if candidates[i].workers != candidates[j].workers {
			return candidates[i].workers > candidates[j].workers
		}
		return candidates[i].id < candidates[j].id
	})

	out := make([]string, 0, 3)
	seen := map[string]bool{}
	add := func(id string) {
		if id == "" || seen[id] || len(out) >= 2 {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	if requested != "" && requested != "auto" {
		add(requested)
	}
	for _, c := range candidates {
		add(c.id)
	}
	if len(out) == 0 {
		for _, m := range p.staticModels {
			add(m.ID)
		}
	}
	return out
}

func uncensoredScore(id string) int {
	l := strings.ToLower(id)
	score := 0
	for _, kw := range []string{
		"heretic", "uncensored", "abliterat", "derestrict", "dolphin",
		"stheno", "lunaris", "miqu", "magnum", "lumimaid", "skyfall",
		"meromero", "roleplay", "nox", "the-drummer", "thedrummer",
	} {
		if strings.Contains(l, kw) {
			score++
		}
	}
	return score
}
