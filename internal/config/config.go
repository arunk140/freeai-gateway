// Package config loads gateway configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultProviders is the built-in failover priority order. It starts with the
// keyless uncensored providers from awesome-uncensored-ai-apis (fastest first,
// with the currently unreliable uncensored-llm.sbs placed last) and then adds
// the keyless providers discovered via awesome-free-ai-apis.
const DefaultProviders = "apisfreellm,aihorde,hfspaces,ovh,vlmrun,kilo,blockrun,uncensored-llm"

// Config holds all runtime settings for the gateway.
type Config struct {
	Addr     string
	APIKey   string // required fixed inbound bearer token
	LogLevel string

	Providers   []string // enabled provider ids in failover priority order
	EnableLocal bool     // append local Ollama / LM Studio providers

	AttemptTimeout     time.Duration // 0 = per-provider defaults
	HealthInterval     time.Duration // 0 disables background probing
	CircuitThreshold   int
	CircuitCooldown    time.Duration
	CircuitMaxCooldown time.Duration

	AIHordeKey      string
	OllamaBaseURL   string
	OllamaModel     string
	LMStudioBaseURL string
	LMStudioModel   string

	ChatBodyLimit int64
}

// Load reads configuration from the environment, applying defaults.
func Load() (Config, error) {
	c := Config{
		Addr:               ":8080",
		LogLevel:           "info",
		AttemptTimeout:     0,
		HealthInterval:     60 * time.Second,
		CircuitThreshold:   2,
		CircuitCooldown:    30 * time.Second,
		CircuitMaxCooldown: 5 * time.Minute,
		AIHordeKey:         "0000000000",
		OllamaBaseURL:      "http://localhost:11434/v1",
		LMStudioBaseURL:    "http://localhost:1234/v1",
		ChatBodyLimit:      4 << 20,
	}

	if v := strings.TrimSpace(os.Getenv("GATEWAY_ADDR")); v != "" {
		c.Addr = v
	} else if p := strings.TrimSpace(os.Getenv("PORT")); p != "" {
		c.Addr = ":" + strings.TrimPrefix(p, ":")
	}

	c.APIKey = strings.TrimSpace(os.Getenv("GATEWAY_API_KEY"))
	if c.APIKey == "" {
		return c, fmt.Errorf("GATEWAY_API_KEY is required: set a fixed bearer token for the gateway")
	}
	if v := strings.TrimSpace(os.Getenv("GATEWAY_LOG_LEVEL")); v != "" {
		c.LogLevel = strings.ToLower(v)
	}

	providersRaw := strings.TrimSpace(os.Getenv("GATEWAY_PROVIDERS"))
	if providersRaw == "" {
		providersRaw = DefaultProviders
	}
	c.Providers = splitList(providersRaw)

	var err error
	if c.EnableLocal, err = envBool("GATEWAY_ENABLE_LOCAL", false); err != nil {
		return c, err
	}
	if c.AttemptTimeout, err = envDuration("GATEWAY_ATTEMPT_TIMEOUT", 0); err != nil {
		return c, err
	}
	if c.HealthInterval, err = envDurationAllowZero("GATEWAY_HEALTH_INTERVAL", 60*time.Second); err != nil {
		return c, err
	}
	if c.CircuitThreshold, err = envInt("GATEWAY_CIRCUIT_THRESHOLD", 2); err != nil {
		return c, err
	}
	if c.CircuitCooldown, err = envDuration("GATEWAY_CIRCUIT_COOLDOWN", 30*time.Second); err != nil {
		return c, err
	}
	if c.CircuitMaxCooldown, err = envDuration("GATEWAY_CIRCUIT_MAX_COOLDOWN", 5*time.Minute); err != nil {
		return c, err
	}

	if c.CircuitThreshold < 1 {
		return c, fmt.Errorf("GATEWAY_CIRCUIT_THRESHOLD must be >= 1")
	}
	if c.CircuitMaxCooldown < c.CircuitCooldown {
		c.CircuitMaxCooldown = c.CircuitCooldown
	}

	if v := strings.TrimSpace(os.Getenv("GATEWAY_AIHORDE_API_KEY")); v != "" {
		c.AIHordeKey = v
	}
	if v := strings.TrimSpace(os.Getenv("OLLAMA_BASE_URL")); v != "" {
		c.OllamaBaseURL = strings.TrimRight(v, "/")
	}
	c.OllamaModel = strings.TrimSpace(os.Getenv("OLLAMA_MODEL"))
	if v := strings.TrimSpace(os.Getenv("LMSTUDIO_BASE_URL")); v != "" {
		c.LMStudioBaseURL = strings.TrimRight(v, "/")
	}
	c.LMStudioModel = strings.TrimSpace(os.Getenv("LMSTUDIO_MODEL"))

	if c.EnableLocal {
		for _, id := range []string{"ollama", "lmstudio"} {
			if !contains(c.Providers, id) {
				c.Providers = append(c.Providers, id)
			}
		}
	}

	return c, nil
}

func splitList(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func envBool(name string, def bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def, fmt.Errorf("invalid %s=%q: expected true/false", name, v)
	}
	return b, nil
}

func envInt(name string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def, fmt.Errorf("invalid %s=%q: expected integer", name, v)
	}
	return n, nil
}

func envDuration(name string, def time.Duration) (time.Duration, error) {
	d, err := envDurationAllowZero(name, def)
	if err != nil {
		return def, err
	}
	if d < 0 {
		return def, fmt.Errorf("invalid %s: must be >= 0", name)
	}
	return d, nil
}

func envDurationAllowZero(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def, fmt.Errorf("invalid %s=%q: expected duration like 30s or 2m", name, v)
	}
	if d < 0 {
		return def, fmt.Errorf("invalid %s: must be >= 0", name)
	}
	return d, nil
}
