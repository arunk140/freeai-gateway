package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CompletionRequest is a legacy OpenAI /v1/completions request. It is emulated
// with one chat-completion request so that every keyless provider (including
// Gradio Spaces) and the whole failover/circuit-breaker chain can be reused.
type CompletionRequest struct {
	Chat *ChatRequest
}

// DecodeCompletionRequest reads and validates a legacy completions request.
// A single string prompt (or an array with one string) is supported.
func DecodeCompletionRequest(r io.Reader, limit int64) (*CompletionRequest, *APIError) {
	if limit <= 0 {
		limit = 4 << 20
	}
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, &APIError{Status: http.StatusBadRequest, Message: "failed to read request body: " + err.Error(), Type: "invalid_request_error"}
	}
	if int64(len(body)) > limit {
		return nil, &APIError{Status: http.StatusRequestEntityTooLarge, Message: fmt.Sprintf("request body exceeds %d bytes", limit), Type: "invalid_request_error", Code: "request_too_large"}
	}
	raw, err := decodeJSONMap(body)
	if err != nil {
		return nil, &APIError{Status: http.StatusBadRequest, Message: "invalid JSON body: " + err.Error(), Type: "invalid_request_error", Code: "invalid_json"}
	}
	promptValue, ok := raw["prompt"]
	if !ok {
		return nil, &APIError{Status: http.StatusBadRequest, Message: "\"prompt\" is required", Type: "invalid_request_error", Code: "invalid_prompt"}
	}
	prompt, apiErr := legacyPrompt(promptValue)
	if apiErr != nil {
		return nil, apiErr
	}

	chatRaw := cloneMap(raw)
	delete(chatRaw, "prompt")
	// Legacy-only parameters that chat completions does not understand.
	for _, key := range []string{"suffix", "echo", "best_of", "logprobs"} {
		delete(chatRaw, key)
	}
	chatRaw["messages"] = []any{
		map[string]any{"role": "user", "content": prompt},
	}
	chatBody, err := json.Marshal(chatRaw)
	if err != nil {
		return nil, &APIError{Status: http.StatusBadRequest, Message: "failed to encode request: " + err.Error(), Type: "invalid_request_error"}
	}
	chatReq, apiErr := DecodeChatRequest(bytes.NewReader(chatBody), limit)
	if apiErr != nil {
		return nil, apiErr
	}
	return &CompletionRequest{Chat: chatReq}, nil
}

func legacyPrompt(v any) (string, *APIError) {
	switch p := v.(type) {
	case string:
		return p, nil
	case []any:
		if len(p) == 1 {
			if s, ok := p[0].(string); ok {
				return s, nil
			}
		}
		return "", &APIError{Status: http.StatusBadRequest, Message: "only a single string prompt is supported", Type: "invalid_request_error", Code: "unsupported_prompt"}
	default:
		return "", &APIError{Status: http.StatusBadRequest, Message: "\"prompt\" must be a string", Type: "invalid_request_error", Code: "invalid_prompt"}
	}
}

func (g *Gateway) handleCompletions(w http.ResponseWriter, r *http.Request) {
	req, apiErr := DecodeCompletionRequest(r.Body, g.cfg.ChatBodyLimit)
	if apiErr != nil {
		writeAPIError(w, apiErr, nil)
		return
	}
	if req.Chat.Stream {
		g.handleCompletionStream(w, r, req)
		return
	}
	g.handleCompletion(w, r, req)
}

func (g *Gateway) handleCompletion(w http.ResponseWriter, r *http.Request, req *CompletionRequest) {
	start := time.Now()
	res, provider, attempts, apiErr := g.complete(r.Context(), req.Chat)
	if apiErr != nil {
		if r.Context().Err() != nil {
			return
		}
		g.logger.Warnf("completion request failed requested_model=%q attempts=%d error=%s", req.Chat.Model, len(attempts), apiErr.Message)
		writeAPIError(w, apiErr, attempts)
		return
	}
	latency := time.Since(start)
	comp := textCompletionFromChat(res.Completion)
	comp["x_gateway"] = gatewayMeta(provider.ID(), res.Model, req.Chat.Model, attempts, latency)

	h := w.Header()
	h.Set("X-Gateway-Provider", provider.ID())
	h.Set("X-Gateway-Model", res.Model)
	h.Set("X-Gateway-Attempts", fmt.Sprintf("%d", len(attempts)+1))
	if len(attempts) > 0 {
		h.Set("X-Gateway-Failover", "true")
	} else {
		h.Set("X-Gateway-Failover", "false")
	}
	writeJSON(w, http.StatusOK, comp)
	g.logger.Infof("completions provider=%s model=%s stream=false attempts=%d failover=%t latency=%s",
		provider.ID(), res.Model, len(attempts)+1, len(attempts) > 0, latency.Round(time.Millisecond))
}

func (g *Gateway) handleCompletionStream(w http.ResponseWriter, r *http.Request, req *CompletionRequest) {
	start := time.Now()
	stream, provider, attempts, apiErr := g.openStream(r.Context(), req.Chat)
	if apiErr != nil {
		if r.Context().Err() != nil {
			return
		}
		g.logger.Warnf("completion stream failed requested_model=%q attempts=%d error=%s", req.Chat.Model, len(attempts), apiErr.Message)
		writeAPIError(w, apiErr, attempts)
		return
	}
	defer stream.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Gateway-Provider", provider.ID())
	h.Set("X-Gateway-Model", stream.Model)
	h.Set("X-Gateway-Attempts", fmt.Sprintf("%d", len(attempts)+1))
	if len(attempts) > 0 {
		h.Set("X-Gateway-Failover", "true")
	} else {
		h.Set("X-Gateway-Failover", "false")
	}
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	id := randomID("cmpl-", 24)
	created := time.Now().Unix()
	model := stream.Model
	sawDone := false

	writeRaw := func(ev []byte) bool {
		if len(ev) == 0 {
			return true
		}
		if _, err := w.Write(ev); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}

	handleEvent := func(ev []byte) bool {
		if isDoneEvent(ev) {
			sawDone = true
			return writeRaw([]byte("data: [DONE]\n\n"))
		}
		payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(ev)), "data:"))
		var chunk map[string]any
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return true // ignore malformed upstream chunk
		}
		if s, _ := chunk["model"].(string); s != "" {
			model = s
		}
		if n, ok := intValue(chunk["created"]); ok && n > 0 {
			created = int64(n)
		}
		usage := chunk["usage"]
		choices, _ := chunk["choices"].([]any)
		var outChoices []any
		for i, rawChoice := range choices {
			cm, ok := rawChoice.(map[string]any)
			if !ok {
				continue
			}
			delta, _ := cm["delta"].(map[string]any)
			text := messageText(delta)
			finish := cm["finish_reason"]
			if text == "" && (finish == nil || finish == "") {
				continue
			}
			index := i
			if n, ok := intValue(cm["index"]); ok {
				index = n
			}
			outChoices = append(outChoices, map[string]any{
				"text":          text,
				"index":         index,
				"logprobs":      nil,
				"finish_reason": finish,
			})
		}
		if len(outChoices) == 0 && usage == nil {
			return true
		}
		out := map[string]any{
			"id":      id,
			"object":  "text_completion",
			"created": created,
			"model":   model,
			"choices": outChoices,
		}
		if usage != nil {
			out["usage"] = usage
		}
		b, err := json.Marshal(out)
		if err != nil {
			return true
		}
		return writeRaw(sseData(b))
	}

	for _, ev := range stream.Initial {
		if !handleEvent(ev) {
			return
		}
		if sawDone {
			break
		}
	}
	for !sawDone {
		ev, err := stream.Next()
		if err != nil {
			if err != io.EOF {
				g.logger.Debugf("completion stream provider=%s ended with read error: %v", provider.ID(), err)
			}
			break
		}
		if !handleEvent(ev) {
			return
		}
	}
	if !sawDone {
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}
	g.logger.Infof("completions provider=%s model=%s stream=true attempts=%d failover=%t latency=%s",
		provider.ID(), stream.Model, len(attempts)+1, len(attempts) > 0, time.Since(start).Round(time.Millisecond))
}

func textCompletionFromChat(chat map[string]any) map[string]any {
	id := randomID("cmpl-", 24)
	created := time.Now().Unix()
	if n, ok := intValue(chat["created"]); ok && n > 0 {
		created = int64(n)
	}
	model, _ := chat["model"].(string)
	choicesRaw, _ := chat["choices"].([]any)
	choices := make([]any, 0, len(choicesRaw))
	for i, rawChoice := range choicesRaw {
		cm, ok := rawChoice.(map[string]any)
		if !ok {
			continue
		}
		index := i
		if n, ok := intValue(cm["index"]); ok {
			index = n
		}
		msg, _ := cm["message"].(map[string]any)
		text := messageText(msg)
		finish := cm["finish_reason"]
		if finish == nil || finish == "" {
			finish = "stop"
		}
		choices = append(choices, map[string]any{
			"text":          text,
			"index":         index,
			"logprobs":      nil,
			"finish_reason": finish,
		})
	}
	out := map[string]any{
		"id":      id,
		"object":  "text_completion",
		"created": created,
		"model":   model,
		"choices": choices,
	}
	if usage, ok := chat["usage"]; ok {
		out["usage"] = usage
	}
	if fp, ok := chat["system_fingerprint"]; ok {
		out["system_fingerprint"] = fp
	}
	return out
}

// messageText flattens a message/delta into plain text, falling back to
// reasoning fields for models that put their output there.
func messageText(m map[string]any) string {
	if m == nil {
		return ""
	}
	if s, ok := m["content"].(string); ok && s != "" {
		return s
	}
	if parts, ok := m["content"].([]any); ok {
		var out strings.Builder
		for _, p := range parts {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if s, ok := pm["text"].(string); ok {
				out.WriteString(s)
			}
		}
		return out.String()
	}
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if s, ok := m[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
