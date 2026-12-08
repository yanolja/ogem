# Ogem

Ogem is a high-performance, single-binary AI gateway written in **Go 1.26+**. It unifies **3-way universal inbound protocols** (OpenAI + Anthropic Messages + Google Gemini v1beta), an **MCP Gateway**, **33+ built-in first-class providers**, **multi-account `KeyPool` rotation**, **OpenRouter-grade per-request routing**, and **enterprise reliability & security**—all in a single static binary (~25 MB RAM, <20 ms cold start, zero Python/Postgres/Prisma overhead).

Every security, routing, guardrail, MCP, caching, observability, and multi-tenancy feature is **100% Apache 2.0 and always free—never paywalled**.

---

## Head-to-Head Comparison: Ogem vs. LiteLLM vs. OpenRouter vs. CLIProxyAPI

| Capability | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **Deployment & Footprint** | Single static binary (~25 MB RAM, <20 ms startup) + Docker Compose stack | Python runtime + Postgres + Prisma | Hosted SaaS (not self-hosted) | Lightweight Go binary |
| **3-Way Inbound Protocols** | **OpenAI** (incl. `/v1/responses` stateful + `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Google Gemini** `/v1beta/models/*` | OpenAI + partial Anthropic/Gemini adapters | OpenAI + Anthropic beta | OpenAI + Claude + Gemini CLI focus |
| **Built-In Provider Coverage** | **33+ first-class providers** (14 native/enterprise + 19 declarative presets) + arbitrary custom OpenAI-compat | 100+ via Python SDK wrappers | Hosted aggregator catalog | Consumer CLI / OAuth accounts |
| **Multi-Account Key Rotation** | **Built-in `KeyPool`** round-robin with per-key 429 exponential cooldown & automatic failover | Manual router deployments | Hosted behind OpenRouter | Core feature (multi-account rotation) |
| **Per-Request Smart Routing** | **`ogem/auto`** complexity router, `models: [...]`, `provider: {order, only, ignore, allow_fallbacks, sort, zdr, data_collection, max_price}`, `transforms: ["middle-out"]` | Basic model fallbacks & tags | Native (`openrouter/auto`, `provider`, `transforms`) | Account failover only |
| **MCP Tool Gateway** | **Built-in** (`/v1/mcp` JSON-RPC 2.0 Streamable HTTP + `/v1/mcp/tools`), per-key tool allowlists & SSRF defense | Enterprise / add-on | Not included | Not included |
| **Speculative Multi-Region Hedging** | **Built-in (`routing.HedgeExecutor`)**: races #2 region after `delay` with `max_hedge_rate` token-bucket cap & instant loser cancellation | Not native | Not user-configurable | Not included |
| **Circuit Breakers & Guardrails** | **3-state circuit breakers** + pluggable pre/post/streaming guardrails (prompt injection, keywords, length, SSRF-safe webhooks) + streaming SSE PII redaction | Guardrails/PII often Enterprise-gated | Basic moderation | Not included |
| **Observability & Attribution** | OTel `gen_ai.*` tracing, Prometheus `/metrics`, real-time `X-Ogem-*` headers, `GET /v1/generation?id=...`, `GET /v1/auth/key` | Callbacks (Enterprise SSO/audit) | Hosted dashboard + `/v1/generation` | Basic logs |
| **Semantic Cache & Hot-Reload** | Real vector-embedding semantic cache + gzip compression + atomic `SIGHUP` / `/admin/api/reload` | External Redis + restart/DB sync | Provider prompt caching only | Not included |
| **Enterprise Security & License** | **100% Apache 2.0, zero paywalls** (fail-closed `auth.Gate`, virtual keys, JWT/OAuth2, socket-level SSRF dial-control, tenant isolation) | SSO, RBAC, audit logs paywalled in Enterprise | Managed SaaS fees & markup | Open-source |

---

## Core Capabilities

### 3-Way Universal Inbound Protocols + MCP + OpenRouter Attribution
Route any client or coding agent to any configured backend without rewriting SDK code:

- **Full OpenAI API Surface**:
  - `POST /v1/chat/completions` — sync & real SSE streaming, vision (`image_url`), extended thinking/reasoning, prompt caching, tool/function calling, OpenRouter `models` / `provider` / `transforms` extensions
  - `POST /v1/responses`, `GET /v1/responses/{id}`, `DELETE /v1/responses/{id}` — OpenAI Responses API with stateful `previous_response_id` turn chaining via bounded tenant-isolated `ResponseStore`
  - `POST /v1/completions` — legacy text completions
  - `POST /v1/embeddings` — vector embeddings (OpenAI, Gemini `gemini-embedding-2`, Cohere `embed-v4.0`, Voyage, Jina, local)
  - `POST /v1/images/generations` & `POST /v1/images/edits` — image generation & editing (`gpt-image-1.5`, `gemini-nano-banana-2.1`)
  - `POST /v1/audio/transcriptions`, `POST /v1/audio/translations`, `POST /v1/audio/speech` — STT & TTS
  - `POST /v1/moderations`, `/v1/files`, `/v1/fine_tuning/jobs`, `/v1/batches` (plus inline `@batch` routing), `POST /v1/rerank`, `GET /v1/models`, `POST /v1/tokens/count`
  - `GET /v1/realtime` — fail-closed bidirectional WebSocket proxy for Realtime / voice-agent sessions
- **Native Anthropic Messages API** (drop-in for **Claude Code** & official Anthropic SDKs via `ANTHROPIC_BASE_URL`):
  - `POST /v1/messages` & `POST /v1/messages/count_tokens`
  - Accepts `x-api-key` or `Authorization: Bearer` and routes transparently to **any** backend provider (Claude, Vertex `vclaude`, Bedrock, OpenAI, Gemini, DeepSeek, xAI, Mistral, Groq, etc.)
- **Native Google Gemini v1beta API** (drop-in for **Gemini CLI** & Google GenAI SDKs via `GOOGLE_GEMINI_BASE_URL`):
  - `POST /v1beta/models/{model}:generateContent`
  - `POST /v1beta/models/{model}:streamGenerateContent`
  - `POST /v1beta/models/{model}:countTokens`
  - `GET /v1beta/models`
  - Supports native Gemini contents, `systemInstruction`, `thinkingConfig`, function calling, and cross-provider routing (e.g., `/v1beta/models/claude-sonnet-5-5:generateContent`)
- **MCP Gateway**:
  - `POST /v1/mcp` — JSON-RPC 2.0 Streamable HTTP (`initialize`, `ping`, `tools/list`, `tools/call`) aggregating upstream MCP servers with `<server>.<tool>` namespacing
  - `GET /v1/mcp/tools` — REST tool catalog filtered by caller identity & per-key `allowed_tools` policy
  - Socket-level SSRF protection (`allow_private_networks: false` by default) and bounded payloads
- **OpenRouter Attribution & Key Introspection**:
  - `GET /v1/generation?id=<gen_id>` — tenant-isolated provider, region, token breakdown, latency, overhead, cache status, and exact USD cost lookup
  - `GET /v1/auth/key` — caller key metadata, limits, and spend summary
- **Operations & Control Plane**:
  - `GET /healthz`, `GET /readyz`, `GET /health`, `GET /metrics`
  - `/admin/api/*` (including zero-downtime `POST /admin/api/reload`), `/routing/api/*`, and optional `/tenancy/api/*` & `/cache/api/*`

### Multi-Account `KeyPool` Rotation & OpenRouter-Grade Routing
- **CLIProxyAPI-Style `KeyPool` Rotation**: Supply multiple comma-separated keys in `<PROVIDER>_API_KEY` or `provider_api_keys` in `config.yaml`. Ogem rotates credentials round-robin with least-error tiebreaking, automatically sidelining keys that hit HTTP 429 (honoring `Retry-After` or exponential cooldown) or 401/403 and failing over seamlessly to healthy accounts.
- **Dynamic Complexity Auto-Router (`ogem/auto`, `openrouter/auto`, `auto`)**: Inspects prompt length, reasoning parameters, code blocks, multimodal inputs, tool definitions, and analytical cues to route into `fast_models`, `balanced_models`, or `frontier_models` tiers with automatic fallback ordering.
- **Per-Request `provider` Preferences**: Enforce `order`, `only`, `ignore`, `allow_fallbacks`, `sort` (`price`, `latency`, `throughput`), `zdr` (Zero Data Retention), `data_collection` (`allow` / `deny`), and `max_price` (`prompt` / `completion` USD per 1M tokens) per request—failing closed if no endpoint satisfies constraints.
- **Context Compression (`transforms: ["middle-out"]`)**: Automatically compresses over-budget conversations while anchoring system instructions, the initial user task, and the largest contiguous suffix of recent atomic turns.

### Enterprise Reliability & Zero-Trust Security (Always Free)
- **Speculative Multi-Region Hedging (`routing.HedgeExecutor`)**: Races a backup region after `hedge.delay` with a fractional token-bucket cap (`max_hedge_rate`) and immediate context cancellation of the slower leg.
- **3-State Per-Endpoint Circuit Breakers**: Independent `closed` → `open` → `half_open` breakers per `(provider, region)` with bounded `half_open_max_in_flight` recovery probes and hot-reloadable thresholds.
- **Pluggable Pre/Post/Streaming Guardrails**: Deterministic prompt-injection scoring, topic/keyword/regex blocking or redaction, max character limits, and SSRF-hardened external webhook/LLM-judge evaluation (fail-closed by default).
- **Streaming SSE PII Redaction**: Boundary-safe lookahead buffer masks PII even when sensitive tokens are split across SSE chunks.
- **Fail-Closed Zero-Trust Perimeter**: Constant-time secret verification (`auth.Gate`), RSA PEM JWT & OAuth2 with `UserRoleResolver`, tenant-scoped `/v1/files` & `/v1/fine_tuning/jobs` (`files.Scope`), socket-level SSRF dial-control (`image.Policy` + MCP + Guardrail webhooks), bounded HTTP body tiers (`64 KiB` / `1 MiB` / `32 MiB`), explicit `CORS_ALLOWED_ORIGINS`, and OpenAI-standard JSON error envelopes.
- **Semantic Caching & Distributed Telemetry**: Exact, real embedding-backed semantic, token, hybrid, and adaptive caching with gzip compression (in-memory or Valkey HA); OpenTelemetry `gen_ai.*` distributed tracing, Prometheus `/metrics`, and per-response `X-Ogem-*` attribution headers (`X-Request-ID`, `X-Ogem-Provider`, `X-Ogem-Region`, `X-Ogem-Model`, `X-Ogem-Latency-Ms`, `X-Ogem-Overhead-Us`, `X-Ogem-Cost-USD`, `X-Ogem-Cache`, `X-Ogem-Hedged`).
- **Zero-Downtime Hot-Reload**: Atomically reload `config.yaml` via `kill -HUP <pid>` or `POST /admin/api/reload` without dropping active streams.

---

## Quick Start

### 1. Docker Compose Stack (Ogem + Valkey + Prometheus)

Launch the full production-ready stack (`docker-compose.yml`) with persistent virtual keys, Valkey HA state/cache, and Prometheus scraping `/metrics`:

```bash
cp .env.template .env
# Edit .env and set OPEN_GEMINI_API_KEY plus at least one provider key (e.g. OPENAI_API_KEY)
docker compose up -d

# Verify health and Prometheus metrics
curl -fsS http://localhost:8080/healthz
open http://localhost:9090   # Prometheus UI
```

### 2. Single Container (`docker run`)

```bash
docker pull ynext/ogem:latest
docker run -p 8080:8080 \
  -e OPEN_GEMINI_API_KEY="ogem-master-secret" \
  -e OPENAI_API_KEY="sk-..." \
  -e CLAUDE_API_KEY="sk-ant-..." \
  -e GENAI_STUDIO_API_KEY="AIza..." \
  -e DEEPSEEK_API_KEY="sk-acct1,sk-acct2" \
  -e CONFIG_SOURCE="/app/config.yaml" \
  -v "$(pwd)/config.yaml:/app/config.yaml:ro" \
  ynext/ogem:latest
```

### 3. Single Static Binary from Source (Go 1.26+)

```bash
go build -trimpath -ldflags="-s -w" -o ogem ./cmd/
OPEN_GEMINI_API_KEY="ogem-master-secret" \
OPENAI_API_KEY="sk-..." \
./ogem
```

> **Local development only:** Ogem is fail-closed by default. To run locally without authentication, explicitly set `ALLOW_UNAUTHENTICATED=true`.

---

## API Examples (December 2026 Frontier Models)

### OpenAI Chat Completions & Stateful Responses API

```bash
# Chat Completions
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-astra",
    "messages": [
      {"role": "user", "content": "Explain speculative multi-region hedging in two sentences."}
    ]
  }'

# Stateful Responses API (turn 1)
RESP_ID=$(curl -s http://localhost:8080/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-sol",
    "input": "List three benefits of 3-state circuit breakers."
  }' | jq -r '.id')

# Stateful follow-up via previous_response_id, plus GET / DELETE lifecycle
curl http://localhost:8080/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d "{
    \"model\": \"gpt-6.2-sol\",
    \"previous_response_id\": \"$RESP_ID\",
    \"input\": \"Now summarize the second benefit in one line.\"
  }"

curl http://localhost:8080/v1/responses/"$RESP_ID" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
```

### Native Anthropic Messages API & Claude Code (`ANTHROPIC_BASE_URL`)

Point **Claude Code** or any Anthropic SDK directly at Ogem—routing to Claude, Vertex, Bedrock, OpenAI, or Gemini backends:

```bash
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

curl http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: $OPEN_GEMINI_API_KEY" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "claude-sonnet-5-5",
    "max_tokens": 512,
    "messages": [
      {"role": "user", "content": "Hello from the native Anthropic Messages API!"}
    ]
  }'
```

### Native Google Gemini v1beta API (`GOOGLE_GEMINI_BASE_URL`)

Point **Gemini CLI** or Google GenAI SDKs directly at Ogem (works for Gemini models and cross-provider models alike):

```bash
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080"
export GEMINI_API_KEY="$OPEN_GEMINI_API_KEY"

# Synchronous generateContent
curl "http://localhost:8080/v1beta/models/gemini-3.8-flash:generateContent" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "contents": [
      {"role": "user", "parts": [{"text": "Summarize Gemini v1beta routing in Ogem."}]}
    ],
    "generationConfig": {"maxOutputTokens": 256}
  }'

# Streaming SSE (:streamGenerateContent) routed to any model
curl -N "http://localhost:8080/v1beta/models/gemini-4-carbon:streamGenerateContent?alt=sse" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "contents": [
      {"role": "user", "parts": [{"text": "Write a concise Go benchmark tip."}]}
    ]
  }'
```

### OpenRouter-Style Routing (`ogem/auto`, `provider`, `transforms`, Attribution)

```bash
# Dynamic complexity auto-routing with fallback list, ZDR constraint, price cap, and middle-out compression
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "ogem/auto",
    "models": ["claude-opus-5-5", "gpt-6.2-astra", "gemini-4-carbon"],
    "provider": {
      "order": ["vertex", "bedrock", "openai"],
      "ignore": ["novita"],
      "allow_fallbacks": true,
      "sort": "latency",
      "zdr": true,
      "data_collection": "deny",
      "max_price": {"prompt": 10.0, "completion": 40.0}
    },
    "transforms": ["middle-out"],
    "messages": [
      {"role": "user", "content": "Perform a security audit of a distributed consensus state machine."}
    ]
  }'

# Inspect generation cost, latency, and provider attribution (OpenRouter compatible)
curl "http://localhost:8080/v1/generation?id=chatcmpl-..." \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Inspect caller API key metadata & limits
curl http://localhost:8080/v1/auth/key \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
```

### MCP Gateway (`/v1/mcp` & `/v1/mcp/tools`)

```bash
# List authorized namespaced tools across all enabled upstream MCP servers (REST)
curl http://localhost:8080/v1/mcp/tools \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Invoke a namespaced tool via JSON-RPC 2.0 Streamable HTTP
curl http://localhost:8080/v1/mcp \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "tools/call",
    "params": {
      "name": "docs.search",
      "arguments": {"query": "circuit breaker open_timeout"}
    }
  }'
```

---

## Supported Providers (33+ First-Class Built-In)

### 14 Native & Enterprise Providers

| Provider | Config Key | Auth Env / Method | Representative December 2026 Models |
|---|---|---|---|
| **OpenAI** | `openai` | `OPENAI_API_KEY` | `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.6`, `gpt-5.4`, `gpt-5.4-mini`, `text-embedding-3-large`, `gpt-image-1.5`, `gpt-4o-transcribe`, `gpt-4o-mini-tts` |
| **Azure OpenAI** | `azure` | `AZURE_OPENAI_API_KEY` + `AZURE_OPENAI_ENDPOINT` | `gpt-6.2-sol`, `gpt-5.4`, `gpt-5.4-mini`, `text-embedding-3-large` (custom deployment map) |
| **Anthropic** | `claude` | `CLAUDE_API_KEY` | `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-opus-4-8`, `claude-sonnet-4-6`, `claude-haiku-4-5` |
| **Vertex Claude** | `vclaude` | `GOOGLE_CLOUD_PROJECT` + ADC | Multi-region Vertex-hosted Claude 5.x & 4.x |
| **Google AI Studio** | `studio` | `GENAI_STUDIO_API_KEY` | `gemini-4-carbon`, `gemini-4-argon`, `gemini-4-neon`, `gemini-4-hydrogen`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`, `gemini-embedding-2`, `gemini-3.8-flash-tts`, `gemini-nano-banana-2.1` |
| **Google Vertex AI** | `vertex` | `GOOGLE_CLOUD_PROJECT` + ADC | Multi-region Gemini 4 / 3.8 / 3.5 series, `gemini-embedding-2`, fine-tuned endpoints |
| **Vertex Model Garden** | `modelgarden` | `MODEL_GARDEN_PROJECT` + ADC | `meta/llama-4-scout-17b-16e-instruct-maas`, `deepseek-ai/deepseek-v3.2-maas`, `qwen/qwen3.8-27b-maas` |
| **AWS Bedrock** | `bedrock` | AWS credentials / IAM role | Cross-region Bedrock Claude 5.x / 4.x & foundation models |
| **Cohere** | `cohere` | `COHERE_API_KEY` | `command-a-plus-05-2026`, `command-a-03-2025`, `command-a-reasoning-08-2025`, `embed-v4.0`, `rerank-v4.0-pro`, `rerank-v4.0-fast` |
| **Groq** | `groq` | `GROQ_API_KEY` | `openai/gpt-oss-120b`, `openai/gpt-oss-20b`, `qwen/qwen3.8-27b`, `whisper-large-v3-turbo` |
| **Mistral AI** | `mistral` | `MISTRAL_API_KEY` | `mistral-large-4-0`, `mistral-medium-3-5`, `mistral-small-2603`, `codestral-latest` |
| **xAI** | `xai` | `XAI_API_KEY` | `grok-4.7`, `grok-4.6`, `grok-4.20-reasoning`, `grok-4.20-non-reasoning`, `grok-code-fast` |
| **OpenRouter** | `openrouter` | `OPENROUTER_API_KEY` | `openai/gpt-6.2-sol`, `anthropic/claude-sonnet-5-5`, `google/gemini-4-carbon`, `x-ai/grok-4.7` |
| **HuggingFace** | `huggingface` | `HUGGINGFACE_API_KEY` | `Qwen/Qwen3.8-27B-Instruct`, `meta-llama/Llama-4-Scout-17B-16E-Instruct`, `openai/gpt-oss-120b` |

### 19 Declarative Built-In Presets (`provider/compat` + Multi-Account `KeyPool`)

All 19 presets support multi-key `KeyPool` rotation via comma-separated `<PROVIDER>_API_KEY` env vars or `provider_api_keys` in `config.yaml`, plus `<PROVIDER>_BASE_URL` overrides:

| Preset | Auth Env | Default Base URL | ZDR | Capabilities & Representative Models |
|---|---|---|---|---|
| `deepseek` | `DEEPSEEK_API_KEY` | `https://api.deepseek.com/v1` | No | Chat, Stream, Completions (`deepseek-chat`, `deepseek-reasoner`) |
| `together` | `TOGETHER_API_KEY` | `https://api.together.xyz/v1` | No | Chat, Stream, Embeddings, Rerank, Images (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `fireworks` | `FIREWORKS_API_KEY` | `https://api.fireworks.ai/inference/v1` | Yes | Chat, Stream, Embeddings, Images, Audio, Completions (`accounts/fireworks/models/deepseek-v3p1`) |
| `perplexity` | `PERPLEXITY_API_KEY` | `https://api.perplexity.ai` | Yes | Chat, Stream (`sonar-pro`, `sonar-reasoning-pro`, `sonar`) |
| `cerebras` | `CEREBRAS_API_KEY` | `https://api.cerebras.ai/v1` | Yes | Chat, Stream (`llama-4-scout-17b-16e-instruct`) |
| `sambanova` | `SAMBANOVA_API_KEY` | `https://api.sambanova.ai/v1` | Yes | Chat, Stream (`Meta-Llama-4-Scout-17B-16E-Instruct`) |
| `deepinfra` | `DEEPINFRA_API_KEY` | `https://api.deepinfra.com/v1/openai` | Yes | Chat, Stream, Embeddings, Images (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `nebius` | `NEBIUS_API_KEY` | `https://api.studio.nebius.com/v1` | Yes | Chat, Stream, Embeddings, Images (`Qwen/Qwen3.8-27B`) |
| `novita` | `NOVITA_API_KEY` | `https://api.novita.ai/v3/openai` | No | Chat, Stream, Completions (`deepseek/deepseek-v3`) |
| `nvidia` | `NVIDIA_API_KEY` | `https://integrate.api.nvidia.com/v1` | No | Chat, Stream, Embeddings (`meta/llama-4-scout-17b-16e-instruct`) |
| `cloudflare` | `CLOUDFLARE_API_KEY` | `https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1` | No | Chat, Stream, Embeddings (`@cf/meta/llama-4-scout-17b-16e-instruct`) |
| `dashscope` | `DASHSCOPE_API_KEY` | `https://dashscope-intl.aliyuncs.com/compatible-mode/v1` | No | Chat, Stream, Embeddings (`qwen3.8-27b`) |
| `moonshot` | `MOONSHOT_API_KEY` | `https://api.moonshot.ai/v1` | No | Chat, Stream (`kimi-k2.5`) |
| `zhipu` | `ZHIPU_API_KEY` | `https://open.bigmodel.cn/api/paas/v4` | No | Chat, Stream, Embeddings (`glm-5`) |
| `ollama` | Optional (`OLLAMA_API_KEY`) | `http://localhost:11434/v1` | Yes | Chat, Stream, Embeddings (`qwen3.8:27b`, `gpt-oss:20b`, `llama4:scout`) |
| `vllm` | Optional (`VLLM_API_KEY`) | `http://localhost:8000/v1` | Yes | Chat, Stream, Embeddings, Completions (`Qwen/Qwen3.8-27B-Instruct`) |
| `lmstudio` | Optional (`LMSTUDIO_API_KEY`) | `http://localhost:1234/v1` | Yes | Chat, Stream, Embeddings (`qwen3.8-27b`, `gpt-oss-20b`) |
| `voyage` | `VOYAGE_API_KEY` | `https://api.voyageai.com/v1` | Yes | Embeddings, Rerank (`voyage-4-lite`) |
| `jina` | `JINA_API_KEY` | `https://api.jina.ai/v1` | Yes | Embeddings, Rerank (`jina-embeddings-v4`) |

Plus **arbitrary custom OpenAI-compatible endpoints** declared via `base_url`, `protocol: "openai"`, and `api_key_env` in `config.yaml`.

---

## Configuration

Configuration loads from `CONFIG_SOURCE` (local file path or HTTPS URL, default [`config.yaml`](config.yaml)) with environment variables overriding YAML values, and supports atomic zero-downtime hot-reload via `SIGHUP` or `POST /admin/api/reload`.

### Example `config.yaml`

```yaml
port: 8080
retry_interval: 1m
ping_interval: 0
allow_unauthenticated: false

# Speculative multi-region hedging for tail-latency reduction
hedge:
  enabled: true
  delay: 150ms
  max_hedge_rate: 0.10
  adaptive: false

# Per-endpoint 3-state circuit breakers
circuit_breaker:
  enabled: true
  failure_threshold: 5
  success_threshold: 2
  open_timeout: 30s
  half_open_max_in_flight: 1

# Pluggable guardrails (fail-closed by default)
guardrails:
  enabled: true
  block_prompt_injection: true
  blocked_keywords: []
  max_input_chars: 100000
  max_output_chars: 0
  webhook_timeout: 5s
  failure_mode: closed

# Dynamic complexity routing for "ogem/auto"
auto_router:
  fast_models: ["gpt-6-luna", "gemini-3.5-flash-lite", "claude-haiku-5-5"]
  balanced_models: ["gpt-6.2-sol", "gemini-3.8-flash", "claude-sonnet-5-5"]
  frontier_models: ["gpt-6.2-astra", "claude-opus-5-5", "gemini-4-carbon"]

# Optional upstream Streamable-HTTP MCP servers
mcp_servers:
  - name: "docs"
    url: "https://mcp.example.com/v1/mcp"
    timeout: 30s
    enabled: false
    allow_private_networks: false

providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-astra"
            rate_key: "gpt-6.2-astra"
            rpm: 5_000
            tpm: 30_000_000
          - name: "gpt-6.2-sol"
            rate_key: "gpt-6.2-sol"
            rpm: 10_000
            tpm: 50_000_000
  deepseek:
    regions:
      deepseek:
        models:
          - name: "deepseek-chat"
            rate_key: "deepseek-chat"
            rpm: 2_000
            tpm: 10_000_000
  vertex:
    regions:
      # `default` is a template copied to every concrete region below.
      default:
        models:
          - name: "gemini-3.8-flash"
            rate_key: "gemini-3.8-flash"
            rpm: 1_000
            tpm: 12_000_000
      us-central1:
      europe-west4:
```

### Custom OpenAI-Compatible Providers

Reference credentials via `api_key_env` instead of hardcoding secrets in YAML:

```yaml
providers:
  internal-vllm:
    base_url: "https://llm.internal.example.com/v1"
    protocol: "openai"
    api_key_env: "INTERNAL_LLM_API_KEY"
    regions:
      internal-vllm:
        models:
          - name: "Qwen/Qwen3.8-27B-Instruct"
            rate_key: "internal-qwen3.8-27b"
            rpm: 5_000
            tpm: 20_000_000
```

---

## Model Routing, Fallbacks & Batch Processing

1. **Model name** (routed across all healthy providers/regions): `{"model": "gpt-6.2-astra"}`
2. **Provider + model**: `{"model": "vertex/gemini-4-carbon"}`
3. **Provider + region + model**: `{"model": "vertex/us-central1/gemini-4-carbon"}`
4. **Comma-separated or array fallback chains**: `{"model": "gpt-6.2-astra,claude-sonnet-5-5,gemini-4-carbon"}` or `{"models": ["gpt-6.2-astra", "claude-sonnet-5-5"]}`
5. **Dynamic auto-router**: `{"model": "ogem/auto"}` (aliases: `openrouter/auto`, `auto`)
6. **Batch processing**: Append `@batch` (e.g., `gpt-5.4@batch`) for deduplicated transparent queueing, or manage jobs directly via `/v1/batches`.

---

## State & Persistence

- **Single-Binary Durable Persistence (`KEY_STORE_PATH`)**: Atomic local disk snapshot for virtual keys, budgets, and metadata—zero database required.
- **Optional Distributed HA (`VALKEY_ENDPOINT`)**: Connect to **Valkey** (open-source Redis-compatible fork, bundled in `docker-compose.yml`) to share rate limits, quotas, and exact/semantic caches across replicas.

---

## Environment Variables

See [`.env.template`](.env.template) for the complete reference. Key groups:

- **Core & Lifecycle**: `PORT`, `CONFIG_SOURCE`, `CONFIG_TOKEN`, `RETRY_INTERVAL`, `PING_INTERVAL`, `SHUTDOWN_TIMEOUT`, `REQUEST_TIMEOUT`, `FILE_STORAGE_DIR`, `IMAGE_TIMEOUT`, `IMAGE_CACHE_TTL`
- **Security & Persistence**: `OPEN_GEMINI_API_KEY`, `ALLOW_UNAUTHENTICATED`, `ENABLE_VIRTUAL_KEYS`, `MASTER_API_KEY`, `KEY_STORE_PATH`, `CORS_ALLOWED_ORIGINS`, `VALKEY_ENDPOINT`, `PRICING_FILE`
- **Reliability, Caching & Privacy**: `ENABLE_METRICS`, `ENABLE_PII_MASKING`, `ENABLE_STREAM_PII_REDACTION`, `ENABLE_RATE_LIMITING`, `RATE_LIMIT_RPM`, `RATE_LIMIT_TPM`, `ENABLE_CACHE`, `CACHE_TTL`, `HEDGE_ENABLED`, `HEDGE_DELAY`, `HEDGE_MAX_RATE`, `HEDGE_ADAPTIVE`
- **OTel Tracing, Realtime & Control APIs**: `ENABLE_OTEL_TRACING`, `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME`, `OTEL_INSECURE`, `ENABLE_REALTIME`, `REALTIME_UPSTREAM_URL`, `REALTIME_ALLOWED_ORIGINS`, `ENABLE_TENANCY_API`, `ENABLE_CACHE_API`
- **Provider Credentials & KeyPools**: `OPENAI_API_KEY`, `CLAUDE_API_KEY`, `GENAI_STUDIO_API_KEY`, `GOOGLE_CLOUD_PROJECT`, `MODEL_GARDEN_PROJECT`, `MODEL_GARDEN_REGION`, `AZURE_OPENAI_*`, `AWS_*`, `HUGGINGFACE_*`, `COHERE_API_KEY`, `GROQ_API_KEY`, `MISTRAL_API_KEY`, `OPENROUTER_API_KEY`, `XAI_API_KEY`, plus all 19 preset `<PROVIDER>_API_KEY` / `<PROVIDER>_BASE_URL` variables (comma-separated keys enable automatic `KeyPool` rotation).

---

## Official SDKs

- **Go SDK**: [`sdk/go/`](sdk/go/) — streaming `ChatCompletionStream`, `CreateResponse`, `Rerank`, `CountTokens`, `ListModels`
- **Python SDK**: [`sdk/python/`](sdk/python/) — sync `Client` & async `AsyncClient`, typed exceptions, SSE streaming
- **JavaScript / TypeScript SDK**: [`sdk/javascript/`](sdk/javascript/) — Node `>=18.0.0` native `fetch`, composed `AbortSignal` timeouts, env var auto-config

Official OpenAI, Anthropic, and Google GenAI SDKs also work out of the box by setting `base_url`, `ANTHROPIC_BASE_URL`, or `GOOGLE_GEMINI_BASE_URL`.

---

## Development

### Requirements
- **Go 1.26+**
- Docker / Docker Compose (optional, for stack & multi-arch builds)
- Valkey (optional, for distributed state/cache testing)

```bash
git clone https://github.com/yanolja/ogem.git
cd ogem
go mod download

# Run full test suite with race detector
go test -race ./...

# Lint (golangci-lint v2) & security scan
golangci-lint run
go run github.com/securego/gosec/v2/cmd/gosec@v2.29.0 ./...

# Build static binary
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ogem ./cmd/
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
