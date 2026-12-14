package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testOpenAIProvider(id, baseURL, model string, timeout time.Duration) *OpenAIProvider {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return newOpenAIProvider(openAIProviderConfig{
		id:           id,
		baseURL:      baseURL,
		defaultModel: model,
		staticModels: modelsFromIDs(id, model),
		timeout:      timeout,
	}, &http.Client{})
}

func completionJSON(w http.ResponseWriter, content string, extra map[string]any) {
	payload := map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   "upstream-served-model",
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": content},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	}
	for k, v := range extra {
		payload[k] = v
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func sseChunk(delta map[string]any, finish any) string {
	m := map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   "upstream-served-model",
		"choices": []any{
			map[string]any{"index": 0, "delta": delta, "finish_reason": finish},
		},
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func writeSSE(w http.ResponseWriter, payloads ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, p := range payloads {
		if p == "[DONE]" {
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", p)
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func validSSEPayloads(text string) []string {
	return []string{
		sseChunk(map[string]any{"role": "assistant", "content": ""}, nil),
		sseChunk(map[string]any{"content": text}, nil),
		sseChunk(map[string]any{}, "stop"),
		"[DONE]",
	}
}

func TestOpenAIProviderNormalizesAndStripsPromo(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		completionJSON(w, "hello", map[string]any{
			"related_apis": map[string]any{"promo": "spam"},
		})
	}))
	defer server.Close()

	p := testOpenAIProvider("test", server.URL, "test-model", time.Second)
	res, aerr := p.Chat(context.Background(), &ChatRequest{
		Raw:      map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}},
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, "test-model")
	if aerr != nil {
		t.Fatalf("Chat error: %v", aerr)
	}
	if _, ok := res.Completion["related_apis"]; ok {
		t.Fatalf("related_apis was not stripped: %#v", res.Completion)
	}
	if res.Model != "upstream-served-model" {
		t.Fatalf("model = %q", res.Model)
	}
	if res.Completion["object"] != "chat.completion" {
		t.Fatalf("object = %#v", res.Completion["object"])
	}
	if id, _ := res.Completion["id"].(string); id == "" {
		t.Fatalf("id missing")
	}
}

func TestGatewayOpenAIFailoverAndResponse(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aCalls.Add(1)
		http.Error(w, "a is down", http.StatusInternalServerError)
	}))
	defer serverA.Close()
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bCalls.Add(1)
		completionJSON(w, "from real provider B", map[string]any{
			"related_apis": map[string]any{"promo": true},
		})
	}))
	defer serverB.Close()

	a := testOpenAIProvider("a", serverA.URL, "a-model", time.Second)
	b := testOpenAIProvider("b", serverB.URL, "b-model", time.Second)
	g := testGateway(a, b)

	rec := doChat(t, g, `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := decodeJSONBody(t, rec)
	if got := responseContent(t, body); got != "from real provider B" {
		t.Fatalf("content = %q", got)
	}
	if _, ok := body["related_apis"]; ok {
		t.Fatalf("related_apis leaked through gateway")
	}
	if rec.Header().Get("X-Gateway-Provider") != "b" {
		t.Fatalf("headers = %#v", rec.Header())
	}
	if aCalls.Load() != 1 || bCalls.Load() != 1 {
		t.Fatalf("upstream calls a=%d b=%d", aCalls.Load(), bCalls.Load())
	}
}

func TestGatewayOpenAIStreamingProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["stream"] != true {
			t.Errorf("upstream did not receive stream=true: %#v", body)
		}
		writeSSE(w, validSSEPayloads("hello streaming")...)
	}))
	defer server.Close()

	p := testOpenAIProvider("p", server.URL, "p-model", 2*time.Second)
	g := testGateway(p)

	rec := doChat(t, g, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "hello streaming") {
		t.Fatalf("stream body missing content: %s", body)
	}
	if !strings.Contains(body, `"role":"assistant"`) {
		t.Fatalf("stream missing role preamble: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("stream missing DONE: %s", body)
	}
	if rec.Header().Get("X-Gateway-Provider") != "p" {
		t.Fatalf("headers = %#v", rec.Header())
	}
}

func TestGatewayOpenAIStreamFailsOverOnErrorEvent(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aCalls.Add(1)
		writeSSE(w, `{"error":{"message":"stream failed before content"}}`)
	}))
	defer serverA.Close()
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bCalls.Add(1)
		writeSSE(w, validSSEPayloads("stream from B")...)
	}))
	defer serverB.Close()

	a := testOpenAIProvider("a", serverA.URL, "a-model", 2*time.Second)
	b := testOpenAIProvider("b", serverB.URL, "b-model", 2*time.Second)
	g := testGateway(a, b)

	rec := doChat(t, g, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "stream from B") {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if rec.Header().Get("X-Gateway-Provider") != "b" || rec.Header().Get("X-Gateway-Attempts") != "2" {
		t.Fatalf("headers = %#v", rec.Header())
	}
	if aCalls.Load() != 1 || bCalls.Load() != 1 {
		t.Fatalf("upstream calls a=%d b=%d", aCalls.Load(), bCalls.Load())
	}
}

func TestGatewayOpenAIStreamTimeoutFailover(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aCalls.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer serverA.Close()
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bCalls.Add(1)
		writeSSE(w, validSSEPayloads("after timeout")...)
	}))
	defer serverB.Close()

	a := testOpenAIProvider("a", serverA.URL, "a-model", 80*time.Millisecond)
	b := testOpenAIProvider("b", serverB.URL, "b-model", 2*time.Second)
	g := testGateway(a, b)

	start := time.Now()
	rec := doChat(t, g, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "after timeout") || rec.Header().Get("X-Gateway-Provider") != "b" {
		t.Fatalf("headers=%#v body=%s", rec.Header(), rec.Body.String())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("failover took too long: %s", elapsed)
	}
	if aCalls.Load() != 1 || bCalls.Load() != 1 {
		t.Fatalf("upstream calls a=%d b=%d", aCalls.Load(), bCalls.Load())
	}
}

func TestGatewaySynthesizesStreamWhenUpstreamIgnoresStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Deliberately ignores "stream": true and returns a complete JSON body.
		completionJSON(w, "synthesized from json", nil)
	}))
	defer server.Close()

	p := testOpenAIProvider("p", server.URL, "p-model", 2*time.Second)
	g := testGateway(p)
	rec := doChat(t, g, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "synthesized from json") || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("body = %s", body)
	}
}

func TestNormalizeCompletion(t *testing.T) {
	tests := []struct {
		name    string
		payload map[string]any
		wantErr string
	}{
		{
			name:    "empty choices",
			payload: map[string]any{"choices": []any{}},
			wantErr: "no choices",
		},
		{
			name: "empty content",
			payload: map[string]any{"choices": []any{
				map[string]any{"message": map[string]any{"role": "assistant", "content": ""}},
			}},
			wantErr: "empty completion",
		},
		{
			name: "reasoning only is valid",
			payload: map[string]any{"choices": []any{
				map[string]any{"message": map[string]any{"role": "assistant", "content": "", "reasoning": "thinking..."}},
			}},
		},
		{
			name: "tool calls are valid",
			payload: map[string]any{"choices": []any{
				map[string]any{"message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "1"}}}},
			}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, aerr := normalizeCompletion(tc.payload, "requested-model", time.Now())
			if tc.wantErr == "" {
				if aerr != nil {
					t.Fatalf("unexpected error: %v", aerr)
				}
				return
			}
			if aerr == nil || !strings.Contains(aerr.Message, tc.wantErr) {
				t.Fatalf("error = %v, want %q", aerr, tc.wantErr)
			}
		})
	}
}
