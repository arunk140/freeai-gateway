package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Gradio (Hugging Face Spaces) adapter. Public Spaces have no API key but are
// not OpenAI-compatible: they are called through /gradio_api/call/<endpoint>
// and the result is read from a Server-Sent Events stream. The request must
// include a session_hash (Gradio 5+ rejects calls without one).

const (
	gradioArgMessage     = "message"
	gradioArgSystem      = "system_prompt"
	gradioArgTemperature = "temperature"
	gradioArgTopP        = "top_p"
	gradioArgMaxTokens   = "max_tokens"
)

type gradioArgSpec struct {
	Kind     string
	Type     string // "string" | "number" | "int"
	Default  any
	MinFloat float64
	MaxFloat float64
	MinInt   int
	MaxInt   int
}

type gradioSpaceSpec struct {
	Slug string // "owner/space"
	API  string // "/respond"
	Args []gradioArgSpec
}

type GradioSpace struct {
	spec             gradioSpaceSpec
	subdomain        string
	subdomainFromAPI bool
	available        bool
}

type GradioProvider struct {
	id      string
	timeout time.Duration
	client  *http.Client
	mu      sync.RWMutex
	spaces  []*GradioSpace

	// Injectable for tests; default to the real Hugging Face endpoints.
	hfAPIBase    string
	spaceBaseURL func(subdomain string) string
}

func newGradioProvider(id string, timeout time.Duration, specs []gradioSpaceSpec, client *http.Client) *GradioProvider {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	spaces := make([]*GradioSpace, 0, len(specs))
	for _, spec := range specs {
		spaces = append(spaces, &GradioSpace{spec: spec})
	}
	return &GradioProvider{
		id:           id,
		timeout:      timeout,
		client:       client,
		spaces:       spaces,
		hfAPIBase:    "https://huggingface.co",
		spaceBaseURL: func(subdomain string) string { return "https://" + subdomain + ".hf.space" },
	}
}

func (p *GradioProvider) ID() string             { return p.id }
func (p *GradioProvider) Kind() string           { return "gradio" }
func (p *GradioProvider) BaseURL() string        { return "https://huggingface.co/spaces" }
func (p *GradioProvider) Timeout() time.Duration { return p.timeout }

func gradioModelID(slug string) string { return "hf/" + slug }

func (p *GradioProvider) Models() []ModelInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]ModelInfo, 0, len(p.spaces))
	for _, s := range p.spaces {
		out = append(out, newModelInfo(gradioModelID(s.spec.Slug), p.id, time.Now().Unix()))
	}
	return out
}

func (p *GradioProvider) DefaultModel() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.spaces) == 0 {
		return ""
	}
	return gradioModelID(p.spaces[0].spec.Slug)
}

func (p *GradioProvider) OwnsModel(model string) bool {
	_, ok := p.spaceForModel(model)
	return ok
}

func (p *GradioProvider) CandidateModels(requested string) []string {
	requested = strings.TrimSpace(requested)
	if requested != "" && !strings.EqualFold(requested, "auto") {
		return []string{requested}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.spaces))
	for _, s := range p.spaces {
		out = append(out, gradioModelID(s.spec.Slug))
	}
	return out
}

// Probe checks each Space's Gradio info endpoint and resolves its hf.space
// subdomain. The provider is healthy if at least one Space is reachable.
func (p *GradioProvider) Probe(ctx context.Context) ([]ModelInfo, error) {
	p.mu.RLock()
	spaces := append([]*GradioSpace(nil), p.spaces...)
	p.mu.RUnlock()

	var errs []string
	reachable := 0
	for _, space := range spaces {
		if err := p.probeSpace(ctx, space); err != nil {
			p.markSpace(space, false, "")
			errs = append(errs, space.spec.Slug+": "+err.Error())
			continue
		}
		reachable++
	}
	if reachable == 0 {
		return nil, fmt.Errorf("no reachable Spaces: %s", strings.Join(errs, "; "))
	}
	return p.Models(), nil
}

func (p *GradioProvider) probeSpace(ctx context.Context, space *GradioSpace) error {
	sub, err := p.resolveSubdomain(ctx, space)
	if err != nil {
		return err
	}
	url := p.spaceBaseURL(sub) + "/gradio_api/info"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "freeai-gateway/1.0")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("info HTTP %d: %s", resp.StatusCode, extractErrorMessage(body))
	}
	var info struct {
		NamedEndpoints map[string]any `json:"named_endpoints"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return fmt.Errorf("invalid Gradio info JSON: %w", err)
	}
	if _, ok := info.NamedEndpoints[space.spec.API]; !ok {
		return fmt.Errorf("endpoint %s not found", space.spec.API)
	}
	p.markSpace(space, true, sub)
	return nil
}

func (p *GradioProvider) markSpace(space *GradioSpace, available bool, subdomain string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	space.available = available
	if subdomain != "" {
		space.subdomain = subdomain
	}
}

func (p *GradioProvider) spaceForModel(model string) (*GradioSpace, bool) {
	model = strings.TrimSpace(model)
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, s := range p.spaces {
		if model == gradioModelID(s.spec.Slug) || model == s.spec.Slug {
			return s, true
		}
	}
	return nil, false
}

func (p *GradioProvider) ensureSpace(model string) (*GradioSpace, *AttemptError) {
	model = strings.TrimSpace(model)
	p.mu.RLock()
	for _, s := range p.spaces {
		if model == gradioModelID(s.spec.Slug) || model == s.spec.Slug {
			p.mu.RUnlock()
			return s, nil
		}
	}
	first := (*GradioSpace)(nil)
	if len(p.spaces) > 0 {
		first = p.spaces[0]
	}
	p.mu.RUnlock()
	if first == nil {
		return nil, &AttemptError{Kind: "gradio", Message: "no Hugging Face Spaces configured"}
	}
	return first, nil
}

// resolveSubdomain asks the HF API for the Space subdomain (authoritative),
// falling back to the documented slug→subdomain transformation.
func (p *GradioProvider) resolveSubdomain(ctx context.Context, space *GradioSpace) (string, error) {
	p.mu.RLock()
	sub := space.subdomain
	fromAPI := space.subdomainFromAPI
	p.mu.RUnlock()
	if sub != "" && fromAPI {
		return sub, nil
	}

	url := strings.TrimRight(p.hfAPIBase, "/") + "/api/spaces/" + space.spec.Slug
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err == nil {
		req.Header.Set("User-Agent", "freeai-gateway/1.0")
		resp, reqErr := p.client.Do(req)
		if reqErr == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var meta struct {
					Subdomain string `json:"subdomain"`
				}
				if json.Unmarshal(body, &meta) == nil && strings.TrimSpace(meta.Subdomain) != "" {
					p.mu.Lock()
					space.subdomain = meta.Subdomain
					space.subdomainFromAPI = true
					p.mu.Unlock()
					return meta.Subdomain, nil
				}
			}
		}
	}

	derived := deriveSpaceSubdomain(space.spec.Slug)
	if derived == "" {
		return "", fmt.Errorf("could not resolve subdomain for %s", space.spec.Slug)
	}
	p.mu.Lock()
	space.subdomain = derived
	space.subdomainFromAPI = false
	p.mu.Unlock()
	return derived, nil
}

func deriveSpaceSubdomain(slug string) string {
	s := strings.ToLower(strings.TrimSpace(slug))
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, ".", "-")
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
		if ok {
			b.WriteRune(r)
			lastDash = r == '-'
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// Chat maps an OpenAI conversation onto the Space's Gradio inputs.
func (p *GradioProvider) Chat(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError) {
	space, aerr := p.ensureSpace(model)
	if aerr != nil {
		return nil, aerr
	}
	system, message := req.promptForGradio()
	if strings.TrimSpace(message) == "" {
		return nil, &AttemptError{Kind: "gradio", Message: "no prompt text to send to the Space"}
	}
	data := buildGradioArgs(space.spec, system, message, req)

	sub, err := p.resolveSubdomain(ctx, space)
	if err != nil {
		return nil, &AttemptError{Kind: "gradio", Message: err.Error()}
	}
	result, aerr := p.call(ctx, sub, space.spec.API, data)
	if aerr != nil {
		return nil, aerr
	}
	text, err := extractGradioText(result)
	if err != nil {
		return nil, &AttemptError{Kind: "empty", Message: err.Error()}
	}
	comp := synthCompletion(model, text, time.Now())
	return &ChatResult{Completion: comp, Model: model}, nil
}

// OpenStream runs the Space request and synthesizes an OpenAI SSE stream from
// its single response.
func (p *GradioProvider) OpenStream(ctx context.Context, req *ChatRequest, model string, timeout time.Duration) (*Stream, *AttemptError) {
	streamCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, aerr := p.Chat(streamCtx, req, model)
	if aerr != nil {
		return nil, aerr
	}
	return &Stream{
		ProviderID: p.id,
		Model:      model,
		Initial:    synthStreamEvents(result.Completion),
		closeFn:    func() error { return nil },
	}, nil
}

func buildGradioArgs(spec gradioSpaceSpec, system, message string, req *ChatRequest) []any {
	values := map[string]any{}
	for _, arg := range spec.Args {
		switch arg.Kind {
		case gradioArgMessage:
			values[arg.Kind] = message
		case gradioArgSystem:
			v := system
			if strings.TrimSpace(v) == "" {
				if def, ok := arg.Default.(string); ok {
					v = def
				}
			}
			values[arg.Kind] = v
		case gradioArgTemperature:
			v := arg.DefaultFloat()
			if req.Temperature != nil {
				v = *req.Temperature
			}
			values[arg.Kind] = clampFloat(v, arg.MinFloat, arg.MaxFloat)
		case gradioArgTopP:
			v := arg.DefaultFloat()
			if req.TopP != nil {
				v = *req.TopP
			}
			values[arg.Kind] = clampFloat(v, arg.MinFloat, arg.MaxFloat)
		case gradioArgMaxTokens:
			v := req.MaxTokens
			if v <= 0 {
				if n, ok := arg.Default.(int); ok {
					v = n
				} else {
					v = 1024
				}
			}
			if arg.MinInt > 0 && v < arg.MinInt {
				v = arg.MinInt
			}
			if arg.MaxInt > 0 && v > arg.MaxInt {
				v = arg.MaxInt
			}
			values[arg.Kind] = v
		}
	}
	out := make([]any, 0, len(spec.Args))
	for _, arg := range spec.Args {
		out = append(out, values[arg.Kind])
	}
	return out
}

func (a gradioArgSpec) DefaultFloat() float64 {
	if f, ok := a.Default.(float64); ok {
		return f
	}
	if i, ok := a.Default.(int); ok {
		return float64(i)
	}
	return 0
}

func clampFloat(v, min, max float64) float64 {
	if min != 0 && v < min {
		return min
	}
	if max != 0 && v > max {
		return max
	}
	return v
}

// call performs the Gradio POST + SSE GET protocol and returns the final value.
func (p *GradioProvider) call(ctx context.Context, subdomain, api string, data []any) (any, *AttemptError) {
	callURL := p.spaceBaseURL(subdomain) + "/gradio_api/call" + api
	payload, err := json.Marshal(map[string]any{
		"data":         data,
		"session_hash": randomSessionHash(),
	})
	if err != nil {
		return nil, &AttemptError{Kind: "gradio", Message: "failed to encode Gradio request: " + err.Error()}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, callURL, bytes.NewReader(payload))
	if err != nil {
		return nil, &AttemptError{Kind: "gradio", Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "freeai-gateway/1.0")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, p.gradioError(ctx, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if readErr != nil {
		return nil, p.gradioError(ctx, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &AttemptError{Kind: "http", Status: resp.StatusCode, Message: extractErrorMessage(body)}
	}
	var started struct {
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(body, &started); err != nil || strings.TrimSpace(started.EventID) == "" {
		return nil, &AttemptError{Kind: "gradio", Message: "Gradio call did not return an event_id: " + extractErrorMessage(body)}
	}

	getURL := callURL + "/" + started.EventID
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, getURL, nil)
	if err != nil {
		return nil, &AttemptError{Kind: "gradio", Message: err.Error()}
	}
	req2.Header.Set("Accept", "text/event-stream")
	req2.Header.Set("User-Agent", "freeai-gateway/1.0")
	resp2, err := p.client.Do(req2)
	if err != nil {
		return nil, p.gradioError(ctx, err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode < 200 || resp2.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp2.Body, 64<<10))
		return nil, &AttemptError{Kind: "http", Status: resp2.StatusCode, Message: extractErrorMessage(b)}
	}

	scanner := bufio.NewScanner(resp2.Body)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	var eventName string
	var dataLines []string

	dispatch := func() (any, bool, *AttemptError) {
		if len(dataLines) == 0 {
			return nil, false, nil
		}
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		eventName = strings.TrimSpace(eventName)
		switch eventName {
		case "error":
			var v any
			if json.Unmarshal([]byte(raw), &v) != nil {
				v = raw
			}
			msg := strings.TrimSpace(extractErrFromAny(v))
			if msg == "" {
				msg = "Gradio Space reported an error (no details)"
			}
			return nil, true, &AttemptError{Kind: "gradio", Message: msg}
		case "complete":
			var v any
			if err := json.Unmarshal([]byte(raw), &v); err != nil {
				return nil, true, &AttemptError{Kind: "parse", Message: "invalid Gradio result: " + err.Error()}
			}
			return v, true, nil
		case "process_completed":
			var v struct {
				Success bool `json:"success"`
				Output  struct {
					Data []any `json:"data"`
				} `json:"output"`
				Error any `json:"error"`
			}
			if err := json.Unmarshal([]byte(raw), &v); err != nil {
				return nil, true, &AttemptError{Kind: "parse", Message: "invalid Gradio result: " + err.Error()}
			}
			if !v.Success {
				msg := strings.TrimSpace(extractErrFromAny(v.Error))
				if msg == "" {
					msg = "Gradio process failed"
				}
				return nil, true, &AttemptError{Kind: "gradio", Message: msg}
			}
			return v.Output.Data, true, nil
		default:
			// "generating", "heartbeat", "process_generating", ...
			return nil, false, nil
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, ":") {
			continue
		}
		if line == "" {
			result, final, aerr := dispatch()
			eventName = ""
			dataLines = nil
			if aerr != nil {
				return nil, aerr
			}
			if final {
				return result, nil
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "event:"):
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, p.gradioError(ctx, err)
	}
	// Process a final event if the stream did not end with a blank line.
	if result, final, aerr := dispatch(); aerr != nil {
		return nil, aerr
	} else if final {
		return result, nil
	}
	return nil, &AttemptError{Kind: "gradio", Message: "Gradio stream ended without a result"}
}

func (p *GradioProvider) gradioError(ctx context.Context, err error) *AttemptError {
	if ctx.Err() != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return &AttemptError{Kind: "timeout", Message: "Hugging Face Space request timed out"}
		}
		return &AttemptError{Kind: "canceled", Message: "request canceled"}
	}
	return &AttemptError{Kind: "network", Message: "Hugging Face Space request failed: " + err.Error()}
}

func extractGradioText(result any) (string, error) {
	switch v := result.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return v, nil
		}
	case []any:
		for _, item := range v {
			if s, err := extractGradioText(item); err == nil {
				return s, nil
			}
		}
	case map[string]any:
		for _, key := range []string{"text", "content", "response", "message", "output", "result"} {
			if child, ok := v[key]; ok {
				if s, err := extractGradioText(child); err == nil {
					return s, nil
				}
			}
		}
	}
	return "", fmt.Errorf("Gradio Space returned no text")
}
