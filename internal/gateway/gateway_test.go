package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"freeai-gateway/internal/config"
)

func testGateway(providers ...Provider) *Gateway {
	cfg := config.Config{
		APIKey:             "test-token",
		ChatBodyLimit:      1 << 20,
		CircuitThreshold:   1,
		CircuitCooldown:    time.Minute,
		CircuitMaxCooldown: time.Minute,
	}
	g := &Gateway{
		cfg:       cfg,
		logger:    NewLogger("error"),
		providers: providers,
		breakers:  make(map[string]*Breaker, len(providers)),
		started:   time.Now(),
	}
	for _, p := range providers {
		g.breakers[p.ID()] = NewBreaker(cfg.CircuitThreshold, cfg.CircuitCooldown, cfg.CircuitMaxCooldown)
	}
	return g
}

type fakeProvider struct {
	id      string
	model   string
	models  []ModelInfo
	timeout time.Duration

	chatFn   func(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError)
	streamFn func(ctx context.Context, req *ChatRequest, model string, timeout time.Duration) (*Stream, *AttemptError)
	probeFn  func(ctx context.Context) ([]ModelInfo, error)

	mu          sync.Mutex
	chatCalls   []string
	streamCalls []string
}

func newFakeProvider(id, model string, extra ...string) *fakeProvider {
	models := []ModelInfo{newModelInfo(model, id, 0)}
	for _, m := range extra {
		models = append(models, newModelInfo(m, id, 0))
	}
	return &fakeProvider{id: id, model: model, models: models, timeout: 2 * time.Second}
}

func (f *fakeProvider) ID() string             { return f.id }
func (f *fakeProvider) Kind() string           { return "fake" }
func (f *fakeProvider) BaseURL() string        { return "fake://" + f.id }
func (f *fakeProvider) Timeout() time.Duration { return f.timeout }
func (f *fakeProvider) DefaultModel() string   { return f.model }

func (f *fakeProvider) Models() []ModelInfo {
	out := make([]ModelInfo, len(f.models))
	copy(out, f.models)
	return out
}

func (f *fakeProvider) OwnsModel(model string) bool {
	model = strings.TrimSpace(model)
	for _, m := range f.models {
		if m.ID == model {
			return true
		}
	}
	return false
}

func (f *fakeProvider) CandidateModels(requested string) []string {
	requested = strings.TrimSpace(requested)
	if requested != "" && !strings.EqualFold(requested, "auto") {
		return []string{requested}
	}
	if f.model != "" {
		return []string{f.model}
	}
	return nil
}

func (f *fakeProvider) Probe(ctx context.Context) ([]ModelInfo, error) {
	if f.probeFn != nil {
		return f.probeFn(ctx)
	}
	return f.Models(), nil
}

func (f *fakeProvider) Chat(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError) {
	f.mu.Lock()
	f.chatCalls = append(f.chatCalls, model)
	f.mu.Unlock()
	if f.chatFn != nil {
		return f.chatFn(ctx, req, model)
	}
	return &ChatResult{Completion: synthCompletion(model, "ok", time.Now()), Model: model}, nil
}

func (f *fakeProvider) OpenStream(ctx context.Context, req *ChatRequest, model string, timeout time.Duration) (*Stream, *AttemptError) {
	f.mu.Lock()
	f.streamCalls = append(f.streamCalls, model)
	f.mu.Unlock()
	if f.streamFn != nil {
		return f.streamFn(ctx, req, model, timeout)
	}
	return &Stream{
		ProviderID: f.id,
		Model:      model,
		Initial:    synthStreamEvents(synthCompletion(model, "streamed", time.Now())),
	}, nil
}

func (f *fakeProvider) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.chatCalls))
	copy(out, f.chatCalls)
	return out
}

func (f *fakeProvider) streams() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.streamCalls))
	copy(out, f.streamCalls)
	return out
}

func doChat(t *testing.T, g *Gateway, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	return rec
}

func doGet(t *testing.T, g *Gateway, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeJSONBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("invalid JSON response %q: %v", rec.Body.String(), err)
	}
	return m
}

func responseContent(t *testing.T, m map[string]any) string {
	t.Helper()
	choices, ok := m["choices"].([]any)
	if !ok || len(choices) == 0 {
		t.Fatalf("no choices in response: %#v", m)
	}
	choice := choices[0].(map[string]any)
	message := choice["message"].(map[string]any)
	content, _ := message["content"].(string)
	return content
}

func TestChatFailover(t *testing.T) {
	a := newFakeProvider("a", "a-default")
	a.chatFn = func(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError) {
		return nil, &AttemptError{Kind: "http", Status: 500, Message: "boom"}
	}
	b := newFakeProvider("b", "b-default")
	b.chatFn = func(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError) {
		return &ChatResult{Completion: synthCompletion(model, "hello from b", time.Now()), Model: model}, nil
	}
	g := testGateway(a, b)

	rec := doChat(t, g, `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := decodeJSONBody(t, rec)
	if got := responseContent(t, body); got != "hello from b" {
		t.Fatalf("content = %q", got)
	}
	meta, _ := body["x_gateway"].(map[string]any)
	if meta == nil || meta["provider"] != "b" {
		t.Fatalf("x_gateway = %#v", body["x_gateway"])
	}
	if meta["failover"] != true || meta["attempts"].(float64) != 2 {
		t.Fatalf("unexpected gateway metadata: %#v", meta)
	}
	if rec.Header().Get("X-Gateway-Provider") != "b" || rec.Header().Get("X-Gateway-Failover") != "true" {
		t.Fatalf("headers = %#v", rec.Header())
	}
	if len(a.calls()) != 1 || len(b.calls()) != 1 {
		t.Fatalf("calls a=%v b=%v", a.calls(), b.calls())
	}
}

func TestRequestedModelRoutesToOwnerFirst(t *testing.T) {
	a := newFakeProvider("a", "a-default")
	b := newFakeProvider("b", "b-default", "b-only")
	g := testGateway(a, b)

	rec := doChat(t, g, `{"model":"b-only","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(a.calls()) != 0 {
		t.Fatalf("provider a should not be called, calls=%v", a.calls())
	}
	if len(b.calls()) != 1 || b.calls()[0] != "b-only" {
		t.Fatalf("provider b calls = %v", b.calls())
	}
	if rec.Header().Get("X-Gateway-Provider") != "b" {
		t.Fatalf("provider header = %q", rec.Header().Get("X-Gateway-Provider"))
	}
}

func TestProviderHintForcesProvider(t *testing.T) {
	a := newFakeProvider("a", "a-default")
	b := newFakeProvider("b", "b-default")
	g := testGateway(a, b)

	rec := doChat(t, g, `{"model":"a/anything","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(a.calls()) != 1 || a.calls()[0] != "anything" {
		t.Fatalf("a calls = %v", a.calls())
	}
	if len(b.calls()) != 0 {
		t.Fatalf("b should not be called, calls=%v", b.calls())
	}
}

func TestAllProvidersFail(t *testing.T) {
	a := newFakeProvider("a", "a-default")
	a.chatFn = func(context.Context, *ChatRequest, string) (*ChatResult, *AttemptError) {
		return nil, &AttemptError{Kind: "http", Status: 503, Message: "a down"}
	}
	b := newFakeProvider("b", "b-default")
	b.chatFn = func(context.Context, *ChatRequest, string) (*ChatResult, *AttemptError) {
		return nil, &AttemptError{Kind: "network", Message: "b down"}
	}
	g := testGateway(a, b)

	rec := doChat(t, g, `{"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := decodeJSONBody(t, rec)
	errObj := body["error"].(map[string]any)
	if errObj["code"] != "all_providers_failed" {
		t.Fatalf("error = %#v", errObj)
	}
	attempts, _ := body["attempts"].([]any)
	if len(attempts) != 2 {
		t.Fatalf("attempts = %#v", body["attempts"])
	}
}

func TestLastResortWhenAllCircuitsOpen(t *testing.T) {
	var bHealthy atomic.Bool
	a := newFakeProvider("a", "a-default")
	a.chatFn = func(context.Context, *ChatRequest, string) (*ChatResult, *AttemptError) {
		return nil, &AttemptError{Kind: "http", Status: 500, Message: "a down"}
	}
	b := newFakeProvider("b", "b-default")
	b.chatFn = func(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError) {
		if !bHealthy.Load() {
			return nil, &AttemptError{Kind: "http", Status: 500, Message: "b down"}
		}
		return &ChatResult{Completion: synthCompletion(model, "recovered", time.Now()), Model: model}, nil
	}
	g := testGateway(a, b)

	rec := doChat(t, g, `{"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("first request status = %d", rec.Code)
	}
	if g.breakers["a"].Allow(time.Now()) || g.breakers["b"].Allow(time.Now()) {
		t.Fatalf("expected both circuits to be open")
	}

	bHealthy.Store(true)
	rec = doChat(t, g, `{"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("second request status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := responseContent(t, decodeJSONBody(t, rec)); got != "recovered" {
		t.Fatalf("content = %q", got)
	}
}

func TestStreamingFailoverBeforeFirstChunk(t *testing.T) {
	a := newFakeProvider("a", "a-default")
	a.streamFn = func(context.Context, *ChatRequest, string, time.Duration) (*Stream, *AttemptError) {
		return nil, &AttemptError{Kind: "http", Status: 502, Message: "a stream down"}
	}
	b := newFakeProvider("b", "b-default")
	b.streamFn = func(ctx context.Context, req *ChatRequest, model string, timeout time.Duration) (*Stream, *AttemptError) {
		return &Stream{
			ProviderID: "b",
			Model:      model,
			Initial:    synthStreamEvents(synthCompletion(model, "stream works", time.Now())),
		}, nil
	}
	g := testGateway(a, b)

	rec := doChat(t, g, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "stream works") || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("unexpected stream body: %s", body)
	}
	if rec.Header().Get("X-Gateway-Provider") != "b" || rec.Header().Get("X-Gateway-Attempts") != "2" {
		t.Fatalf("headers = %#v", rec.Header())
	}
	if len(a.streams()) != 1 || len(b.streams()) != 1 {
		t.Fatalf("stream calls a=%v b=%v", a.streams(), b.streams())
	}
}

func TestNoFailoverAfterStreamCommit(t *testing.T) {
	a := newFakeProvider("a", "a-default")
	a.streamFn = func(ctx context.Context, req *ChatRequest, model string, timeout time.Duration) (*Stream, *AttemptError) {
		events := synthStreamEvents(synthCompletion(model, "committed content", time.Now()))
		events = events[:len(events)-1] // drop [DONE]
		return &Stream{
			ProviderID: "a",
			Model:      model,
			Initial:    events,
			next:       func() ([]byte, error) { return nil, errors.New("upstream broke mid-stream") },
		}, nil
	}
	b := newFakeProvider("b", "b-default")
	g := testGateway(a, b)

	rec := doChat(t, g, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "committed content") || !strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Fatalf("body = %s", body)
	}
	if len(b.streams()) != 0 {
		t.Fatalf("provider b should not be called after commit: %v", b.streams())
	}
}

func TestModelsAndStatusEndpoints(t *testing.T) {
	a := newFakeProvider("a", "a-default", "a-extra")
	b := newFakeProvider("b", "b-default")
	g := testGateway(a, b)

	rec := doGet(t, g, "/v1/models")
	if rec.Code != http.StatusOK {
		t.Fatalf("models status = %d", rec.Code)
	}
	body := decodeJSONBody(t, rec)
	data := body["data"].([]any)
	ids := map[string]bool{}
	for _, item := range data {
		ids[item.(map[string]any)["id"].(string)] = true
	}
	for _, want := range []string{"auto", "a-default", "a-extra", "b-default"} {
		if !ids[want] {
			t.Fatalf("missing model %q in %v", want, ids)
		}
	}

	rec = doGet(t, g, "/v1/models/a-extra")
	if rec.Code != http.StatusOK {
		t.Fatalf("model retrieve status = %d", rec.Code)
	}

	rec = doGet(t, g, "/v1/models/nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown model status = %d", rec.Code)
	}

	rec = doGet(t, g, "/v1/status")
	if rec.Code != http.StatusOK {
		t.Fatalf("status endpoint = %d", rec.Code)
	}
	status := decodeJSONBody(t, rec)
	if len(status["providers"].([]any)) != 2 {
		t.Fatalf("status = %#v", status)
	}
}

func TestValidationAndAuth(t *testing.T) {
	a := newFakeProvider("a", "a-default")
	g := testGateway(a)

	for _, body := range []string{`{}`, `{"messages":[]}`, `not json`} {
		rec := doChat(t, g, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q status = %d", body, rec.Code)
		}
	}
	if len(a.calls()) != 0 {
		t.Fatalf("invalid requests reached upstream: %v", a.calls())
	}

	g.cfg.APIKey = "secret"
	rec := doChat(t, g, `{"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestGatewayRequiresAPIKey(t *testing.T) {
	if _, err := New(config.Config{APIKey: ""}, NewLogger("error"), nil); err == nil {
		t.Fatal("expected error when APIKey is empty")
	}
}
