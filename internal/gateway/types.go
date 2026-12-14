package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Logging
// ---------------------------------------------------------------------------

const (
	levelDebug = iota
	levelInfo
	levelWarn
	levelError
)

// Logger is a tiny leveled logger (stdlib only). It never logs prompts or
// completions, only request metadata.
type Logger struct {
	level int
	l     *log.Logger
}

// NewLogger builds a logger for the given level (debug|info|warn|error).
func NewLogger(level string) *Logger {
	lv := levelInfo
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lv = levelDebug
	case "info", "":
		lv = levelInfo
	case "warn", "warning":
		lv = levelWarn
	case "error":
		lv = levelError
	}
	return &Logger{level: lv, l: log.New(log.Writer(), "", log.LstdFlags)}
}

func (l *Logger) logf(lv int, format string, args ...any) {
	if l == nil || lv < l.level {
		return
	}
	l.l.Printf(format, args...)
}

func (l *Logger) Debugf(format string, args ...any) { l.logf(levelDebug, format, args...) }
func (l *Logger) Infof(format string, args ...any)  { l.logf(levelInfo, format, args...) }
func (l *Logger) Warnf(format string, args ...any)  { l.logf(levelWarn, format, args...) }
func (l *Logger) Errorf(format string, args ...any) { l.logf(levelError, format, args...) }

// ---------------------------------------------------------------------------
// Models
// ---------------------------------------------------------------------------

// ModelInfo is the OpenAI-compatible model object returned by /v1/models.
// Workers/Queued are internal AI Horde scheduling hints.
type ModelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`

	Workers int     `json:"-"`
	Queued  float64 `json:"-"`
}

func newModelInfo(id, provider string, created int64) ModelInfo {
	if created <= 0 {
		created = time.Now().Unix()
	}
	return ModelInfo{ID: id, Object: "model", Created: created, OwnedBy: provider}
}

// ---------------------------------------------------------------------------
// Chat request
// ---------------------------------------------------------------------------

// ChatMessage is a flattened message used by non-OpenAI adapters (Gradio).
type ChatMessage struct {
	Role    string
	Content string
	Tools   bool
}

// ChatRequest is a validated incoming chat completion request. Raw is passed
// through to OpenAI-compatible upstreams so unsupported-by-us fields (tools,
// response_format, stop, seed, ...) still reach providers that understand them.
type ChatRequest struct {
	Raw         map[string]any
	Messages    []ChatMessage
	Model       string
	Stream      bool
	MaxTokens   int
	Temperature *float64
	TopP        *float64
}

// APIError is an error returned to the client in OpenAI error format.
type APIError struct {
	Status  int
	Message string
	Type    string
	Code    string
}

func (e *APIError) Error() string { return e.Message }

// DecodeChatRequest reads, size-limits and validates a chat request body.
func DecodeChatRequest(r io.Reader, limit int64) (*ChatRequest, *APIError) {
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
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, &APIError{Status: http.StatusBadRequest, Message: "request body is empty", Type: "invalid_request_error"}
	}

	raw, err := decodeJSONMap(body)
	if err != nil {
		return nil, &APIError{Status: http.StatusBadRequest, Message: "invalid JSON body: " + err.Error(), Type: "invalid_request_error", Code: "invalid_json"}
	}

	req := &ChatRequest{Raw: raw}
	if m, ok := raw["model"].(string); ok {
		req.Model = strings.TrimSpace(m)
	}
	if v, ok := raw["stream"]; ok {
		b, ok := v.(bool)
		if !ok {
			return nil, &APIError{Status: http.StatusBadRequest, Message: "\"stream\" must be a boolean", Type: "invalid_request_error", Code: "invalid_stream"}
		}
		req.Stream = b
	}
	if v, ok := raw["max_tokens"]; ok {
		if n, ok := intValue(v); ok && n > 0 {
			req.MaxTokens = n
		}
	}
	if v, ok := raw["max_completion_tokens"]; ok && req.MaxTokens == 0 {
		if n, ok := intValue(v); ok && n > 0 {
			req.MaxTokens = n
		}
	}
	if v, ok := raw["temperature"]; ok {
		if f, ok := floatValue(v); ok {
			req.Temperature = &f
		}
	}
	if v, ok := raw["top_p"]; ok {
		if f, ok := floatValue(v); ok {
			req.TopP = &f
		}
	}

	messagesRaw, ok := raw["messages"].([]any)
	if !ok || len(messagesRaw) == 0 {
		return nil, &APIError{Status: http.StatusBadRequest, Message: "\"messages\" must be a non-empty array", Type: "invalid_request_error", Code: "invalid_messages"}
	}
	for i, item := range messagesRaw {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, &APIError{Status: http.StatusBadRequest, Message: fmt.Sprintf("messages[%d] must be an object", i), Type: "invalid_request_error", Code: "invalid_messages"}
		}
		role, _ := m["role"].(string)
		if strings.TrimSpace(role) == "" {
			return nil, &APIError{Status: http.StatusBadRequest, Message: fmt.Sprintf("messages[%d].role must be a string", i), Type: "invalid_request_error", Code: "invalid_messages"}
		}
		content := flattenContent(m["content"])
		tools := false
		if tc, ok := m["tool_calls"].([]any); ok && len(tc) > 0 {
			tools = true
		}
		req.Messages = append(req.Messages, ChatMessage{Role: role, Content: content, Tools: tools})
	}
	return req, nil
}

// flattenContent converts OpenAI message content (string or array of parts)
// into plain text for adapters that only accept a prompt string.
func flattenContent(v any) string {
	switch c := v.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			t, _ := pm["type"].(string)
			if t != "" && t != "text" && t != "input_text" {
				continue
			}
			if s, ok := pm["text"].(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// promptForGradio flattens a conversation into (system prompt, message).
func (r *ChatRequest) promptForGradio() (system string, message string) {
	var systems []string
	var turns []string
	nonSystem := 0
	for _, m := range r.Messages {
		if m.Role == "system" || m.Role == "developer" {
			if m.Content != "" {
				systems = append(systems, m.Content)
			}
			continue
		}
		nonSystem++
		if m.Content == "" {
			continue
		}
		label := strings.ToUpper(m.Role[:1]) + m.Role[1:]
		switch m.Role {
		case "assistant":
			label = "Assistant"
		case "user":
			label = "User"
		case "tool":
			label = "Tool"
		}
		turns = append(turns, label+": "+m.Content)
	}
	system = strings.Join(systems, "\n")
	message = strings.Join(turns, "\n")
	// For a single plain user turn, drop the "User:" prefix.
	if nonSystem == 1 && len(turns) == 1 && r.Messages[len(r.Messages)-1].Role == "user" {
		message = r.Messages[len(r.Messages)-1].Content
	}
	return system, message
}

// decodeJSONMap decodes JSON into a map preserving numbers as json.Number.
func decodeJSONMap(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	return m, nil
}

func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			f, err := n.Float64()
			return int(f), err == nil
		}
		return int(i), true
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func floatValue(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}

// ---------------------------------------------------------------------------
// Provider results and errors
// ---------------------------------------------------------------------------

// AttemptError describes one failed upstream attempt.
type AttemptError struct {
	Kind       string // network|timeout|canceled|http|parse|empty|gradio|stream
	Status     int
	Message    string
	RetryAfter time.Duration
}

func (e *AttemptError) Error() string {
	if e == nil {
		return ""
	}
	if e.Status > 0 {
		return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
	}
	return e.Message
}

// Attempt is the public, compact record of a failed attempt.
type Attempt struct {
	Provider  string `json:"provider"`
	Model     string `json:"model,omitempty"`
	Status    int    `json:"status,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Error     string `json:"error,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
}

// ChatResult is a successful non-streaming completion.
type ChatResult struct {
	Completion map[string]any
	Model      string
}

// Stream carries an OpenAI SSE stream that has already produced its first
// meaningful chunk, so failover can still happen before anything is committed
// to the client.
type Stream struct {
	ProviderID string
	Model      string
	Initial    [][]byte
	next       func() ([]byte, error)
	closeFn    func() error
}

func (s *Stream) Next() ([]byte, error) {
	if s == nil || s.next == nil {
		return nil, io.EOF
	}
	return s.next()
}

func (s *Stream) Close() error {
	if s == nil || s.closeFn == nil {
		return nil
	}
	return s.closeFn()
}

// ---------------------------------------------------------------------------
// Response helpers
// ---------------------------------------------------------------------------

// messageHasOutput reports whether a completion/stream delta message contains
// any real output (content, tool call, reasoning or refusal).
func messageHasOutput(m map[string]any) bool {
	if m == nil {
		return false
	}
	if s, ok := m["content"].(string); ok && strings.TrimSpace(s) != "" {
		return true
	}
	if parts, ok := m["content"].([]any); ok && len(parts) > 0 {
		return true
	}
	if tc, ok := m["tool_calls"].([]any); ok && len(tc) > 0 {
		return true
	}
	if fc, ok := m["function_call"].(map[string]any); ok && len(fc) > 0 {
		return true
	}
	for _, key := range []string{"reasoning", "reasoning_content", "refusal"} {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

// normalizeCompletion validates an upstream chat completion and fills the
// standard OpenAI fields. It also strips promotional fields such as
// APIsFreeLLM's "related_apis".
func normalizeCompletion(m map[string]any, requestedModel string, now time.Time) (string, *AttemptError) {
	if m == nil {
		return "", &AttemptError{Kind: "parse", Message: "empty upstream response"}
	}
	delete(m, "related_apis")

	if errVal, ok := m["error"]; ok && errVal != nil {
		if _, hasChoices := m["choices"]; !hasChoices {
			return "", &AttemptError{Kind: "upstream", Message: extractErrFromAny(errVal)}
		}
	}
	choices, ok := m["choices"].([]any)
	if !ok || len(choices) == 0 {
		return "", &AttemptError{Kind: "parse", Message: "upstream response has no choices"}
	}
	valid := false
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		msg, _ := cm["message"].(map[string]any)
		if messageHasOutput(msg) {
			valid = true
			break
		}
	}
	if !valid {
		return "", &AttemptError{Kind: "empty", Message: "upstream returned an empty completion"}
	}

	if s, _ := m["id"].(string); strings.TrimSpace(s) == "" {
		m["id"] = randomID("chatcmpl-", 24)
	}
	m["object"] = "chat.completion"
	if _, ok := m["created"]; !ok {
		m["created"] = now.Unix()
	}
	actual := requestedModel
	if s, _ := m["model"].(string); strings.TrimSpace(s) != "" {
		actual = s
	}
	m["model"] = actual
	return actual, nil
}

// synthCompletion builds a standard completion for adapters that only return
// text (Gradio Spaces).
func synthCompletion(model, text string, now time.Time) map[string]any {
	return map[string]any{
		"id":      randomID("chatcmpl-", 24),
		"object":  "chat.completion",
		"created": now.Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": text,
				},
				"finish_reason": "stop",
			},
		},
	}
}

// synthStreamEvents turns a full completion into OpenAI SSE events, including
// the terminating [DONE] event.
func synthStreamEvents(comp map[string]any) [][]byte {
	id, _ := comp["id"].(string)
	if id == "" {
		id = randomID("chatcmpl-", 24)
	}
	model, _ := comp["model"].(string)
	created := int64(time.Now().Unix())
	if n, ok := intValue(comp["created"]); ok {
		created = int64(n)
	}

	var events [][]byte
	appendChunk := func(delta map[string]any, finish any, usage any) {
		payload := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{
				map[string]any{
					"index":         0,
					"delta":         delta,
					"finish_reason": finish,
				},
			},
		}
		if usage != nil {
			payload["usage"] = usage
		}
		b, err := json.Marshal(payload)
		if err == nil {
			events = append(events, sseData(b))
		}
	}

	choices, _ := comp["choices"].([]any)
	var message map[string]any
	var finishReason any = "stop"
	if len(choices) > 0 {
		if cm, ok := choices[0].(map[string]any); ok {
			message, _ = cm["message"].(map[string]any)
			if fr, ok := cm["finish_reason"]; ok && fr != nil && fr != "" {
				finishReason = fr
			}
		}
	}
	if message == nil {
		message = map[string]any{"role": "assistant", "content": ""}
	}

	appendChunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
	if content, ok := message["content"].(string); ok && content != "" {
		for _, part := range splitRunes(content, 80) {
			appendChunk(map[string]any{"content": part}, nil, nil)
		}
	}
	if tc, ok := message["tool_calls"].([]any); ok && len(tc) > 0 {
		appendChunk(map[string]any{"tool_calls": tc}, nil, nil)
	}
	for _, key := range []string{"reasoning", "reasoning_content"} {
		if s, ok := message[key].(string); ok && s != "" {
			appendChunk(map[string]any{key: s}, nil, nil)
		}
	}
	appendChunk(map[string]any{}, finishReason, comp["usage"])
	events = append(events, []byte("data: [DONE]\n\n"))
	return events
}

func sseData(payload []byte) []byte {
	out := make([]byte, 0, len(payload)+9)
	out = append(out, "data: "...)
	out = append(out, payload...)
	out = append(out, '\n', '\n')
	return out
}

func isDoneEvent(ev []byte) bool {
	return strings.TrimSpace(string(ev)) == "data: [DONE]"
}

func splitRunes(s string, n int) []string {
	if n <= 0 {
		return []string{s}
	}
	runes := []rune(s)
	var out []string
	for len(runes) > 0 {
		take := n
		if len(runes) < take {
			take = len(runes)
		}
		out = append(out, string(runes[:take]))
		runes = runes[take:]
	}
	return out
}

// ---------------------------------------------------------------------------
// Misc helpers
// ---------------------------------------------------------------------------

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func randomID(prefix string, n int) string {
	if n <= 0 {
		n = 16
	}
	buf := make([]byte, (n+1)/2)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	s := hex.EncodeToString(buf)
	if len(s) > n {
		s = s[:n]
	}
	return prefix + s
}

// randomSessionHash returns the 11-character session hash Gradio clients use.
func randomSessionHash() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, 11)
	if _, err := rand.Read(buf); err != nil {
		return randomID("", 11)
	}
	for i := range buf {
		buf[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return string(buf)
}

// extractErrorMessage extracts a readable message from an upstream error body.
func extractErrorMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "upstream returned an empty error response"
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err == nil {
		if msg := extractErrFromAny(v); strings.TrimSpace(msg) != "" {
			return truncateText(msg, 500)
		}
	}
	return truncateText(collapseWhitespace(trimmed), 500)
}

func extractErrFromAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		for _, key := range []string{"message", "detail", "error", "title", "msg"} {
			if child, ok := x[key]; ok {
				if msg := extractErrFromAny(child); strings.TrimSpace(msg) != "" {
					return msg
				}
			}
		}
	case []any:
		for _, child := range x {
			if msg := extractErrFromAny(child); strings.TrimSpace(msg) != "" {
				return msg
			}
		}
	}
	return ""
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateText(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// parseRetryAfter reads Retry-After (seconds or HTTP date). Returns 0 if absent.
func parseRetryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}
