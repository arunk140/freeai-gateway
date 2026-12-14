package gateway

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Handler returns the gateway's HTTP handler.
func (g *Gateway) Handler() http.Handler {
	return http.HandlerFunc(g.serveHTTP)
}

func (g *Gateway) serveHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "*")
	h.Set("Access-Control-Expose-Headers", "X-Gateway-Provider, X-Gateway-Model, X-Gateway-Attempts, X-Gateway-Failover")
	h.Set("Access-Control-Max-Age", "86400")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	path := r.URL.Path
	if strings.HasPrefix(path, "/v1/") && !g.authorized(r) {
		writeAPIError(w, &APIError{
			Status:  http.StatusUnauthorized,
			Message: "invalid or missing gateway API key",
			Type:    "authentication_error",
			Code:    "invalid_api_key",
		}, nil)
		return
	}

	switch {
	case path == "/" || path == "":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		g.handleRoot(w, r)
	case path == "/healthz":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		g.handleHealth(w, r)
	case path == "/v1/status":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		g.handleStatus(w, r)
	case path == "/v1/chat/completions":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		g.handleChat(w, r)
	case path == "/v1/completions":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		g.handleCompletions(w, r)
	case path == "/v1/models":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		g.handleModels(w, r)
	case strings.HasPrefix(path, "/v1/models/"):
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		g.handleModel(w, r)
	default:
		writeAPIError(w, &APIError{
			Status:  http.StatusNotFound,
			Message: fmt.Sprintf("unknown endpoint %s", path),
			Type:    "invalid_request_error",
			Code:    "not_found",
		}, nil)
	}
}

func (g *Gateway) authorized(r *http.Request) bool {
	if g.cfg.APIKey == "" {
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
		auth = strings.TrimSpace(auth[7:])
	}
	return subtle.ConstantTimeCompare([]byte(auth), []byte(g.cfg.APIKey)) == 1
}

func (g *Gateway) handleRoot(w http.ResponseWriter, r *http.Request) {
	base := "http://" + r.Host + "/v1"
	if r.TLS != nil {
		base = "https://" + r.Host + "/v1"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":         "freeai-gateway",
		"version":         Version,
		"description":     "OpenAI-compatible gateway for keyless AI APIs with automatic failover",
		"openai_base_url": base,
		"endpoints": []string{
			"POST /v1/chat/completions",
			"POST /v1/completions",
			"GET /v1/models",
			"GET /v1/models/{id}",
			"GET /v1/status",
			"GET /healthz",
		},
		"providers": g.status()["priority"],
	})
}

func (g *Gateway) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"service":        "freeai-gateway",
		"version":        Version,
		"providers":      len(g.providers),
		"uptime_seconds": int64(time.Since(g.started).Seconds()),
	})
}

func (g *Gateway) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, g.status())
}

func (g *Gateway) handleModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   g.allModels(),
	})
}

func (g *Gateway) handleModel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	id = strings.TrimSpace(id)
	if id == "" {
		writeAPIError(w, &APIError{Status: http.StatusNotFound, Message: "model id is required", Type: "invalid_request_error", Code: "model_not_found"}, nil)
		return
	}
	model, ok := g.findModel(id)
	if !ok {
		writeAPIError(w, &APIError{
			Status:  http.StatusNotFound,
			Message: fmt.Sprintf("model %q not found", id),
			Type:    "invalid_request_error",
			Code:    "model_not_found",
		}, nil)
		return
	}
	writeJSON(w, http.StatusOK, model)
}

func (g *Gateway) handleChat(w http.ResponseWriter, r *http.Request) {
	req, apiErr := DecodeChatRequest(r.Body, g.cfg.ChatBodyLimit)
	if apiErr != nil {
		writeAPIError(w, apiErr, nil)
		return
	}
	if req.Stream {
		g.handleStreamChat(w, r, req)
		return
	}
	g.handleCompleteChat(w, r, req)
}

func (g *Gateway) handleCompleteChat(w http.ResponseWriter, r *http.Request, req *ChatRequest) {
	start := time.Now()
	res, provider, attempts, apiErr := g.complete(r.Context(), req)
	if apiErr != nil {
		if r.Context().Err() != nil {
			return
		}
		g.logger.Warnf("request failed requested_model=%q attempts=%d error=%s", req.Model, len(attempts), apiErr.Message)
		writeAPIError(w, apiErr, attempts)
		return
	}
	latency := time.Since(start)
	res.Completion["x_gateway"] = gatewayMeta(provider.ID(), res.Model, req.Model, attempts, latency)

	h := w.Header()
	h.Set("X-Gateway-Provider", provider.ID())
	h.Set("X-Gateway-Model", res.Model)
	h.Set("X-Gateway-Attempts", fmt.Sprintf("%d", len(attempts)+1))
	if len(attempts) > 0 {
		h.Set("X-Gateway-Failover", "true")
	} else {
		h.Set("X-Gateway-Failover", "false")
	}
	writeJSON(w, http.StatusOK, res.Completion)
	g.logger.Infof("chat provider=%s model=%s stream=false attempts=%d failover=%t latency=%s",
		provider.ID(), res.Model, len(attempts)+1, len(attempts) > 0, latency.Round(time.Millisecond))
}

func (g *Gateway) handleStreamChat(w http.ResponseWriter, r *http.Request, req *ChatRequest) {
	start := time.Now()
	stream, provider, attempts, apiErr := g.openStream(r.Context(), req)
	if apiErr != nil {
		if r.Context().Err() != nil {
			return
		}
		g.logger.Warnf("stream request failed requested_model=%q attempts=%d error=%s", req.Model, len(attempts), apiErr.Message)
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
	sawDone := false
	writeEvent := func(ev []byte) bool {
		if len(ev) == 0 {
			return true
		}
		if _, err := w.Write(ev); err != nil {
			return false
		}
		if isDoneEvent(ev) {
			sawDone = true
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}

	for _, ev := range stream.Initial {
		if !writeEvent(ev) {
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
				g.logger.Debugf("stream provider=%s ended with read error: %v", provider.ID(), err)
			}
			break
		}
		if !writeEvent(ev) {
			return
		}
	}
	if !sawDone {
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}
	g.logger.Infof("chat provider=%s model=%s stream=true attempts=%d failover=%t latency=%s",
		provider.ID(), stream.Model, len(attempts)+1, len(attempts) > 0, time.Since(start).Round(time.Millisecond))
}

func gatewayMeta(provider, model, requested string, attempts []Attempt, latency time.Duration) map[string]any {
	meta := map[string]any{
		"provider":        provider,
		"model":           model,
		"requested_model": requested,
		"attempts":        len(attempts) + 1,
		"failover":        len(attempts) > 0,
		"latency_ms":      latency.Milliseconds(),
	}
	if len(attempts) > 0 {
		meta["failed_attempts"] = attempts
	}
	return meta
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

func writeAPIError(w http.ResponseWriter, apiErr *APIError, attempts []Attempt) {
	if apiErr.Status == 0 {
		apiErr.Status = http.StatusInternalServerError
	}
	if apiErr.Type == "" {
		apiErr.Type = "gateway_error"
	}
	payload := map[string]any{
		"error": map[string]any{
			"message": apiErr.Message,
			"type":    apiErr.Type,
			"param":   nil,
			"code":    apiErr.Code,
		},
	}
	if len(attempts) > 0 {
		payload["attempts"] = attempts
	}
	writeJSON(w, apiErr.Status, payload)
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeAPIError(w, &APIError{
		Status:  http.StatusMethodNotAllowed,
		Message: "method not allowed",
		Type:    "invalid_request_error",
		Code:    "method_not_allowed",
	}, nil)
}
