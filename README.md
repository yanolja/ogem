# Ogem

Ogem is a high-performance, single-binary AI gateway written in **Go 1.26+**. It exposes both the full **OpenAI API** and the native **Anthropic Messages API** (`/v1/messages`) across OpenAI, Anthropic, Google Gemini/Vertex AI, AWS Bedrock, xAI, Mistral, Cohere, Groq, and custom OpenAI-compatible providers—in a single static binary (~25 MB RAM, <20 ms cold start, zero Python/Postgres/Prisma overhead).

All security, governance, routing, caching, and multi-tenancy features are **100% Apache 2.0 and always free—never paywalled**.

---

## Why Ogem vs. LiteLLM

| Capability | Ogem (Go 1.26+) | LiteLLM Proxy |
|---|---|---|
| **Runtime Footprint** | Single static binary (~25 MB RAM, <20 ms startup) | Python runtime + Postgres + Prisma |
| **Enterprise Security & Governance** | Always free, Apache 2.0 (SSO/JWT/OAuth2, virtual keys, RBAC, PII redaction, audit logs) | Many security/SSO/audit features gated behind Enterprise license |
| **Dual-Protocol Routing** | Native OpenAI APIs **and** Anthropic `/v1/messages` routed to *any* provider (works directly with Claude Code) | Primary OpenAI focus; cross-protocol adapters vary |
| **Speculative / Hedged Multi-Region** | Built-in (`hedge.enabled: true`): races #2 region after `hedge_delay` with `max_hedge_rate` cap & instant loser cancellation | Not native |
| **Zero-Downtime Config Hot-Reload** | Atomic reload via `SIGHUP` or `POST /admin/api/reload` | Restart or DB sync required |
| **Durable Persistence** | Atomic local disk snapshot (`KEY_STORE_PATH`) + optional Valkey HA | Requires external PostgreSQL |
| **Real-Time Attribution Headers** | `X-Request-ID`, `X-Ogem-Provider`, `X-Ogem-Region`, `X-Ogem-Model`, `X-Ogem-Latency-Ms`, `X-Ogem-Overhead-Us`, `X-Ogem-Cost-USD`, `X-Ogem-Cache`, `X-Ogem-Hedged` | Partial |
| **Streaming SSE PII Redaction** | Boundary-safe lookahead buffer catches PII split across SSE tokens | Mostly non-streaming / buffered |

---

## Key Capabilities

### Dual-Protocol Universal API
- **OpenAI-Compatible Endpoints**:
  - `POST /v1/chat/completions` — sync + real SSE streaming, vision (`image_url`), reasoning parameters, prompt caching, tool/function calling
  - `POST /v1/responses` — OpenAI Responses API
  - `POST /v1/completions` — legacy text completions
  - `POST /v1/embeddings` — vector embeddings
  - `POST /v1/images/generations` — image generation
  - `POST /v1/audio/transcriptions`, `POST /v1/audio/translations`, `POST /v1/audio/speech` — audio STT/TTS
  - `POST /v1/moderations` — content moderation
  - `/v1/files`, `/v1/fine_tuning/jobs` — tenant-scoped file & fine-tuning management
  - `/v1/batches` — asynchronous batch jobs (plus inline `@batch` suffix routing)
  - `GET /v1/models` — unified model catalog
  - `POST /v1/rerank` — document reranking
  - `POST /v1/tokens/count` — token counting
- **Native Anthropic Messages API**:
  - `POST /v1/messages` & `POST /v1/messages/count_tokens`
  - Accepts `x-api-key` or `Authorization: Bearer`
  - Transparently translates and routes requests to **any** configured backend (Claude, Vertex `vclaude`, Bedrock, OpenAI, Gemini/Vertex, xAI, Mistral, Cohere, Groq) — drop-in compatible with **Claude Code** and official Anthropic SDKs
- **Operational & Admin Endpoints**:
  - `GET /healthz`, `GET /readyz`, `GET /health` — liveness, readiness, and detailed health status
  - `GET /metrics` — Prometheus metrics
  - `/admin/api/*` — master-key protected management APIs including `POST /admin/api/reload`
  - `/routing/api/*` — routing introspection and live strategy controls

### Fail-Closed Zero-Trust Security (Always Free)
- **Fail-Closed Authentication (`auth.Gate`)**: Denies unauthenticated requests by default unless `ALLOW_UNAUTHENTICATED=true` is explicitly set for local development.
- **Constant-Time Secret Verification**: Master keys and virtual keys are compared in constant time; virtual keys support per-key rate limits, model allowlists, and spend budgets.
- **Socket-Level SSRF Dial-Control (`image.Policy`)**: Enforces IP validation at socket dial time for multimodal `image_url` downloads and remote `CONFIG_SOURCE` fetches, blocking loopback, RFC1918 private networks, link-local, and cloud metadata endpoints (`169.254.169.254`).
- **Bounded HTTP Body Tiers**: Strict request body limits by route class (`64 KiB` control/admin, `1 MiB` standard inference JSON, `32 MiB` multipart audio/file uploads).
- **Tenant-Scoped Storage (`files.Scope`)**: Files and fine-tuning jobs are strictly isolated per tenant/key.
- **Explicit CORS (`CORS_ALLOWED_ORIGINS`)**: No permissive wildcard origin reflection.
- **OpenAI-Standard JSON Error Envelopes**: Consistent `{"error": {"message", "type", "param", "code"}}` responses across all endpoints.
- **Streaming SSE PII Redaction**: Boundary-safe lookahead redaction catches PII even when tokens split sensitive strings across consecutive SSE frames.

### Go-Native Performance & Reliability
- **Smart Multi-Region Routing**: Latency, cost, round-robin, least-connections, performance-based, and adaptive strategies with per-endpoint circuit breakers.
- **Speculative / Hedged Requests**: Optional `hedge.enabled: true` races a secondary region after `hedge_delay` (capped by `max_hedge_rate`), returning the fastest response and immediately cancelling the loser.
- **Atomic Config Hot-Reload**: Reload provider/model/routing configs without dropping in-flight connections via `kill -HUP <pid>` or `POST /admin/api/reload`.
- **Single-Binary Durable Persistence**: Atomic disk snapshots via `KEY_STORE_PATH` for virtual keys & usage without an external database, plus optional **Valkey** (`VALKEY_ENDPOINT`) for multi-instance HA state & distributed caching.
- **Real-Time Attribution Headers**: Every inference response includes:
  - `X-Request-ID`, `X-Ogem-Provider`, `X-Ogem-Region`, `X-Ogem-Model`
  - `X-Ogem-Latency-Ms`, `X-Ogem-Overhead-Us`, `X-Ogem-Cost-USD`
  - `X-Ogem-Cache`, `X-Ogem-Hedged`

---

## Quick Start

### Using Docker

```bash
docker pull ynext/ogem:latest
docker run -p 8080:8080 \
  -e OPEN_GEMINI_API_KEY="ogem-master-secret" \
  -e OPENAI_API_KEY="sk-..." \
  -e CLAUDE_API_KEY="sk-ant-..." \
  -e GENAI_STUDIO_API_KEY="AIza..." \
  -e CONFIG_SOURCE="/app/config.yaml" \
  -v "$(pwd)/config.yaml:/app/config.yaml:ro" \
  ynext/ogem:latest
```

### Building from Source (Go 1.26+)

```bash
go build -o ogem ./cmd/main.go
OPEN_GEMINI_API_KEY="ogem-master-secret" \
OPENAI_API_KEY="sk-..." \
./ogem
```

> **Local development only:** Ogem is fail-closed by default. If you intentionally want to run without an API key locally, set `ALLOW_UNAUTHENTICATED=true`.

### Calling Ogem

#### OpenAI Chat Completions (cURL)

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-astra",
    "messages": [
      {"role": "user", "content": "Explain hedged multi-region routing in two sentences."}
    ]
  }'
```

#### OpenAI Responses API

```bash
curl http://localhost:8080/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-sol",
    "input": "Summarize the benefits of constant-time secret verification."
  }'
```

#### Native Anthropic Messages API & Claude Code

Point **Claude Code** or any Anthropic SDK directly at Ogem—even when routing to Gemini or OpenAI models:

```bash
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

curl http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: $OPEN_GEMINI_API_KEY" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "claude-sonnet-5-5",
    "max_tokens": 256,
    "messages": [
      {"role": "user", "content": "Hello from the Anthropic Messages API!"}
    ]
  }'
```

---

## Configuration

Configuration is loaded from `CONFIG_SOURCE` (local file path or HTTPS URL, default `config.yaml`) and can be hot-reloaded atomically at any time via `SIGHUP` or `POST /admin/api/reload`.

### Example `config.yaml`

```yaml
retry_interval: "1m"
ping_interval: "1h"

# Optional speculative multi-region hedging for tail-latency reduction
hedge:
  enabled: true
  hedge_delay: "350ms"
  max_hedge_rate: 0.10   # Cap hedged traffic at 10% of requests

providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-astra"
            rate_key: "gpt-6.2-astra"
            rpm: 10_000
            tpm: 2_000_000
          - name: "gpt-5.4-mini"
            rate_key: "gpt-5.4-mini"
            rpm: 20_000
            tpm: 10_000_000
          - name: "text-embedding-3-large"
            rate_key: "text-embedding-3-large"
            rpm: 10_000
            tpm: 5_000_000

  claude:
    regions:
      claude:
        models:
          - name: "claude-sonnet-5-5"
            rate_key: "claude-sonnet-5-5"
            rpm: 4_000
            tpm: 1_000_000
          - name: "claude-haiku-5-5"
            rate_key: "claude-haiku-5-5"
            rpm: 10_000
            tpm: 4_000_000

  vertex:
    regions:
      # `default` is a template copied to every actual region below.
      # At least one concrete region (e.g. us-central1) must be defined.
      default:
        models:
          - name: "gemini-3.8-flash"
            rate_key: "gemini-3.8-flash"
            rpm: 2_000
            tpm: 4_000_000
      us-central1:
        models:
          - name: "gemini-4-carbon"
            rate_key: "gemini-4-carbon"
            rpm: 500
            tpm: 4_000_000
      europe-west4:
        models:
          - name: "gemini-4-carbon"
            rate_key: "gemini-4-carbon"
            rpm: 500
            tpm: 4_000_000
```

### Custom OpenAI-Compatible Providers

API keys are never placed in `config.yaml`; reference an environment variable name via `api_key_env`:

```yaml
providers:
  internal-vllm:
    base_url: "https://llm.internal.example.com/v1"
    protocol: "openai"
    api_key_env: "INTERNAL_LLM_API_KEY"
    regions:
      internal-vllm:
        models:
          - name: "custom-model"
            rate_key: "custom-model"
            rpm: 5_000
            tpm: 20_000_000
```

### Fine-Tuned Models on Vertex AI

Map full Vertex AI endpoint resource paths to friendly aliases using `other_names`:

```yaml
models:
  - name: "projects/1234567890123/locations/us-central1/endpoints/45678901234567890123"
    other_names:
      - "finetuned-flash"
    rate_key: "gemini-3.8-flash"
    rpm: 200
    tpm: 4_000_000
```

---

## Supported Providers & Frontier Models (December 2026)

| Provider | Config Key | Auth Env / Method | December 2026 Frontier Models |
|---|---|---|---|
| **OpenAI** | `openai` | `OPENAI_API_KEY` | `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.4`, `gpt-5.4-mini`, `text-embedding-3-large`, `text-embedding-3-small`, `gpt-image-1.5`, `gpt-4o-transcribe`, `gpt-4o-mini-tts` |
| **Anthropic** | `claude` | `CLAUDE_API_KEY` | `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-sonnet-4-6`, `claude-haiku-4-5` |
| **Google Gemini (AI Studio)** | `studio` | `GENAI_STUDIO_API_KEY` | `gemini-4-carbon`, `gemini-4-neon`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`, `gemini-embedding-2` |
| **Google Vertex AI** | `vertex` / `vclaude` | `GOOGLE_CLOUD_PROJECT` + ADC | Gemini 4 / 3.8 / 3.5 series, `gemini-embedding-2`, Vertex-hosted Claude 5.x / 4.x, fine-tuned endpoints |
| **AWS Bedrock** | `bedrock` | AWS credentials / IAM role | Bedrock-hosted Claude 5.x / 4.x and foundation models |
| **xAI** | `xai` | `XAI_API_KEY` | `grok-4.7`, `grok-4.20-reasoning`, `grok-code-fast` |
| **Mistral** | `mistral` | `MISTRAL_API_KEY` | `mistral-large-4-0`, `mistral-medium-3-5`, `mistral-small-2603` |
| **Cohere** | `cohere` | `COHERE_API_KEY` | `command-a-plus-05-2026`, `command-a-03-2025`, `embed-v4.0`, `rerank-v4.0-pro`, `rerank-v4.0-fast` |
| **Groq** | `groq` | `GROQ_API_KEY` | `openai/gpt-oss-120b`, `openai/gpt-oss-20b`, `qwen/qwen3.8-27b`, `whisper-large-v3-turbo` |
| **Custom OpenAI-Compatible** | `<name>` | `api_key_env` | Any OpenAI-compatible inference server (vLLM, SGLang, Ollama, etc.) |

---

## Model Selection, Fallbacks & Batch Processing

### Model Routing Syntax
1. **Model name** (routed across all configured providers/regions offering it):
   ```json
   { "model": "gpt-6.2-astra" }
   ```
2. **Provider + model**:
   ```json
   { "model": "vertex/gemini-4-carbon" }
   ```
3. **Provider + region + model**:
   ```json
   { "model": "vertex/us-central1/gemini-4-carbon" }
   ```
4. **Comma-separated fallback chain**:
   ```json
   { "model": "gpt-6.2-astra,claude-sonnet-5-5,gemini-4-carbon" }
   ```

### Batch Processing (`@batch`)
Append `@batch` to supported OpenAI models (e.g., `gpt-5.4@batch`) to transparently queue requests through OpenAI's Batch API for up to 50% cost reduction, with automatic deduplication of identical payloads:

```yaml
models:
  - name: "gpt-5.4@batch"
    rate_key: "gpt-5.4@batch"
    rpm: 10_000
    tpm: 30_000_000
```

You can also submit and poll native asynchronous jobs directly via `/v1/batches`.

---

## State & Persistence

- **Single-Binary Durable Persistence (`KEY_STORE_PATH`)**: Persists virtual keys, budgets, and key metadata to an atomic local disk snapshot—zero Postgres or external database required.
- **Optional Distributed HA (`VALKEY_ENDPOINT`)**: Point `VALKEY_ENDPOINT` (e.g., `valkey:6379`) at a **Valkey** (open-source Redis-compatible) cluster to share rate limits, quotas, and semantic/exact caches across multiple Ogem replicas.

---

## Environment Variables

### Core & Hot-Reload
- `CONFIG_SOURCE`: Local path or HTTPS URL to `config.yaml` (default: `config.yaml`)
- `CONFIG_TOKEN`: Optional Bearer token for authenticated remote `CONFIG_SOURCE` URLs
- `PORT`: HTTP listen port (default: `8080`)
- `RETRY_INTERVAL`: Backoff before retrying rate-limited endpoints
- `PING_INTERVAL`: Provider health-check interval (`0` to disable)

### Security & Persistence
- `OPEN_GEMINI_API_KEY`: Master API key (protects inference & `/admin/api/*`)
- `ALLOW_UNAUTHENTICATED`: Must be explicitly set to `true` to allow unauthenticated access (default: `false`, fail-closed)
- `CORS_ALLOWED_ORIGINS`: Comma-separated list of allowed CORS origins (default: disabled / fail-closed)
- `KEY_STORE_PATH`: File path for atomic single-binary virtual key persistence
- `VALKEY_ENDPOINT`: Optional Valkey host:port for distributed state and caching

### Provider Credentials
- `OPENAI_API_KEY`: OpenAI API key
- `CLAUDE_API_KEY`: Anthropic Claude API key
- `GENAI_STUDIO_API_KEY`: Google AI Studio (Gemini) API key
- `GOOGLE_CLOUD_PROJECT`: GCP project ID for Vertex AI (`vertex` / `vclaude`, authenticated via ADC)
- `XAI_API_KEY`: xAI Grok API key
- `MISTRAL_API_KEY`: Mistral API key
- `COHERE_API_KEY`: Cohere API key
- `GROQ_API_KEY`: Groq API key

---

## Official SDKs

- **Go SDK**: [`sdk/go/`](sdk/go/) — streaming `ChatCompletionStream`, `CreateResponse`, `Rerank`, `CountTokens`, `ListModels`
- **Python SDK**: [`sdk/python/`](sdk/python/) — sync `Client` & async `AsyncClient`, typed exceptions, SSE streaming
- **JavaScript / TypeScript SDK**: [`sdk/javascript/`](sdk/javascript/) — Node `>=18.0.0` native `fetch`, composed `AbortSignal` timeouts, env var auto-config

Standard OpenAI and Anthropic SDKs also work out of the box by pointing `base_url` / `ANTHROPIC_BASE_URL` at Ogem.

---

## Development

### Requirements
- **Go 1.26+**
- Docker (optional, for multi-arch container builds)
- Valkey (optional, for distributed state/cache testing)

```bash
# Clone & download modules
git clone https://github.com/yanolja/ogem.git
cd ogem
go mod download

# Run full test suite with race detector
go test -race ./...

# Lint (golangci-lint v2)
golangci-lint run

# Build static binary
go build -o ogem ./cmd/main.go
```

### Multi-Architecture Docker Build

```bash
docker buildx create --name ogem-builder --use
docker buildx build \
  --platform linux/amd64,linux/arm64 \
  -t ynext/ogem:latest \
  --push .
```

## License

Licensed under the Apache 2.0 License. See [LICENSE](LICENSE) for details.

## Contributing & Code of Conduct

Please review the [Contributor License Agreement](CLA.md) and [Code of Conduct](CODE_OF_CONDUCT.md) before contributing.
