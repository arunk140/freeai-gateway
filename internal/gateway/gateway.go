package gateway

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"freeai-gateway/internal/config"
)

const Version = "1.0.0"

// Gateway owns the provider set, their circuit breakers and routing logic.
type Gateway struct {
	cfg       config.Config
	logger    *Logger
	providers []Provider
	breakers  map[string]*Breaker
	started   time.Time
}

// New builds the gateway and all enabled keyless providers.
func New(cfg config.Config, logger *Logger, client *http.Client) (*Gateway, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, fmt.Errorf("a gateway API key is required (set GATEWAY_API_KEY)")
	}
	if logger == nil {
		logger = NewLogger("info")
	}
	if client == nil {
		client = newHTTPClient()
	}
	providers, err := buildProviders(cfg, client)
	if err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("no providers enabled")
	}
	g := &Gateway{
		cfg:       cfg,
		logger:    logger,
		providers: providers,
		breakers:  make(map[string]*Breaker, len(providers)),
		started:   time.Now(),
	}
	for _, p := range providers {
		g.breakers[p.ID()] = NewBreaker(cfg.CircuitThreshold, cfg.CircuitCooldown, cfg.CircuitMaxCooldown)
	}
	return g, nil
}

func newHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{Transport: transport}
}

// RunHealthLoop probes all providers immediately and then on an interval.
// It blocks until ctx is canceled.
func (g *Gateway) RunHealthLoop(ctx context.Context) {
	g.probeAll(ctx)
	if g.cfg.HealthInterval <= 0 {
		<-ctx.Done()
		return
	}
	ticker := time.NewTicker(g.cfg.HealthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.probeAll(ctx)
		}
	}
}

func (g *Gateway) probeAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, p := range g.providers {
		wg.Add(1)
		go func(p Provider) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			models, err := p.Probe(probeCtx)
			breaker := g.breakers[p.ID()]
			if err != nil {
				breaker.HealthFail(time.Now(), err.Error())
				g.logger.Debugf("health probe provider=%s failed: %v", p.ID(), err)
				return
			}
			breaker.HealthOK()
			g.logger.Debugf("health probe provider=%s models=%d", p.ID(), len(models))
		}(p)
	}
	wg.Wait()
}

func (g *Gateway) lazyProbe(ctx context.Context, p Provider) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	models, err := p.Probe(probeCtx)
	if err != nil {
		g.logger.Debugf("lazy probe provider=%s failed: %v", p.ID(), err)
		return
	}
	g.logger.Debugf("lazy probe provider=%s models=%d", p.ID(), len(models))
}

// orderedProviders puts providers that own the requested model first while
// preserving the configured priority order for everything else.
func (g *Gateway) orderedProviders(model string) []Provider {
	hintID, _ := g.splitHint(model)
	var owners, rest []Provider
	for _, p := range g.providers {
		if (hintID != "" && p.ID() == hintID) || (hintID == "" && p.OwnsModel(model)) {
			owners = append(owners, p)
		} else {
			rest = append(rest, p)
		}
	}
	return append(owners, rest...)
}

// splitHint supports "provider/model" syntax to force a provider, e.g.
// "apisfreellm/free-ai" or "aihorde/koboldcpp/Qwen3.5-35B-A3B-heretic-v2".
func (g *Gateway) splitHint(model string) (string, string) {
	model = strings.TrimSpace(model)
	for _, p := range g.providers {
		prefix := p.ID() + "/"
		if strings.HasPrefix(model, prefix) {
			return p.ID(), strings.TrimSpace(strings.TrimPrefix(model, prefix))
		}
	}
	return "", ""
}

func requestedModelFor(p Provider, requested, hintID, hintModel string) string {
	if hintID != "" && p.ID() == hintID {
		return hintModel
	}
	if p.OwnsModel(requested) {
		return requested
	}
	return ""
}

// complete runs a non-streaming request through the failover chain.
func (g *Gateway) complete(ctx context.Context, req *ChatRequest) (*ChatResult, Provider, []Attempt, *APIError) {
	candidates := g.orderedProviders(req.Model)
	hintID, hintModel := g.splitHint(req.Model)
	var attempts []Attempt
	allowed := 0

	for _, p := range candidates {
		if ctx.Err() != nil {
			break
		}
		breaker := g.breakers[p.ID()]
		if !breaker.Allow(time.Now()) {
			continue
		}
		allowed++
		requested := requestedModelFor(p, req.Model, hintID, hintModel)
		if res, ok := g.attemptChat(ctx, req, p, requested, &attempts); ok {
			return res, p, attempts, nil
		}
	}

	if ctx.Err() != nil {
		return nil, nil, attempts, &APIError{Status: http.StatusServiceUnavailable, Message: "client request canceled", Type: "gateway_error", Code: "request_canceled"}
	}

	// If every circuit is open (e.g. after a provider-wide outage), make one
	// last-resort pass ignoring the breakers instead of failing immediately.
	if allowed == 0 {
		g.logger.Warnf("all circuits are open; trying providers as a last resort")
		for _, p := range candidates {
			if ctx.Err() != nil {
				break
			}
			requested := requestedModelFor(p, req.Model, hintID, hintModel)
			if res, ok := g.attemptChat(ctx, req, p, requested, &attempts); ok {
				return res, p, attempts, nil
			}
		}
	}

	msg := "all providers failed"
	if len(attempts) > 0 {
		msg = fmt.Sprintf("all providers failed after %d attempt(s): %s", len(attempts), attempts[len(attempts)-1].Error)
	}
	return nil, nil, attempts, &APIError{Status: http.StatusServiceUnavailable, Message: msg, Type: "upstream_error", Code: "all_providers_failed"}
}

// attemptChat tries all candidate models for one provider. The caller is
// responsible for the breaker Allow() check (or intentionally skipping it).
func (g *Gateway) attemptChat(ctx context.Context, req *ChatRequest, p Provider, requested string, attempts *[]Attempt) (*ChatResult, bool) {
	if len(p.Models()) == 0 {
		g.lazyProbe(ctx, p)
	}
	models := p.CandidateModels(requested)
	breaker := g.breakers[p.ID()]
	if len(models) == 0 {
		aerr := &AttemptError{Kind: "configuration", Message: "no model available for provider"}
		*attempts = append(*attempts, Attempt{Provider: p.ID(), Kind: aerr.Kind, Error: aerr.Message})
		breaker.Failure(time.Now(), aerr)
		return nil, false
	}

	attemptCtx, cancel := context.WithTimeout(ctx, p.Timeout())
	defer cancel()
	var lastErr *AttemptError
	for _, model := range models {
		if ctx.Err() != nil {
			lastErr = &AttemptError{Kind: "canceled", Message: "request canceled"}
			break
		}
		start := time.Now()
		res, aerr := p.Chat(attemptCtx, req, model)
		latency := time.Since(start)
		if aerr == nil {
			breaker.Success(time.Now(), latency)
			g.logger.Debugf("chat provider=%s model=%s stream=false latency=%s", p.ID(), model, latency.Round(time.Millisecond))
			return res, true
		}
		lastErr = aerr
		*attempts = append(*attempts, Attempt{
			Provider:  p.ID(),
			Model:     model,
			Status:    aerr.Status,
			Kind:      aerr.Kind,
			Error:     aerr.Error(),
			LatencyMS: latency.Milliseconds(),
		})
		g.logger.Warnf("chat provider=%s model=%s failed kind=%s status=%d latency=%s: %s",
			p.ID(), model, aerr.Kind, aerr.Status, latency.Round(time.Millisecond), truncateText(aerr.Message, 200))
		if ctx.Err() != nil || aerr.Kind == "canceled" {
			break
		}
	}
	breaker.Failure(time.Now(), lastErr)
	return nil, false
}

// openStream runs a streaming request through the failover chain. Failover is
// only possible before the first meaningful chunk, which is guaranteed by
// Provider.OpenStream.
func (g *Gateway) openStream(ctx context.Context, req *ChatRequest) (*Stream, Provider, []Attempt, *APIError) {
	candidates := g.orderedProviders(req.Model)
	hintID, hintModel := g.splitHint(req.Model)
	var attempts []Attempt
	allowed := 0

	for _, p := range candidates {
		if ctx.Err() != nil {
			break
		}
		breaker := g.breakers[p.ID()]
		if !breaker.Allow(time.Now()) {
			continue
		}
		allowed++
		requested := requestedModelFor(p, req.Model, hintID, hintModel)
		if stream, ok := g.attemptStream(ctx, req, p, requested, &attempts); ok {
			return stream, p, attempts, nil
		}
	}

	if ctx.Err() != nil {
		return nil, nil, attempts, &APIError{Status: http.StatusServiceUnavailable, Message: "client request canceled", Type: "gateway_error", Code: "request_canceled"}
	}

	if allowed == 0 {
		g.logger.Warnf("all circuits are open; trying providers as a last resort (stream)")
		for _, p := range candidates {
			if ctx.Err() != nil {
				break
			}
			requested := requestedModelFor(p, req.Model, hintID, hintModel)
			if stream, ok := g.attemptStream(ctx, req, p, requested, &attempts); ok {
				return stream, p, attempts, nil
			}
		}
	}

	msg := "all providers failed"
	if len(attempts) > 0 {
		msg = fmt.Sprintf("all providers failed after %d attempt(s): %s", len(attempts), attempts[len(attempts)-1].Error)
	}
	return nil, nil, attempts, &APIError{Status: http.StatusServiceUnavailable, Message: msg, Type: "upstream_error", Code: "all_providers_failed"}
}

func (g *Gateway) attemptStream(ctx context.Context, req *ChatRequest, p Provider, requested string, attempts *[]Attempt) (*Stream, bool) {
	if len(p.Models()) == 0 {
		g.lazyProbe(ctx, p)
	}
	models := p.CandidateModels(requested)
	breaker := g.breakers[p.ID()]
	if len(models) == 0 {
		aerr := &AttemptError{Kind: "configuration", Message: "no model available for provider"}
		*attempts = append(*attempts, Attempt{Provider: p.ID(), Kind: aerr.Kind, Error: aerr.Message})
		breaker.Failure(time.Now(), aerr)
		return nil, false
	}

	var lastErr *AttemptError
	for _, model := range models {
		if ctx.Err() != nil {
			lastErr = &AttemptError{Kind: "canceled", Message: "request canceled"}
			break
		}
		start := time.Now()
		stream, aerr := p.OpenStream(ctx, req, model, p.Timeout())
		latency := time.Since(start)
		if aerr == nil {
			breaker.Success(time.Now(), latency)
			g.logger.Debugf("stream provider=%s model=%s first-chunk=%s", p.ID(), model, latency.Round(time.Millisecond))
			return stream, true
		}
		lastErr = aerr
		*attempts = append(*attempts, Attempt{
			Provider:  p.ID(),
			Model:     model,
			Status:    aerr.Status,
			Kind:      aerr.Kind,
			Error:     aerr.Error(),
			LatencyMS: latency.Milliseconds(),
		})
		g.logger.Warnf("stream provider=%s model=%s failed kind=%s status=%d: %s",
			p.ID(), model, aerr.Kind, aerr.Status, truncateText(aerr.Message, 200))
		if ctx.Err() != nil || aerr.Kind == "canceled" {
			break
		}
	}
	breaker.Failure(time.Now(), lastErr)
	return nil, false
}

func (g *Gateway) allModels() []ModelInfo {
	seen := map[string]bool{}
	out := make([]ModelInfo, 0, 64)
	add := func(m ModelInfo) {
		if m.ID == "" || seen[m.ID] {
			return
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	add(newModelInfo("auto", "gateway", g.started.Unix()))
	for _, p := range g.providers {
		if def := p.DefaultModel(); def != "" {
			add(newModelInfo(def, p.ID(), g.started.Unix()))
		}
		for _, m := range p.Models() {
			add(m)
		}
	}
	return out
}

func (g *Gateway) findModel(id string) (ModelInfo, bool) {
	for _, m := range g.allModels() {
		if m.ID == id {
			return m, true
		}
	}
	return ModelInfo{}, false
}

// ProviderStatus is the per-provider /v1/status view.
type ProviderStatus struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	BaseURL       string          `json:"base_url,omitempty"`
	Priority      int             `json:"priority"`
	DefaultModel  string          `json:"default_model,omitempty"`
	ModelsCount   int             `json:"models_count"`
	ModelsUpdated *time.Time      `json:"models_updated,omitempty"`
	Timeout       string          `json:"timeout"`
	Breaker       BreakerSnapshot `json:"breaker"`
}

func (g *Gateway) status() map[string]any {
	now := time.Now()
	providers := make([]ProviderStatus, 0, len(g.providers))
	priority := make([]string, 0, len(g.providers))
	for i, p := range g.providers {
		priority = append(priority, p.ID())
		ps := ProviderStatus{
			ID:           p.ID(),
			Kind:         p.Kind(),
			BaseURL:      p.BaseURL(),
			Priority:     i + 1,
			DefaultModel: p.DefaultModel(),
			ModelsCount:  len(p.Models()),
			Timeout:      p.Timeout().String(),
			Breaker:      g.breakers[p.ID()].Snapshot(now),
		}
		if up, ok := p.(interface{ ModelsUpdated() time.Time }); ok {
			if t := up.ModelsUpdated(); !t.IsZero() {
				ps.ModelsUpdated = &t
			}
		}
		providers = append(providers, ps)
	}
	return map[string]any{
		"service":        "freeai-gateway",
		"version":        Version,
		"uptime_seconds": int64(now.Sub(g.started).Seconds()),
		"priority":       priority,
		"providers":      providers,
	}
}
