[← Back to README](../README.md)

# Configuration & Deployment

Ogem loads configuration from `CONFIG_SOURCE` (local file path or HTTPS URL up to `10 MiB` with optional `CONFIG_TOKEN` bearer auth; default [`../config.yaml`](../config.yaml)), then overlays environment variables so env values always take precedence over YAML. Startup logs automatically pass through `Config.Redacted()`, masking all API keys, webhook headers, MCP headers, and Realtime headers.

---

## 1. Annotated `config.yaml` Reference

See the full December 2026 frontier catalog in [`../config.yaml`](../config.yaml). Every major section is shown below:

```yaml
# Core server & timeouts
port: 8080
retry_interval: 1m
ping_interval: 0            # Set e.g. "1h" to enable periodic background provider pings
shutdown_timeout: 30s
request_timeout: 120s
file_storage_dir: "./data/files"

# Authentication, persistence & pricing (fail-closed by default)
allow_unauthenticated: false
enable_virtual_keys: false
key_store_path: "./data/keys.json" # Single-binary atomic persistence
# valkey_endpoint: "localhost:6379" # Multi-replica HA state, keys, rate limits & cache
# pricing_file: "./pricing.json"    # Optional JSON override catalog (ogem or LiteLLM format)
# allowed_origins:                  # Explicit CORS origins for data-plane routes only
#   - "https://app.example.com"

# Multimodal image downloader bounds (SSRF dial-control is always active)
image_timeout: 30s
image_cache_ttl: 1h

# Observability, privacy, rate limiting & caching
enable_metrics: true
prometheus_include_user_label: false # Defaults false -> user_id="aggregate" on /metrics
enable_pii_masking: false
enable_stream_pii_redaction: false
enable_rate_limiting: false
rate_limit_rpm: 0
rate_limit_tpm: 0
enable_cache: false
cache_ttl: 5m

# OpenTelemetry distributed tracing (gen_ai.* semantic conventions)
enable_otel_tracing: false
otel_endpoint: "http://localhost:4318"
otel_service_name: "ogem"
otel_insecure: true

# GA WebSocket Realtime proxy (/v1/realtime)
enable_realtime: false
realtime_upstream_url: "wss://api.openai.com/v1/realtime"
realtime_allowed_origins:
  - "https://app.example.com"
realtime_headers:
  X-Custom-Realtime-Header: "value" # Masked in startup logs

# Optional master-key protected management APIs
enable_tenancy_api: false
enable_cache_api: false

# Speculative multi-region hedging for P99 tail-latency reduction
hedge:
  enabled: true
  delay: 150ms
  max_hedge_rate: 0.10
  adaptive: false

# Per-endpoint 3-state circuit breakers (closed -> open -> half_open)
circuit_breaker:
  enabled: true
  failure_threshold: 5
  success_threshold: 2
  open_timeout: 30s
  half_open_max_in_flight: 1

# Pluggable pre/post/streaming guardrails (fail-closed by default)
guardrails:
  enabled: true
  block_prompt_injection: true
  blocked_keywords: []
  keyword_action: block # "block" or "mask"
  max_input_chars: 100000
  max_output_chars: 0
  # webhook_url: "https://guardrails.example.com/v1/evaluate"
  # webhook_headers:
  #   Authorization: "Bearer guardrails-token"
  webhook_timeout: 5s
  failure_mode: closed  # "closed" (default) or "open"
  allow_private_networks: false

# Dynamic complexity routing for "ogem/auto" ("openrouter/auto", "auto")
auto_router:
  fast_models: ["gpt-6-luna", "gemini-3.5-flash-lite", "claude-haiku-5-5"]
  balanced_models: ["gpt-6.2-sol", "gemini-3.8-flash", "claude-sonnet-5-5"]
  frontier_models: ["gpt-6.2-astra", "claude-opus-5-5", "gemini-4-carbon"]

# Ordered cross-model fallback chains
fallback_models:
  gpt-6.2-astra: ["claude-fable-5-2", "gemini-4-carbon"]
  gpt-6.2-sol: ["claude-sonnet-5-5", "gemini-3.8-flash"]
  claude-sonnet-5-5: ["gpt-6.2-sol", "gemini-4-hydrogen"]

# Upstream Streamable-HTTP MCP servers (/v1/mcp & /v1/mcp/tools)
mcp_servers:
  - name: "docs"
    url: "https://mcp.example.com/v1/mcp"
    headers:
      Authorization: "Bearer mcp-token"
    timeout: 30s
    enabled: false
    allow_private_networks: false

# Optional multi-account KeyPools & base URL overrides for all 120 compat presets
# (prefer <PROVIDER>_API_KEY / <PROVIDER>_API_KEYS / <PROVIDER>_BASE_URL env vars in production)
provider_api_keys:
  deepseek: ["sk-deepseek-acct-1", "sk-deepseek-acct-2"]
provider_base_urls:
  ollama: "http://localhost:11434/v1"

# Native enterprise provider endpoint metadata (credentials come from env vars)
# google_cloud_project: "my-gcp-project"
# model_garden_project: "my-gcp-project"
# model_garden_region: "global"
# azure_base_url: "https://your-resource.openai.azure.com"
# azure_api_version: "2025-04-01-preview"
# azure_deployments:
#   gpt-6.2-sol: "gpt-62-sol-prod"
# bedrock_region: "us-east-1"
# huggingface_base_url: "https://router.huggingface.co/v1"

# Provider model & quota catalog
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
  vertex:
    regions:
      # `default` is a template copied to every concrete region below (not itself routable).
      default:
        models:
          - name: "gemini-3.8-flash"
            rate_key: "gemini-3.8-flash"
            rpm: 1_000
            tpm: 12_000_000
      us-central1:
      europe-west4:
```

> **Note on `default` regions:** The `default` block under `regions` is a template copied into every concrete region (e.g., `us-central1`, `europe-west4`). It is never routable by itself—always declare at least one concrete region.

---

## 2. Environment Variable Reference

See [`../.env.template`](../.env.template) for a copy-paste template.

### Core & Lifecycle

| Variable | Default | Purpose |
|---|---|---|
| `PORT` | `8080` | HTTP listen port |
| `CONFIG_SOURCE` | `config.yaml` | Local YAML path or remote HTTP(S) URL (10 MiB max) |
| `CONFIG_TOKEN` | — | Optional Bearer token for remote `CONFIG_SOURCE` fetches |
| `RETRY_INTERVAL` | `1m` | Retry interval when all endpoints are temporarily unavailable |
| `PING_INTERVAL` | `1h` (`0` in default `config.yaml`) | Periodic endpoint health-ping interval (`0` disables) |
| `SHUTDOWN_TIMEOUT` | `30s` | Graceful HTTP-first shutdown drain timeout |
| `REQUEST_TIMEOUT` | `120s` | Per-request upstream execution timeout |
| `FILE_STORAGE_DIR` | `./data/files` | Directory for tenant-scoped `/v1/files` and staged batch outputs |
| `IMAGE_TIMEOUT` | `30s` | Timeout for SSRF-guarded multimodal `image_url` downloads |
| `IMAGE_CACHE_TTL` | `1h` | Cache TTL for downloaded multimodal images |

### Auth, Security & Persistence

| Variable | Default | Purpose |
|---|---|---|
| `OPEN_GEMINI_API_KEY` | — | Static master API key for data-plane & control-plane auth |
| `ALLOW_UNAUTHENTICATED` | `false` | Fail-closed by default; set `true` only for local dev |
| `ENABLE_VIRTUAL_KEYS` | `false` | Enables `/v1/keys` virtual-key management & validation |
| `MASTER_API_KEY` | — | Dedicated master key for virtual-key & admin control APIs |
| `KEY_STORE_PATH` | — | Single-binary atomic JSON persistence path (e.g., `./data/keys.json`) |
| `VALKEY_ENDPOINT` | — | Valkey `host:port` for multi-replica HA state, keys, quotas, responses & cache |
| `CORS_ALLOWED_ORIGINS` | — | Comma-separated explicit origins for data-plane CORS |
| `PRICING_FILE` | — | Path to JSON pricing override catalog (Ogem or LiteLLM format) |

### Observability, Privacy, Caching & Hedging

| Variable | Default | Purpose |
|---|---|---|
| `ENABLE_METRICS` | `true` | Exposes Prometheus scrape endpoint at `/metrics` |
| `PROMETHEUS_INCLUDE_USER_LABEL` | `false` | Emit per-user `user_id` labels (`false` emits `"aggregate"`) |
| `ENABLE_PII_MASKING` | `false` | Sync prompt/response PII masking |
| `ENABLE_STREAM_PII_REDACTION` | `false` | Per-choice lookahead SSE streaming PII redaction |
| `ENABLE_RATE_LIMITING` | `false` | Enables global/rule-scoped rate limiter |
| `RATE_LIMIT_RPM` / `RATE_LIMIT_TPM` | `0` | Global RPM / TPM caps when rate limiting is enabled |
| `ENABLE_CACHE` | `false` | Enables exact/semantic/token/hybrid/adaptive response caching |
| `CACHE_TTL` | `5m` | Default response cache entry TTL |
| `HEDGE_ENABLED` | `false` | Enables speculative multi-region hedging |
| `HEDGE_DELAY` | `150ms` | Delay before racing candidate #2 |
| `HEDGE_MAX_RATE` | `0.10` | Fractional hedge budget cap in `(0, 1]` |
| `HEDGE_ADAPTIVE` | `false` | Adaptive hedge delay tuning |

### OTel Tracing, Realtime & Control APIs

| Variable | Default | Purpose |
|---|---|---|
| `ENABLE_OTEL_TRACING` | `false` | Enables OpenTelemetry `gen_ai.*` distributed spans |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | — | OTLP collector endpoint (e.g., `http://localhost:4318`) |
| `OTEL_SERVICE_NAME` | `ogem` | Service name attached to emitted OTel spans |
| `OTEL_INSECURE` | `false` (`true` in `.env.template`) | Allow plaintext OTLP transport |
| `ENABLE_REALTIME` | `false` | Enables GA WebSocket proxy at `/v1/realtime` |
| `REALTIME_UPSTREAM_URL` | `wss://api.openai.com/v1/realtime` | Upstream Realtime WebSocket endpoint |
| `REALTIME_ALLOWED_ORIGINS` | — | Comma-separated exact browser `Origin` allowlist for `/v1/realtime` |
| `ENABLE_TENANCY_API` | `false` | Mounts master-guarded `/tenants*` control API |
| `ENABLE_CACHE_API` | `false` | Mounts master-guarded `/cache/*` control API |

### Provider Credentials & Multi-Account KeyPools

- **18 Native & Enterprise Providers**:
  - Core & Cloud LLMs: `OPENAI_API_KEY`, `CLAUDE_API_KEY`, `GENAI_STUDIO_API_KEY`, `GOOGLE_CLOUD_PROJECT`, `GOOGLE_APPLICATION_CREDENTIALS`, `MODEL_GARDEN_PROJECT`, `MODEL_GARDEN_REGION`, `AZURE_OPENAI_API_KEY`, `AZURE_OPENAI_ENDPOINT`, `AZURE_OPENAI_API_VERSION`, `AZURE_OPENAI_DEPLOYMENTS`, `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `HUGGINGFACE_API_KEY`, `HUGGINGFACE_BASE_URL`, `COHERE_API_KEY`, `GROQ_API_KEY`, `MISTRAL_API_KEY`, `OPENROUTER_API_KEY`, `XAI_API_KEY`.
  - Native Media & IBM Enterprise:
    - **ElevenLabs** (`elevenlabs`): `ELEVENLABS_API_KEY`, optional `ELEVENLABS_BASE_URL` (default `https://api.elevenlabs.io/v1`).
    - **Deepgram** (`deepgram`): `DEEPGRAM_API_KEY`, optional `DEEPGRAM_BASE_URL` (default `https://api.deepgram.com/v1`).
    - **Black Forest Labs / FLUX** (`bfl`): `BFL_API_KEY`, optional `BFL_BASE_URL` (default `https://api.bfl.ai/v1`).
    - **IBM watsonx.ai** (`watsonx`): `WATSONX_API_KEY`, `WATSONX_PROJECT_ID`, optional `WATSONX_BASE_URL` / `WATSONX_URL` (default `https://us-south.ml.cloud.ibm.com`), `WATSONX_REGION` (default `us-south`), `WATSONX_API_VERSION` (default `2024-05-31`), `WATSONX_IAM_URL` (default `https://iam.cloud.ibm.com/identity/token`).
- **120 Built-In Presets (`provider/compat`)**:
  - **Uniform Convention**: Every built-in preset follows `<PROVIDER>_API_KEY` (single key), `<PROVIDER>_API_KEYS` (comma-separated multi-account `KeyPool`, e.g., `DEEPSEEK_API_KEYS="sk-1,sk-2"`), and `<PROVIDER>_BASE_URL` (endpoint override).
  - **Representative Presets & Provider-Native Env Names**: `DEEPSEEK_API_KEY`, `UPSTAGE_API_KEY`, `MINIMAX_API_KEY`, `BASETEN_API_KEY`, `SCALEWAY_API_KEY` / `SCW_SECRET_KEY`, `OVHCLOUD_API_KEY`, `DATABRICKS_API_KEY`, `SNOWFLAKE_API_KEY`, `GITHUB_TOKEN` (`GITHUB_MODELS_BASE_URL`), `VERCEL_AI_GATEWAY_API_KEY` (`VERCEL_AI_GATEWAY_BASE_URL`), `FRIENDLI_TOKEN`, `HEROKU_INFERENCE_KEY` (`HEROKU_INFERENCE_URL`), `AWS_BEARER_TOKEN_BEDROCK`, `ARK_API_KEY` (`ARK_BASE_URL`, Volcengine), `LAMBDA_API_KEY`, `HYPERBOLIC_API_KEY`, `AI21_API_KEY`, `WRITER_API_KEY`, `SILICONFLOW_API_KEY`, plus 13 self-hosted/local zero-cost engines (`OLLAMA_BASE_URL`, `VLLM_BASE_URL`, `LMSTUDIO_BASE_URL`, `SGLANG_BASE_URL`, `LLAMACPP_BASE_URL`, `DOCKER_MODEL_RUNNER_BASE_URL`, `XINFERENCE_BASE_URL`, etc.).
  - **Runtime Discovery**: Call `GET /v1/providers` (with optional `?category=<native|enterprise|inference|aggregator|regional|local|custom>` and `?configured=true`) to inspect the exact `env_api_key`, `env_base_url`, capabilities, ZDR status, and active state for all 138 built-in providers. See [Providers & KeyPool](providers.md) for the complete 5-category catalog.

---

## 3. State & Persistence Options

| Mode | Configuration | Best For |
|---|---|---|
| **Single-Binary Durable Disk Store** | `KEY_STORE_PATH=./data/keys.json` (leave `VALKEY_ENDPOINT` empty) | Single-node deployments needing zero external databases. Virtual keys, budgets, and metadata flush atomically to disk; rate-limit state uses a bounded in-memory store (2 GiB cap). |
| **Multi-Replica HA with Valkey** | `VALKEY_ENDPOINT=valkey:6379` | Horizontally scaled clusters. Uses **Valkey** (OSI-licensed open-source Redis fork) to share `ValkeyKeyManager` (with deletion tombstones), atomic `QuotaReserver`, rate limits, `StateResponseStore`, and distributed exact/semantic caches across all replicas. |

---

## 4. Deployment Options

### Docker Compose Stack (Ogem + Valkey 8 AOF + Prometheus)

Launch the production-ready 3-service stack defined in [`../docker-compose.yml`](../docker-compose.yml):

```bash
cp .env.template .env
# Edit .env: set OPEN_GEMINI_API_KEY and at least one provider key (e.g., OPENAI_API_KEY)
docker compose up -d

# Verify health, readiness, and Prometheus UI
curl -fsS http://localhost:8080/healthz
curl -fsS http://localhost:8080/readyz
open http://localhost:9090
```

### Single Container (`docker run`)

The official image runs as non-root user `ogem` (UID `10001`) on `alpine:3.22` with a built-in `/healthz` `HEALTHCHECK`:

```bash
docker pull ynext/ogem:latest
docker run -p 8080:8080 \
  -e OPEN_GEMINI_API_KEY="ogem-master-secret" \
  -e OPENAI_API_KEY="sk-..." \
  -e CLAUDE_API_KEY="sk-ant-..." \
  -e GENAI_STUDIO_API_KEY="AIza..." \
  -e DEEPSEEK_API_KEYS="sk-acct1,sk-acct2" \
  -e CONFIG_SOURCE="/app/config.yaml" \
  -v "$(pwd)/config.yaml:/app/config.yaml:ro" \
  ynext/ogem:latest
```

### Multi-Architecture Docker Build (`docker buildx`)

```bash
docker buildx create --name ogem-builder --use
docker buildx build \
  --platform linux/amd64,linux/arm64 \
  -t ynext/ogem:latest \
  --push .
```

---

## Related Guides

- [Protocols & APIs](protocols-and-apis.md) — OpenAI, Anthropic, Gemini, MCP, and Realtime endpoints
- [Providers & KeyPool](providers.md) — All 138 built-in providers (18 native/enterprise + 120 presets), `GET /v1/providers`, and custom OpenAI-compat definitions
- [Routing & Reliability](routing-and-reliability.md) — Auto-router, `provider` preferences, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md) — Auth gate, guardrails, `/readyz`, hot-reload, and graceful shutdown
- [SDKs & Development](sdks-and-development.md) — Official SDKs and local Go 1.26+ build & test workflow
