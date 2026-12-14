# freeai-gateway

A single Go binary that puts a **keyless, OpenAI-compatible API** in front of
the free AI providers catalogued in:

- [RitOnchain/awesome-uncensored-ai-apis](https://github.com/RitOnchain/awesome-uncensored-ai-apis)
- [RitOnchain/awesome-free-ai-apis](https://github.com/RitOnchain/awesome-free-ai-apis)
- [OuterSpacee/free-ai-apis](https://github.com/OuterSpacee/free-ai-apis)

Point the official `openai` Python/JS SDK at it and get **automatic failover**
across providers and models. If one provider errors, times out, rate-limits,
returns an empty answer, or its circuit breaker is open, the request moves to
the next provider.

```
OpenAI SDK ──▶ freeai-gateway ──▶ APIsFreeLLM  (uncensored, fast)
                                ├▶ AI Horde     (uncensored, queue-based)
                                ├▶ HF Spaces    (Gradio, no key)
                                ├▶ OVH AI       (anonymous)
                                ├▶ VLM Run      (anonymous)
                                ├▶ Kilo AI      (anonymous free models)
                                ├▶ BlockRun     (keyless free models)
                                └▶ uncensored-llm.sbs (often down)
```

Go stdlib only — no third-party dependencies. See [PLAN.md](PLAN.md) for the
design document.

## Quick start

Requirements: Go 1.23+.

```bash
git clone <this repo> freeai-gateway   # or use this directory
cd freeai-gateway
export GATEWAY_API_KEY="$(openssl rand -hex 32)"   # fixed bearer token
make run                                          # go run ./cmd/gateway
```

The gateway listens on `:8080` and **requires that fixed bearer token on every
`/v1/*` request**. It will not start without `GATEWAY_API_KEY`. Use it exactly
like OpenAI:

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url="http://localhost:8080/v1",
    api_key=os.environ["GATEWAY_API_KEY"],
)

reply = client.chat.completions.create(
    model="auto",                       # gateway alias = failover chain
    messages=[{"role": "user", "content": "Write a two-line noir opening."}],
)
print(reply.choices[0].message.content)

# Legacy text completions are also available
legacy = client.completions.create(
    model="auto",
    prompt="Once upon a time",
    max_tokens=64,
)
print(legacy.choices[0].text)

# Streaming works too
stream = client.chat.completions.create(
    model="auto",
    messages=[{"role": "user", "content": "Count from 1 to 5."}],
    stream=True,
)
for chunk in stream:
    if chunk.choices and chunk.choices[0].delta.content:
        print(chunk.choices[0].delta.content, end="")
```

Or with curl:

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"Hello!"}]}'
```

Full runnable example: [`examples/openai_client.py`](examples/openai_client.py).

## Docker

The image is a small multi-stage build running as a non-root user. The token is
**not** baked into the image; pass it at runtime:

```bash
docker build -t freeai-gateway .
docker run --rm -p 8080:8080 \
  -e GATEWAY_API_KEY="$(openssl rand -hex 32)" \
  freeai-gateway
```

Or use Compose, which reads all settings from `.env`:

```bash
cp .env.example .env
# edit .env: set GATEWAY_API_KEY and HOST_PORT (pick any free host port)
docker compose up -d --build
docker compose port freeai-gateway 8080   # show the selected host port
```

`HOST_PORT` is only the host side; the container always listens on `8080`.
The service uses `restart: unless-stopped`, so it comes back after a reboot or
crash unless you explicitly stop it. Compose passes `.env` into the container
with `env_file`, and Docker Compose itself reads it for `${HOST_PORT}`.

`/healthz` stays unauthenticated so the container healthcheck can reach it;
everything under `/v1/` requires the bearer token. If you omit
`GATEWAY_API_KEY`, the container exits with a clear configuration error.

## Endpoints

| Method | Path | Description |
|---|---|---|
| `POST` | `/v1/chat/completions` | OpenAI chat completions, streaming and non-streaming |
| `POST` | `/v1/completions` | Legacy OpenAI text completions, emulated via chat completions and the same failover chain |
| `GET` | `/v1/models` | Aggregated model catalog (`auto` + every provider model) |
| `GET` | `/v1/models/{id}` | Retrieve one model (OpenAI SDK `models.retrieve`) |
| `GET` | `/v1/status` | Provider health, circuit state, counters, last errors |
| `GET` | `/healthz` | Liveness probe |
| `GET` | `/` | Service info JSON |
| `OPTIONS` | any | CORS preflight |

Legacy `/v1/completions` accepts a single string prompt (or an array with one
string), `stream`, `n`, `max_tokens`, sampling parameters and `stop`. Prompt
token arrays, multiple prompts, `suffix` and `echo` are not supported; use chat
completions for those features. All `/v1/*` endpoints require
`Authorization: Bearer <GATEWAY_API_KEY>`.
`/`, `/healthz` and CORS preflights are unauthenticated. Non-streaming responses are clean OpenAI JSON. The gateway strips promotional
fields some upstreams inject (for example `related_apis` from APIsFreeLLM) and
adds a non-standard `x_gateway` object with the provider, served model, attempt
count, failover flag and latency. The same information is exposed in
`X-Gateway-*` response headers, including for streams.

## How failover works

For every request the gateway builds a provider order:

1. Providers that **own the requested model** go first (still in configured
   priority order). Unknown model names and `auto` use the plain priority order.
2. Providers with an **open circuit** are skipped. After a cooldown, one
   half-open probe request is allowed; success closes the circuit, failure
   reopens it with exponential backoff (30s → 5m by default).
3. If **all** circuits are open, the gateway makes one last-resort pass through
   the priority list instead of failing immediately.

An attempt fails on: connection/TLS/DNS errors, timeouts, any non-2xx status,
invalid JSON/SSE, no choices, or an empty completion (no content, tool calls,
reasoning or refusal). For AI Horde, a second model is tried within the same
provider if the first one fails. For streams, failover is possible until the
first meaningful chunk is committed to the client; after that, the stream simply
ends and the gateway emits `data: [DONE]` if the upstream did not.

HTTP 429 `Retry-After` is honoured: it immediately opens the provider's circuit
for that period. Provider `/models` endpoints are probed in the background
(default every 60s); a failed probe opens the circuit immediately.

If every provider fails, you get HTTP 503 in OpenAI error format, plus an
`attempts` array describing each failed provider/model, status and latency.

### Choosing a provider or a specific model

Use the model IDs listed by `GET /v1/models`, for example:

```python
# Let the gateway choose (failover across everything)
model = "auto"

# Request a specific upstream model; if it fails, fall back to other providers
model = "free-ai"                                # APIsFreeLLM
model = "koboldcpp/Qwen3.5-35B-A3B-heretic-v2"   # AI Horde
model = "hf/Jamesb040/Uncensored-Text-Hermes-3-Llama-3.2-3B"  # HF Space
model = "gpt-oss-20b"                            # OVH
model = "qwen/qwen3.5-0.8b"                      # VLM Run
model = "nvidia/nemotron-3.5-lightning:free"     # Kilo
model = "nvidia/nemotron-3.5-lightning"          # BlockRun
```

You can also force a provider with `provider/model` syntax (the first path
segment must be a gateway provider ID):

```python
model = "apisfreellm/free-ai"
model = "aihorde/koboldcpp/Qwen3.5-35B-A3B-heretic-v2"
model = "ovh/gpt-oss-120b"
```

If the forced provider is unavailable, the request still falls back to the other
providers using their default models.

## Providers included (all keyless)

| ID | Source | Base URL | Key | Default model | Notes |
|---|---|---|---|---|---|
| `apisfreellm` | uncensored list | `https://api.apillmfree.com/v1` | `none` | `free-ai` | ~35B uncensored fine-tune; 1 req/s, 2 parallel, 10k req/day per IP; responses contain `related_apis` (stripped) |
| `aihorde` | uncensored list | `https://oai.aihorde.net/v1` | anonymous `0000000000` | live uncensored/heretic model | Volunteer GPUs, queue-based, can be slow; models come and go; picks lowest-queue uncensored model from live `/models` |
| `hfspaces` | both lists | `https://<space>.hf.space` | none | `hf/Jamesb040/Uncensored-Text-Hermes-3-Llama-3.2-3B` | Gradio adapter (POST call + SSE), needs `session_hash`; ZeroGPU Spaces reject anonymous calls; tested CPU Space wakes/sleeps |
| `ovh` | free list | `https://oai.endpoints.kepler.ai.cloud.ovh.net/v1` | none | `gpt-oss-20b` | Anonymous 2 requests/min per IP **per model**; 17 chat models in allowlist |
| `vlmrun` | free list | `https://gateway.vlm.run/v1/openai` | none | `qwen/qwen3.5-0.8b` | Anonymous 10/min, 30/hr per IP; most other models require billing |
| `kilo` | free list | `https://ai-gateway.kilo.ai/api/v1` | none | `nvidia/nemotron-3.5-lightning:free` | Anonymous allowed; `isFree` models only; 200 req/hour per IP |
| `blockrun` | free list | `https://blockrun.ai/api/v1` | none | `nvidia/nemotron-3.5-lightning` | 9 free models; can return 429 “capacity exhausted” (fast failover); read the served `model` field |
| `uncensored-llm` | uncensored list | `https://uncensored-llm.sbs/v1` | `none` | `uncensored-llm-70b` | Included for completeness; was returning HTTP 522 during testing, circuit breaker skips it |
| `ollama` | local | `http://localhost:11434/v1` | none | `OLLAMA_MODEL` or first live model | Opt-in: `GATEWAY_ENABLE_LOCAL=true` |
| `lmstudio` | local | `http://localhost:1234/v1` | none | `LMSTUDIO_MODEL` or first live model | Opt-in: `GATEWAY_ENABLE_LOCAL=true` |

“No key” refers to the upstream API. APIs that need accounts/keys (Inferway,
Kitani, Pollinations, Groq, OpenRouter, etc.) are intentionally not included;
they can be added as OpenAI providers with a base URL + key.

### Notes on the source lists

- `OuterSpacee/free-ai-apis` mostly lists paid/keyed providers; the only
  chat-relevant `Auth: None` entries are Hugging Face Spaces, Ollama and LM
  Studio. Puter is keyless but requires each end user to sign in to Puter, so it
  is not usable as a server-side keyless upstream.
- `awesome-free-ai-apis` contributed BlockRun, Kilo, OVH and VLM Run (all verified
  live without credentials on 2026-12-14) in addition to AI Horde.
- `awesome-uncensored-ai-apis` contributed AI Horde, APIsFreeLLM, HF Spaces and
  uncensored-llm.sbs.

## Configuration

All settings are environment variables:

| Variable | Default | Description |
|---|---|---|
| `GATEWAY_ADDR` | `:8080` | Listen address (`PORT` is used if `GATEWAY_ADDR` is unset) |
| `GATEWAY_PROVIDERS` | built-in 8-provider order | Comma-separated provider IDs **in priority order**; only these are enabled |
| `GATEWAY_ENABLE_LOCAL` | `false` | Append `ollama,lmstudio` to the provider list |
| `GATEWAY_API_KEY` | **required** | Fixed bearer token. `/v1/*` requires `Authorization: Bearer <key>`; the gateway refuses to start without it |
| `GATEWAY_ATTEMPT_TIMEOUT` | per-provider | Override all per-attempt timeouts (e.g. `45s`); for streams this is the first-token timeout |
| `GATEWAY_HEALTH_INTERVAL` | `60s` | Background `/models` probe interval; `0` disables periodic probing (startup probe still runs) |
| `GATEWAY_CIRCUIT_THRESHOLD` | `2` | Consecutive chat failures before a circuit opens (health-probe failures open immediately) |
| `GATEWAY_CIRCUIT_COOLDOWN` | `30s` | Initial circuit cooldown |
| `GATEWAY_CIRCUIT_MAX_COOLDOWN` | `5m` | Maximum exponential cooldown |
| `GATEWAY_AIHORDE_API_KEY` | `0000000000` | Anonymous key; set a registered key for better Horde queue priority |
| `OLLAMA_BASE_URL` / `OLLAMA_MODEL` | `http://localhost:11434/v1` / auto | Local Ollama provider |
| `LMSTUDIO_BASE_URL` / `LMSTUDIO_MODEL` | `http://localhost:1234/v1` / auto | Local LM Studio provider |
| `GATEWAY_LOG_LEVEL` | `info` | `debug` logs every attempt and failover |

Examples:

```bash
export GATEWAY_API_KEY="$(openssl rand -hex 32)"   # required for all runs

# Put the uncensored providers first, no generic fallbacks
GATEWAY_PROVIDERS=apisfreellm,aihorde,hfspaces ./bin/freeai-gateway

# Include local Ollama at the end of the fallback chain
GATEWAY_ENABLE_LOCAL=true OLLAMA_MODEL=dolphin3 ./bin/freeai-gateway

# Rotate the fixed client token by restarting with a new value
GATEWAY_API_KEY="$(openssl rand -hex 32)" ./bin/freeai-gateway
```

## Debugging

```bash
curl -s -H "Authorization: Bearer $GATEWAY_API_KEY" \
  localhost:8080/v1/status | python3 -m json.tool
```

shows each provider's priority, circuit state (`closed` / `open` / `half-open`),
cooldown, request/success/failure counters, last error, last latency, model
count and last model refresh. Use `GATEWAY_LOG_LEVEL=debug` for per-attempt logs.
Prompts and completions are never logged.

## Development

```bash
make test     # go test ./...
make vet      # go vet ./...
make build    # bin/freeai-gateway
GATEWAY_API_KEY="$(openssl rand -hex 32)" make run
make docker   # docker build -t freeai-gateway:latest .
```

Project layout:

```
cmd/gateway/main.go          entrypoint
internal/config/             environment configuration
internal/gateway/
  types.go                   request/response types, helpers, SSE synthesis
  breaker.go                 per-provider circuit breaker
  openai.go                  OpenAI-compatible adapter + SSE proxy/failover
  gradio.go                  Hugging Face Spaces (Gradio call + SSE) adapter
  providers.go               provider catalog and construction
  gateway.go                 routing, failover orchestration, health loop, status
  http.go                    HTTP handlers, auth, CORS, error format
examples/openai_client.py    openai Python SDK demo
```

To add another keyless OpenAI-compatible provider, add a constructor case in
`internal/gateway/providers.go` with its base URL, default model and static model
list, then add its ID to `providerTimeouts()` and `GATEWAY_PROVIDERS`.

To add another Hugging Face Space, add a tested `gradioSpaceSpec` (slug, endpoint
and argument order/types) to `defaultGradioSpaces()`.

## Limitations & responsible use

- **Free endpoints are shared, rate-limited and change often.** This gateway
  fails over; it does not bypass provider limits. Adding fake accounts or keys to
  dodge limits violates most providers' terms.
- **No privacy on free providers.** Prompts may be logged or used to improve
  services. Never send secrets, credentials or personal data.
- **HF Spaces are especially flaky.** ZeroGPU Spaces often reject anonymous
  calls; the bundled Space is a CPU demo and may sleep.
- **Uncensored means fewer refusals, not permission.** Use only for lawful
  purposes, follow each provider's terms and model licences, and treat adult
  content as 18+.
- The upstreams may return refusals or content you dislike; the gateway does not
  judge or filter content, it only retries technical failures.
- **A fixed bearer token is mandatory.** Every `/v1/*` call must send
  `Authorization: Bearer <GATEWAY_API_KEY>`. Treat the token as a secret; rotate
  it by changing the environment variable and restarting. Put a reverse proxy /
  rate limit in front if the gateway is exposed to the internet.
- Not affiliated with any provider or with the awesome-list maintainers.

## License

MIT for this gateway's code. The listed APIs and models keep their own terms
and licences.
