package config

import "testing"

func TestLoadDefaults(t *testing.T) {
	t.Setenv("GATEWAY_API_KEY", "test-token")
	for _, key := range []string{
		"GATEWAY_ADDR", "PORT", "GATEWAY_LOG_LEVEL",
		"GATEWAY_PROVIDERS", "GATEWAY_ENABLE_LOCAL", "GATEWAY_ATTEMPT_TIMEOUT",
		"GATEWAY_HEALTH_INTERVAL", "GATEWAY_CIRCUIT_THRESHOLD",
		"GATEWAY_CIRCUIT_COOLDOWN", "GATEWAY_CIRCUIT_MAX_COOLDOWN",
		"GATEWAY_AIHORDE_API_KEY", "OLLAMA_BASE_URL", "OLLAMA_MODEL",
		"LMSTUDIO_BASE_URL", "LMSTUDIO_MODEL",
	} {
		t.Setenv(key, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if cfg.Addr != ":8080" {
		t.Fatalf("addr = %q", cfg.Addr)
	}
	if len(cfg.Providers) != 8 || cfg.Providers[0] != "apisfreellm" || cfg.Providers[7] != "uncensored-llm" {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
	if cfg.APIKey != "test-token" {
		t.Fatalf("api key = %q", cfg.APIKey)
	}
	if cfg.AIHordeKey != "0000000000" || cfg.CircuitThreshold != 2 {
		t.Fatalf("defaults = %#v", cfg)
	}
}

func TestLoadOverridesAndLocalProviders(t *testing.T) {
	t.Setenv("GATEWAY_API_KEY", "test-token")
	t.Setenv("GATEWAY_ADDR", "")
	t.Setenv("PORT", "9999")
	t.Setenv("GATEWAY_PROVIDERS", " apisfreellm , ovh,apisfreellm ")
	t.Setenv("GATEWAY_ENABLE_LOCAL", "true")
	t.Setenv("GATEWAY_CIRCUIT_COOLDOWN", "10s")
	t.Setenv("GATEWAY_CIRCUIT_MAX_COOLDOWN", "5s")
	t.Setenv("GATEWAY_ATTEMPT_TIMEOUT", "7s")
	t.Setenv("OLLAMA_MODEL", "dolphin3")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if cfg.Addr != ":9999" {
		t.Fatalf("addr = %q", cfg.Addr)
	}
	want := []string{"apisfreellm", "ovh", "ollama", "lmstudio"}
	if len(cfg.Providers) != len(want) {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
	for i := range want {
		if cfg.Providers[i] != want[i] {
			t.Fatalf("providers = %#v", cfg.Providers)
		}
	}
	if cfg.CircuitMaxCooldown != cfg.CircuitCooldown {
		t.Fatalf("max cooldown should be raised to cooldown: %#v", cfg)
	}
	if cfg.AttemptTimeout.String() != "7s" {
		t.Fatalf("attempt timeout = %s", cfg.AttemptTimeout)
	}
}

func TestLoadRequiresAPIKey(t *testing.T) {
	t.Setenv("GATEWAY_API_KEY", "")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when GATEWAY_API_KEY is missing")
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	t.Setenv("GATEWAY_API_KEY", "test-token")
	t.Setenv("GATEWAY_CIRCUIT_THRESHOLD", "nope")
	if _, err := Load(); err == nil {
		t.Fatal("expected error")
	}
	t.Setenv("GATEWAY_CIRCUIT_THRESHOLD", "2")
	t.Setenv("GATEWAY_HEALTH_INTERVAL", "-1s")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for negative interval")
	}
}
