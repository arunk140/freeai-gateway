package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGradioAdapterProbeChatAndSynthesizedStream(t *testing.T) {
	var mu sync.Mutex
	var lastCall map[string]any

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/spaces/Owner/Space" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"subdomain":"test-space"}`)
		case r.URL.Path == "/gradio_api/info" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"named_endpoints":{"/respond":{}}}`)
		case r.URL.Path == "/gradio_api/call/respond" && r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			mu.Lock()
			lastCall = payload
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"event_id":"evt-1"}`)
		case r.URL.Path == "/gradio_api/call/respond/evt-1" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: generating\n")
			_, _ = io.WriteString(w, "data: [\"partial\", null]\n\n")
			_, _ = io.WriteString(w, "event: complete\n")
			_, _ = io.WriteString(w, "data: [\"hello from gradio\", null]\n\n")
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	spec := defaultGradioSpaces()[0]
	p := newGradioProvider("hfspaces", 2*time.Second, []gradioSpaceSpec{spec}, &http.Client{})
	p.hfAPIBase = server.URL
	p.spaceBaseURL = func(string) string { return server.URL }

	if _, err := p.Probe(context.Background()); err != nil {
		t.Fatalf("Probe error: %v", err)
	}

	temp := 0.2
	req := &ChatRequest{
		Messages:    []ChatMessage{{Role: "system", Content: "be terse"}, {Role: "user", Content: "hello"}},
		Model:       gradioModelID(spec.Slug),
		MaxTokens:   64,
		Temperature: &temp,
	}
	model := gradioModelID(spec.Slug)
	res, aerr := p.Chat(context.Background(), req, model)
	if aerr != nil {
		t.Fatalf("Chat error: %v", aerr)
	}
	if got := res.Completion["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "hello from gradio" {
		t.Fatalf("content = %#v", got)
	}

	mu.Lock()
	call := lastCall
	mu.Unlock()
	if call == nil {
		t.Fatalf("Gradio POST was not captured")
	}
	if hash, _ := call["session_hash"].(string); hash == "" {
		t.Fatalf("missing session_hash: %#v", call)
	}
	data, ok := call["data"].([]any)
	if !ok || len(data) != 5 {
		t.Fatalf("gradio data = %#v", call["data"])
	}
	if data[0] != "hello" || data[1] != "be terse" {
		t.Fatalf("message/system mapping = %#v", data)
	}
	if data[2].(float64) != 0.2 {
		t.Fatalf("temperature = %#v", data[2])
	}
	if data[3].(float64) != 128 { // clamped to the Space's minimum
		t.Fatalf("max_tokens = %#v", data[3])
	}
	if data[4].(float64) != 0.95 {
		t.Fatalf("top_p = %#v", data[4])
	}

	stream, aerr := p.OpenStream(context.Background(), req, model, 2*time.Second)
	if aerr != nil {
		t.Fatalf("OpenStream error: %v", aerr)
	}
	var joined strings.Builder
	for _, ev := range stream.Initial {
		joined.Write(ev)
	}
	if !strings.Contains(joined.String(), "hello from gradio") || !strings.Contains(joined.String(), "data: [DONE]") {
		t.Fatalf("synthesized stream = %s", joined.String())
	}
}

func TestGradioAdapterErrorEvent(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/spaces/Owner/Space":
			_, _ = io.WriteString(w, `{"subdomain":"test-space"}`)
		case r.URL.Path == "/gradio_api/info":
			_, _ = io.WriteString(w, `{"named_endpoints":{"/respond":{}}}`)
		case r.URL.Path == "/gradio_api/call/respond":
			_, _ = io.WriteString(w, `{"event_id":"evt-2"}`)
		case r.URL.Path == "/gradio_api/call/respond/evt-2":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: error\n")
			_, _ = io.WriteString(w, "data: {\"error\":\"GPU quota exhausted\"}\n\n")
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	spec := defaultGradioSpaces()[0]
	p := newGradioProvider("hfspaces", time.Second, []gradioSpaceSpec{spec}, &http.Client{})
	p.hfAPIBase = server.URL
	p.spaceBaseURL = func(string) string { return server.URL }

	req := &ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "hello"}}}
	_, aerr := p.Chat(context.Background(), req, gradioModelID(spec.Slug))
	if aerr == nil || !strings.Contains(aerr.Message, "GPU quota exhausted") {
		t.Fatalf("error = %v", aerr)
	}
}
