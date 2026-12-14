# PLAN — Keyless AI API Gateway (Go)

## Goal

Build a single-binary Go HTTP gateway that exposes an **OpenAI-compatible API**
(`/v1/chat/completions`, `/v1/models`) and fans requests out across the
**keyless** LLM providers catalogued in the three source lists below, with
**automatic failover** between providers (and models where a provider hosts
several). It must work with the official `openai` Python library by pointing
`base_url` at this gateway.

## Source lists reviewed (2026-12-14)

1. `RitOnchain/awesome-uncensored-ai-apis`
   - Keyless: **AI Horde** (`https://oai.aihorde.net/v1`, anonymous key
     `0000000000`), **APIsFreeLLM** (`https://api.apillmfree.com/v1`, model
     `free-ai`), **Hugging Face Spaces / Gradio** (public Spaces, no key),
     **uncensored-llm.sbs** (`https://uncensored-llm.sbs/v1`, 3 models).
   - Not included: providers that need an account/API key (Inferway, Kitani,
     Pollinations, etc.).
2. `OuterSpacee/free-ai-apis`
   - No-auth chat-relevant entries: **Hugging Face Spaces** (already included),
     **Ollama** / **LM Studio** (local, no key; opt-in), **Puter** (requires an
     end-user Puter login, not usable as a server-side keyless upstream).
     Other `None` entries are local/non-chat tools (TTS, translation, search),
     out of scope for an OpenAI chat gateway.
3. `RitOnchain/awesome-free-ai-apis`
   - Keyless / anonymous-capable OpenAI-compatible providers discovered there:
     **BlockRun** (`https://blockrun.ai/api/v1`, 9 free models, no key),
     **Kilo AI Gateway** (`https://ai-gateway.kilo.ai/api/v1`, `isFree` models,
     anonymous allowed), **OVH AI Endpoints**
     (`https://oai.endpoints.kepler.ai.cloud.ovh.net/v1`, anonymous 2 RPM per
     IP per model), **VLM Run Gateway** (`https://gateway.vlm.run/v1/openai`,
     anonymous, model `qwen/qwen3.5-0.8b` verified working keyless).
     **AI Horde** overlaps list 1. All other listed providers require keys.

### Live probe results (2026-12-14, keyless)

| Provider | Models endpoint | Chat completion | Notes |
|---|---|---|---|
| APIsFreeLLM | 200, `free-ai` | 200 OK | strips promotional `related_apis` field |
| AI Horde | 200, ~24 live models | 200 OK | queue-based; per-model workers/queue in `x_horde` |
| HF Spaces (Jamesb040/…Hermes-3-3B) | `/gradio_api/info` 200 | 200 OK via Gradio call + SSE | needs `session_hash`; ZeroGPU Spaces reject anonymous calls |
| uncensored-llm.sbs | 522 | 522 | included, will be circuit-broken |
| BlockRun | 200 (9 free of 124) | ok, sometimes 429 "capacity exhausted" | filter `billing_mode=free` / zero price |
| Kilo AI Gateway | 200 (`isFree` models) | 200 OK on `:free` model | `kilo-auto/free` was slow; default concrete model |
| OVH AI Endpoints | 200 | 200 OK | 2 RPM/IP/model; filter to chat models |
| VLM Run Gateway | 200 | 200 OK for `qwen/qwen3.5-0.8b` | other models returned 401 (billing) |
| Ollama / LM Studio | local | opt-in | disabled unless enabled |

> Free endpoints change; the gateway's circuit breaker, live model refresh and
> configurable ordering handle providers disappearing at runtime.

## Architecture

```
cmd/gateway/main.go         entrypoint, config, signal handling
internal/config/            env parsing (GATEWAY_*)
internal/gateway/
  types.go                  OpenAI request/response helpers, errors, metadata
  breaker.go                per-provider circuit breaker (closed/open/half-open)
  openai.go                 OpenAI-compatible upstream adapter (HTTP + SSE)
  gradio.go                 Hugging Face Spaces Gradio adapter (call + SSE)
  gateway.go                orchestration: routing, failover, health loop, model cache
  http.go                   HTTP handlers, middleware, OpenAI error format
  *_test.go                 unit + integration tests with fake upstreams
examples/openai_client.py   openai Python library demo (normal + streaming + models)
README.md, Makefile, .gitignore
```

Go stdlib only (no third-party dependencies) so it builds offline.

## Provider set & default priority

Built-in keyless providers are tried in this order (overridable with
`GATEWAY_PROVIDERS`):

1. `apisfreellm` — uncensored `free-ai`, fast; strips `related_apis`.
2. `aihorde` — uncensored models; picks healthiest uncensored/heretic model
   from live `/models` (workers > 0, lowest queue), tries a second model on
   model-level failure.
3. `hfspaces` — Gradio Spaces adapter (default tested Space:
   `Jamesb040/Uncensored-Text-Hermes-3-Llama-3.2-3B`), synthesized streaming.
4. `ovh` — anonymous OVH AI Endpoints, chat-model allowlist, default `gpt-oss-20b`.
5. `vlmrun` — anonymous VLM Run, default `qwen/qwen3.5-0.8b`.
6. `kilo` — Kilo AI Gateway free models, default `nvidia/nemotron-3.5-lightning:free`.
7. `blockrun` — BlockRun free models, default `nvidia/nemotron-3.5-lightning`.
8. `uncensored-llm` — `uncensored-llm.sbs`, static models, default `uncensored-llm-70b`.
9. Optional opt-in (`GATEWAY_ENABLE_LOCAL=true`): `ollama`, `lmstudio`.

## Failover algorithm

For each `POST /v1/chat/completions`:

1. Validate locally (JSON, non-empty `messages`, size limit). Bad input → 400,
   never sent upstream.
2. Build candidate provider order:
   - Starting from priority order, if circuits are closed.
   - If the requested `model` belongs to a provider (live model list + static
     catalog), move that provider to the front.
   - Unknown / empty / `auto` model → plain priority order.
   - Providers with an open circuit are skipped. If **all** are open, ignore
     circuits and try all in priority order.
3. For each provider attempt:
   - Compute upstream model: requested model if owned by this provider,
     otherwise the provider's default model.
   - Apply per-attempt timeout (first-token timeout for streams).
   - `openai` upstreams: POST `/chat/completions`; forward unknown fields.
   - `gradio` upstreams: map messages/params to the Space API template, POST
     `/gradio_api/call/<api>`, then read SSE result.
4. Failure = transport error, timeout, any non-2xx status, invalid JSON/SSE,
   missing choices, or an empty completion (no content/tool_calls/reasoning).
   On failure: record breaker failure (honouring `Retry-After` on 429), append
   attempt details, move to next provider.
5. On success: record breaker success, clean response (`related_apis` removed,
   `object`/`model`/`id` normalised), add `x_gateway` metadata, set
   `X-Gateway-Provider` / `X-Gateway-Model` / `X-Gateway-Attempts` headers.
6. If everything fails: HTTP 503 with OpenAI-style error JSON containing every
   attempt (provider, model, status/error, latency).

### Streaming (`"stream": true`)

- Upstream OpenAI SSE is proxied. Failover is allowed **until the first
  meaningful chunk** (non-empty content/tool_calls/reasoning delta or
  finish_reason) has been committed; role-only preamble chunks are buffered.
  Errors or `[DONE]` before commit trigger the next provider.
- Gradio and non-SSE upstreams are converted into a valid OpenAI SSE stream
  (role chunk → content chunks → finish chunk with usage → `[DONE]`).
- Response headers carry the actual provider/model before the body starts.

## Circuit breaker

- Per-provider state machine: closed → open after `threshold` consecutive
  failures (default 2); cooldown doubles per consecutive open, capped at
  `maxCooldown` (default 30s → 300s).
- Open providers are skipped until cooldown expires; then a single half-open
  probe request is allowed. Success closes the circuit; failure reopens it.
- HTTP 429 uses `Retry-After` (capped) as cooldown hint.
- Background health loop (default 60s) probes `/models` (or Gradio info) for
  each provider, refreshes model catalogs and updates breaker state. Initial
  probe runs asynchronously at startup; static fallback catalogs make
  `/v1/models` and routing work immediately.

## HTTP API

| Method | Path | Purpose |
|---|---|---|
| POST | `/v1/chat/completions` | OpenAI chat completions (stream + non-stream, failover) |
| POST | `/v1/completions` | Legacy text completions, emulated via chat completions (single string prompt) |
| GET | `/v1/models` | Aggregated model catalog (live cache + static fallback + `auto`) |
| GET | `/v1/models/{id}` | Retrieve one model (OpenAI SDK compatibility) |
| GET | `/v1/status` | Provider health, breaker state, counters, last errors |
| GET | `/healthz` | Liveness probe |
| GET | `/` | Service info JSON |
| OPTIONS | any | CORS preflight |

OpenAI error shape: `{"error":{"message","type","param","code"}}`.
Inbound auth: a fixed bearer token is mandatory. `GATEWAY_API_KEY` must be set
at startup and every `/v1/*` request must send `Authorization: Bearer <key>`.
`/healthz` stays public for container health checks.

## Configuration (env)

| Variable | Default | Meaning |
|---|---|---|
| `GATEWAY_ADDR` | `:8080` | listen address (`PORT` honoured if set) |
| `GATEWAY_PROVIDERS` | built-in order | comma-separated provider ids, in priority order |
| `GATEWAY_ENABLE_LOCAL` | `false` | append `ollama,lmstudio` |
| `GATEWAY_API_KEY` | **required** | fixed inbound bearer token |
| `GATEWAY_ATTEMPT_TIMEOUT` | per-provider | override all attempt timeouts (Go duration) |
| `GATEWAY_HEALTH_INTERVAL` | `60s` | background probe interval (0 disables) |
| `GATEWAY_CIRCUIT_THRESHOLD` | `2` | failures before opening circuit |
| `GATEWAY_CIRCUIT_COOLDOWN` | `30s` | initial cooldown |
| `GATEWAY_CIRCUIT_MAX_COOLDOWN` | `5m` | max cooldown |
| `GATEWAY_AIHORDE_API_KEY` | `0000000000` | optional registered Horde key |
| `OLLAMA_BASE_URL` / `OLLAMA_MODEL` | `http://localhost:11434/v1` | local provider |
| `LMSTUDIO_BASE_URL` / `LMSTUDIO_MODEL` | `http://localhost:1234/v1` | local provider |
| `GATEWAY_LOG_LEVEL` | `info` | `debug` logs attempts/failovers |

## Verification & tests

- Unit tests with `httptest` fake upstreams:
  - failover on 500/429/timeout and success on later provider
  - model-owner prioritisation
  - empty-content failure triggers failover
  - circuit opens after threshold, skips provider, half-open probe recovery
  - streaming: failover before first token; no failover after commit; synthesized
    stream for Gradio/non-stream upstream; `[DONE]` framing
  - `related_apis` stripped and `x_gateway` metadata added
  - Gradio adapter (fake call + SSE endpoints)
  - `/v1/models` aggregation, `/v1/status`, optional auth, validation errors
- `go vet ./...`, `go test ./...`, `go build ./...`
- Multi-stage Dockerfile (non-root runtime) + Compose example; container build
  and token enforcement tested with Docker
- Live smoke test against real providers with curl and the Python `openai`
  library (if installed; otherwise via HTTP check) including forced failover by
  disabling the first provider via `GATEWAY_PROVIDERS`.
- Commit work to local git repository.

## Out of scope

- Non-chat endpoints (embeddings, images, audio, moderation).
- Providers requiring API keys or accounts (list documents them for future
  extension; adding one is a config entry in `openai.go`).
- Persistence of health stats (in-memory only).
