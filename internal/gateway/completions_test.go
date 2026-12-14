package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func doCompletion(t *testing.T, g *Gateway, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	return rec
}

func TestLegacyCompletionsNonStream(t *testing.T) {
	a := newFakeProvider("a", "a-default")
	a.chatFn = func(context.Context, *ChatRequest, string) (*ChatResult, *AttemptError) {
		return nil, &AttemptError{Kind: "http", Status: 500, Message: "a down"}
	}
	b := newFakeProvider("b", "b-default")
	b.chatFn = func(ctx context.Context, req *ChatRequest, model string) (*ChatResult, *AttemptError) {
		if len(req.Messages) != 1 || req.Messages[0].Content != "hello legacy" {
			t.Errorf("unexpected chat messages: %#v", req.Messages)
		}
		return &ChatResult{Completion: synthCompletion(model, "legacy answer", time.Now()), Model: model}, nil
	}
	g := testGateway(a, b)

	rec := doCompletion(t, g, `{"model":"auto","prompt":"hello legacy","max_tokens":32}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := decodeJSONBody(t, rec)
	if body["object"] != "text_completion" {
		t.Fatalf("object = %#v", body["object"])
	}
	choices, _ := body["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices = %#v", body["choices"])
	}
	choice := choices[0].(map[string]any)
	if choice["text"] != "legacy answer" || choice["finish_reason"] != "stop" {
		t.Fatalf("choice = %#v", choice)
	}
	if _, ok := choice["logprobs"]; !ok {
		t.Fatalf("logprobs should be present: %#v", choice)
	}
	if rec.Header().Get("X-Gateway-Provider") != "b" || rec.Header().Get("X-Gateway-Failover") != "true" {
		t.Fatalf("headers = %#v", rec.Header())
	}
	meta, _ := body["x_gateway"].(map[string]any)
	if meta == nil || meta["provider"] != "b" || meta["requested_model"] != "auto" {
		t.Fatalf("x_gateway = %#v", body["x_gateway"])
	}
}

func TestLegacyCompletionsStream(t *testing.T) {
	p := newFakeProvider("p", "p-default")
	p.streamFn = func(ctx context.Context, req *ChatRequest, model string, timeout time.Duration) (*Stream, *AttemptError) {
		return &Stream{
			ProviderID: "p",
			Model:      model,
			Initial:    synthStreamEvents(synthCompletion(model, "streamed legacy", time.Now())),
		}, nil
	}
	g := testGateway(p)

	rec := doCompletion(t, g, `{"model":"auto","prompt":"hello","stream":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"object":"text_completion"`) {
		t.Fatalf("body does not contain text_completion chunks: %s", body)
	}
	if !strings.Contains(body, "streamed legacy") || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("body = %s", body)
	}
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk); err != nil {
			t.Fatalf("invalid SSE chunk %q: %v", line, err)
		}
		if chunk["object"] != "text_completion" {
			t.Fatalf("chunk object = %#v", chunk["object"])
		}
	}
}

func TestLegacyCompletionsValidation(t *testing.T) {
	p := newFakeProvider("p", "p-default")
	g := testGateway(p)
	for _, body := range []string{
		`{}`,
		`{"prompt":123}`,
		`{"prompt":["one","two"]}`,
	} {
		rec := doCompletion(t, g, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q status = %d", body, rec.Code)
		}
	}
	// A one-element string array is accepted for compatibility.
	rec := doCompletion(t, g, `{"prompt":["one"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("single-element prompt array status = %d, body = %s", rec.Code, rec.Body.String())
	}
}
