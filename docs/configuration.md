[← Back to README](../README.md)

# Configuration & Deployment

Ogem supports **zero-config startup** via `auto_discover` (`AUTO_DISCOVER=true`) when no `config.yaml` is present—automatically scanning environment variables across all **137 built-in providers** (17 native/enterprise + 120 declarative presets), honoring universal `<PROVIDER>_API_KEYS` multi-account pools, and optionally probing local inference engines (`--detect-local` / `DETECT_LOCAL=true`) for Ollama, LM Studio, vLLM, and SGLang within a bounded `250ms` timeout. When a YAML file is supplied, Ogem loads `CONFIG_SOURCE` (local file path or HTTPS URL up to `10 MiB` with optional `CONFIG_TOKEN` bearer auth; default [`../config.yaml`](../config.yaml)) and overlays environment variables so env values always take precedence over YAML. Startup logs automatically pass through `Config.Redacted()`, masking all API keys, webhook headers, MCP headers, and Realtime headers.

---

## 1. Annotated `config.yaml` Reference

See the full December 2026 frontier catalog in [`../config.yaml`](../config.yaml). Every major section is shown below:

```yaml
# Core server, zero-config discovery & timeouts
port: 8080
auto_discover: false        # Set true (or omit config.yaml) to auto-register providers from env vars
detect_local: false         # Set true (or pass --detect-local) to probe Ollama/LM Studio/vLLM/SGLang
retry_interval: 1m
ping_interval: 0            # Set e.g. "1h" to enable periodic background provider pings
shutdown_timeout: 30s
request_timeout: 120s
file_storage_dir: "./data/files"

# Authentication, persistence & pricing (fail-closed by default)
allow_unauthenticated: false
enable_virtual_keys: false
key_store_path: "./data/keys.json" # Single-binary atomic JSON persistence
# valkey_endpoint: "localhost:6379" # Multi-replica HA state, keys, rate limits & cache
# pricing_file: "./pricing.json"    # Optional JSON override catalog (ogem or LiteLLM format)
# allowed_origins:                  # Explicit CORS origins for data-plane routes only
#   - "https://app.example.com"
# ui_dir: "./web/backoffice/dist"   # Optional React 19 Workbench & RBAC Admin UI (served pre-compressed br/gzip)
# public_catalog: false             # Optional unauthenticated GET on /v1/models, /v1/providers, /v1/gateway/health

# Automatic config file hot-reload watcher (fsnotify; handles atomic editor renames & K8s ConfigMap swaps)
watch_config: false                 # Or pass `ogem serve --watch` / OGEM_WATCH_CONFIG=true
watch_debounce: "300ms"             # Coalesce rapid write bursts (env: OGEM_WATCH_DEBOUNCE)

# Durable SQL control-plane persistence (Organizations -> Teams -> Users -> Virtual Keys, batched SpendLogs, hash-chained AuditLogs)
database:
  driver: "sqlite"                  # "sqlite" (pure-Go CGO_ENABLED=0 WAL) or "postgres" (pgx/v5)
  dsn: "./data/ogem.db"             # File path, ":memory:", or postgres://user:pass@host:5432/ogem
  max_open_conns: 25                # PostgreSQL pool limit (SQLite uses 1 writer + concurrent read-only pool)
  max_idle_conns: 5

# Scheduled SSRF-safe remote LiteLLM pricing catalog sync (conditional GET via ETag / Last-Modified)
remote_pricing:
  enabled: false
  url: "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
  interval: 6h
  timeout: 30s
  min_models: 100                   # Anti-shrinkage floor
  max_shrink_ratio: 0.50            # Reject updates dropping >50% of models
  allow_private_networks: false
  cache_path: "./data/remote_pricing_cache.json"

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
realtime_allow_private_networks: false # SSRF-safe default; set true only for internal/loopback upstreams

# WebSocket Responses API proxy (/v1/responses upgrade & /backend-api/codex/responses)
# Direct upstream WS relay + automatic WS-to-HTTP/SSE bridge failover
enable_responses_ws: false
responses_ws_upstream_url: "wss://api.openai.com/v1/responses"

# Configurable SSE comment & non-streaming chunked whitespace keepalives
keepalive:
  interval: 15s                     # Idle interval before emitting SSE comment keepalives (0 disables)
  non_stream_interval: 15s          # Idle interval before flushing leading RFC 8259 whitespace on chunked JSON
  comment: ": ogem-keepalive"

# HTTP-200 in-stream overload error detection & failover before committing bytes
stream_bootstrap:
  max_frames: 48                    # Max non-substantive SSE frames buffered before committing (default 48)
  max_bytes: 1048576                # Max raw bytes buffered before committing (default 1 MiB)
  overload_patterns: []             # Extra case-insensitive tokens classified as retryable overload errors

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

# Exact & '*' glob model aliases (single-hop, cycle-safe, hot-reloadable)
model_aliases:
  "claude-opus-*": "gpt-6.2-astra"
  "claude-sonnet-*": "claude-sonnet-5-5"
  "fast": "gpt-6-luna:nitro"

# Reusable OpenRouter-compatible named presets referenced via "@preset/<slug>"
presets:
  code-review:
    model: claude-opus-5-5
    models: ["claude-opus-5-5", "gpt-6.2-astra", "gemini-4-carbon"]
    system_prompt: "Review code concisely for correctness, security, and concurrency."
    temperature: 0.2
    reasoning_effort: high
    transforms: ["middle-out"]
    provider:
      zdr: true
      sort: throughput

# Advanced routing: strategy, session affinity, cross-pod shared metrics & cold-leg warmup
routing:
  strategy: latency            # latency | cost | round_robin | weighted_round_robin | least_connections | random_weighted | performance_based | adaptive | fill_first | usage_based
  fallback_strategy: round_robin
  enable_metrics: true
  # Sticky session routing (HRW hashing + optional Valkey TTL binding for Gemini cachedContent, Anthropic cache_control & coding-agent locality)
  session_affinity:
    enabled: false
    ttl: 30m                   # Cross-pod binding TTL in Valkey/Redis (default 30m)
    header: ""                 # Optional custom highest-priority header (falls back to X-Session-ID -> X-Ogem-Session-ID -> X-Claude-Session-ID -> Anthropic-Session-ID -> prompt_cache_key -> metadata.session_id)
    fallback_to_user: false    # Optionally fall back to request "user" field
    models: []                 # Optional glob allowlist (empty = all models)
    rebind_on: error           # "error" (default, rebinds on endpoint failures), "quota" (429/overload only), or "never"
    enable_prefix_hash: false  # Compaction-resilient longest-common-prefix message hashing
  # Compact cross-pod EWMA/P50/P95 latency sync via Valkey/Redis (zero hot-path Redis blocking)
  shared_metrics:
    enabled: false
    sync_interval: 5s          # Background pull/publish cadence (default 5s)
    ttl: 5m                    # Valkey key TTL (default 5m)
  # Cold-leg warmup exploration so unused/recovered legs never permanently starve
  warmup:
    enabled: false
    stale_after: 5m            # Mark healthy legs stale after this idle period (default 5m)
    exploration_rate: 0.05     # Deterministic 1/rate probe cadence (0.05 = 1 in 20 requests)

# Error-class-aware fallback policy & pre-call context window filtering
fallbacks:
  enable_pre_call_checks: false
  context_window_fallbacks:
    gpt-5.4-mini: ["gemini-3.7-flash", "claude-sonnet-4-6"]
  content_policy_fallbacks:
    claude-sonnet-4-6: ["gpt-5.4-mini"]
  default_fallbacks: {}
  request_scoped_errors: []    # Regexes classified as request_scoped (never trip cooldowns or breakers)

# Declarative JSON-path payload transformation rules (phase order: default -> override -> replace -> filter)
payload_rules:
  enabled: false
  default:
    - name: "default-temp"
      models: ["gpt-5.4-*"]
      protocols: ["openai"]
      direction: request       # "request" (default) or "response"
      params:
        temperature: 0.2
  override: []
  replace: []
  filter:
    - name: "strip-metadata"
      providers: ["groq"]
      paths: ["metadata"]

# Deferred error-only redacted diagnostics wire spool (atomic 0600 JSON files on disk)
diagnostics:
  enabled: false
  dir: "./data/diagnostics"
  max_entries: 500
  max_body_bytes: 262144       # 256 KiB per body
  max_disk_bytes: 104857600    # 100 MiB total spool cap
  retention: 24h
  capture_all: false           # Default false (captures only status >= 400 or transport errors)

# OIDC Authorization Code + PKCE S256 SSO & RBAC mapping (secrets via OGEM_OIDC_CLIENT_SECRET & OGEM_SESSION_SECRET)
oidc:
  enabled: false
  issuer: "https://idp.example.com"
  client_id: "ogem-client"
  redirect_url: "https://ogem.example.com/auth/callback"
  scopes: ["openid", "email", "profile"]
  allowed_orgs: []
  allowed_domains: []
  group_role_mapping:
    platform-admins: "platform_admin"
    org-admins: "org_admin"
    team-leads: "team_admin"
  admin_emails: ["admin@example.com"]
  session_ttl: "8h"
  provider_name: "SSO"
  discovery_url: ""            # Optional override for .well-known/openid-configuration

# External JWT bearer token authentication (HS256 or RS256)
jwt:
  algorithm: "RS256"           # "RS256" or "HS256"
  public_key: "/etc/ogem/jwt-public.pem" # PEM string or file path
  issuer: "https://auth.example.com"
  audience: "ogem"
  token_expiration: 1h
  refresh_expiration: 24h

# Encryption at rest (AES-256-GCM field cipher or KMS envelope encryption)
encryption:
  enabled: false
  algorithm: "AES-256-GCM"
  key_env_var: "OGEM_ENCRYPTION_KEY"
  kms:
    provider: "local"          # "local" (OGEM_KMS_KEY), "vault" (VAULT_TOKEN), "http", "aws", "gcp", "azure"
    endpoint: ""               # e.g. "https://vault.example.com:8200"
    mount: "transit"           # HashiCorp Vault Transit mount (default "transit")
    key_id: "ogem-master"
    allow_private_networks: false

# Tamper-evident audit logging (SQL audit_logs + external sinks: file, webhook, syslog, elasticsearch)
audit_log:
  enabled: false
  log_file: "./data/audit.ndjson"
  min_severity: "info"         # info | warning | error | critical
  include_client_info: true
  include_bodies: false
  buffer_size: 1000
  flush_interval: 5s
  destinations:
    - name: "siem-es"
      type: "elasticsearch"    # file | webhook | syslog | elasticsearch
      endpoint: "https://es.example.com:9200"
      format: "ocsf"           # json | ocsf
      options:
        index: "ogem-audit"
      allow_private_networks: false

# Content filter (unified directly into the guardrails pipeline)
content_filter:
  enabled: false
  block_inappropriate: true
  block_harmful: true
  block_spam: false
  custom_keywords: []
  custom_rules:
    - name: "redact-internal-code"
      pattern: "PROJ-[0-9]{4}"
      is_regex: true
      action: "redact"         # block | redact | log | warn | flag
      replacement: "[REDACTED]"

# Comprehensive enterprise security manager (incl. server-side SessionManager for instant revocation)
security:
  enabled: false
  trust_proxy_headers: false
  session_management:
    enabled: false
    timeout: 8h
    max_age: 24h
    inactivity_timeout: 2h
    max_concurrent_sessions: 5
    storage_type: "memory"
    token_config:
      length: 32
      validate_ip: false
      validate_user_agent: false

# Advanced Valkey/Redis semantic, SSE stream replay & embeddings cache
cache:
  enabled: false
  strategy: "hybrid"           # none | exact | semantic | token | hybrid | adaptive
  backend: "redis"             # memory | redis | multi_tier
  default_ttl: 5m
  max_ttl: 1h
  semantic_ttl: 1h
  compression_enabled: true
  redis_config:
    address: "localhost:6379"
    database: 0
    key_prefix: "ogem:cache:"
    tls: false
  semantic_config:
    similarity_threshold: 0.92
    embedding_provider: "openai"
    embedding_model: "text-embedding-3-small"
    similarity_algorithm: "cosine"
    cache_embeddings: true
    max_candidates: 1024

# Comprehensive monitoring & batched async telemetry exporters
monitoring:
  enabled: false
  detailed_metrics: true
  datadog:
    enabled: false
    site: "datadoghq.com"
    service: "ogem"
    env: "prod"
  opentelemetry:
    enabled: false
    endpoint: "http://localhost:4318"
    service_name: "ogem"
    insecure: true
  langfuse:
    enabled: false
    endpoint: "https://cloud.langfuse.com"
    mode: "ingestion"          # "ingestion" or "otlp"
    batch_size: 100
    flush_interval: 5s
  clickhouse:
    enabled: false
    endpoint: "http://clickhouse:8123"
    database: "default"
    table: "ogem_spend_logs"
    allow_private_networks: true
  s3_jsonl:
    enabled: false
    endpoint: "https://s3.us-east-1.amazonaws.com"
    bucket: "ogem-telemetry"
    prefix: "spend-logs"
    region: "us-east-1"

# Declarative strict data-residency / compliance groups (hot-reloadable; allow_fallbacks defaults to false)
residency_groups:
  "gemini-3.7-flash:us":
    model: "gemini-3.7-flash"
    providers: ["vertex"]
    regions: ["us"]            # Exact region, '*' glob, or hyphen-bounded prefix ("us" matches "us-central1", "us-east5", ...)
    tags: ["us-residency"]     # Can explicitly target "exclusive" / "residency-only" endpoints
    allow_fallbacks: false     # Default false: fails closed with zero fallback if no compliant endpoint is healthy

# Async post-response usage/cost callback to the API gateway that bills your callers
# API key is supplied strictly via env (OGEM_USAGE_CALLBACK_API_KEY) and masked in startup logs.
usage_callback:
  enabled: false               # Auto-enabled when OGEM_USAGE_CALLBACK_URL is set
  url: "https://billing.example.com/v1/upstream-usage"
  api_key_header: "x-internal-api-key"
  metadata_header: "X-Ogem-Usage-Metadata" # Inbound header(s) with the gateway's JSON metadata; comma separated, first match wins
  require_metadata: false      # Set true to skip callbacks when inbound metadata header is absent
  # extra_headers:
  #   X-Service-Env: "prod"    # Redacted in startup logs
  margin_multiplier: 1.0       # When != 1.0, emits cost = upstreamCost * margin_multiplier alongside upstreamCost
  timeout: 10s
  retry_delays: ["1s", "2s", "4s", "8s", "16s"] # 5x exponential retry on 5xx/transport errors only (never 4xx)
  max_queue_size: 2048
  workers: 4
  allow_private_networks: false

# Proactive operational alerting (Slack/JSON webhooks, cross-pod Valkey dedup, GET /v1/alerts/status)
alerting:
  enabled: false               # Auto-enabled when OGEM_ALERT_WEBHOOK_URL or SLACK_WEBHOOK_URL is set
  webhook_url: "https://hooks.slack.com/services/T00/B00/XXX"
  webhook_format: "slack"      # "slack" (default) or "json"
  # webhook_headers:
  #   Authorization: "Bearer alert-token" # Redacted in startup logs
  webhook_timeout: 10s
  allow_private_networks: false
  quiet_period: 15m            # Cross-pod dedup window via Valkey/Redis (falls back to in-memory)
  burst_4xx:                   # Enabled by default when alerting.enabled is true
    enabled: true
    window: 5m
    min_distinct_callers: 3    # Distinct callers via caller_id_headers -> virtual key ID -> client IP
  credit_exhaustion: true      # Alerts on upstream HTTP 402 or billing/quota exhaustion messages
  failure_episode:
    enabled: false
    window: 5m
    min_requests: 10
    failure_rate_threshold: 0.25
    p95_latency_threshold: 15s # Optional P95 latency regression threshold; emits episode_recovered on heal
  balance_checks:              # Optional periodic upstream credit-balance polling
    - name: "openrouter"
      url: "https://openrouter.ai/api/v1/auth/key"
      api_key_header: "Authorization"
      api_key_prefix: "Bearer "
      min_balance_usd: 25.0
      interval: 15m
      allow_private_networks: false

# Vertex AI Batch Prediction backend for Anthropic /v1/messages/batches (Claude-on-Vertex & Gemini-on-Vertex via GCS)
vertex_batch:
  enabled: false               # Auto-enabled when OGEM_VERTEX_BATCH_BUCKET is set
  project: "my-gcp-project"    # Defaults to google_cloud_project / GOOGLE_CLOUD_PROJECT
  region: "us-east5"           # Default Vertex location for Claude batches
  gemini_region: "global"      # Default Vertex location for Gemini batches (Gemini 3+ global endpoint)
  bucket: "my-vertex-batch-bucket"
  # api_base_url: ""           # Optional Vertex API endpoint override
  # storage_base_url: ""       # Optional GCS endpoint override (default https://storage.googleapis.com)
  max_requests: 10000          # Max requests per batch (default 10000)

# Config-defined generic HTTP pass-through routes (ogem auth, SSRF guard, stale keep-alive retry, metering, alerting)
passthrough_routes:
  - name: "custom-ocr"
    description: "Upstream OCR API proxied with Ogem auth & billing"
    path_prefix: "/v1/ocr"
    target_url: "https://ocr.example.com/api"
    strip_prefix: true
    api_key_env: "OCR_UPSTREAM_API_KEY"  # Resolved from env at load/reload; never stored in YAML
    api_key_header: "Authorization"      # Defaults to "Authorization"
    api_key_prefix: "Bearer "            # Defaults to "Bearer " when api_key_header is Authorization
    # extra_headers:
    #   X-Vendor-Version: "2026-01"      # Redacted in startup logs
    allowed_methods: ["POST", "GET"]     # Default: GET, POST, PUT, PATCH, DELETE
    retry_on_disconnect: true            # Default true: automatic single retry on stale keep-alive EOF/reset before headers
    timeout: 120s
    allow_private_networks: false
    cost_per_request: 0.002              # Fixed USD cost; when 0, inspects JSON usage.cost / cost (up to 256 KiB)
    advertise: true                      # Lists the route in server.Operations() for a host platform's service catalog

# Headers an API gateway in front of Ogem uses (all optional)
caller_id_headers: ["X-Ogem-Caller-ID"]  # Names the calling project: Activity scoping, burst alerts
cost_response_headers: []                # Extra headers carrying the request cost, besides X-Ogem-Cost-USD
cors_extra_headers: []                   # Extra headers a browser console may send cross-origin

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

# Optional multi-account KeyPools & base URL overrides across all 137 providers
# (prefer universal <PROVIDER>_API_KEY / <PROVIDER>_API_KEYS / <PROVIDER>_BASE_URL env vars in production)
provider_api_keys:
  openai: ["sk-openai-acct-1", "sk-openai-acct-2"]
  deepseek: ["sk-deepseek-acct-1", "sk-deepseek-acct-2"]
provider_base_urls:
  ollama: "http://localhost:11434/v1"

# Per-account credentials with HTTP/HTTPS/SOCKS5 outbound proxy isolation, custom headers, prefix & routing metadata
credential_strategy: "fill_first" # "fill_first" (default), "weighted", or "round_robin"
provider_credentials:
  openai:
    - id: "acct-us-primary"
      api_key: "sk-..."
      proxy_url: "socks5://proxy-us.example.com:1080"
      priority: 1
      weight: 10
      prefix: ""               # Optional required model prefix (stripped before upstream dispatch)
      excluded_models: ["gpt-image-*"]
      headers:
        X-Account-Tier: "primary"
      rpm_limit: 5000
      tpm_limit: 20000000
      enabled: true

# Opt-in consumer subscription OAuth pool (strictly disabled by default; manage via `ogem login`)
oauth_pool:
  enabled: false
  store_dir: "~/.ogem/oauthpool"
  encryption_key_env: "OGEM_OAUTH_POOL_ENCRYPTION_KEY"
  selection_strategy: "fill_first" # "fill_first" or "round_robin"
  refresh_ahead: 10m
  cooldown_default: 5m
  min_refresh_backoff: 5s
  max_refresh_backoff: 15m

# Native enterprise provider endpoint metadata (credentials come from env vars)
# openai_organization: "org-..."         # Optional OpenAI-Organization header (env: OPENAI_ORG_ID)
# openai_project: "proj_..."             # Optional OpenAI-Project header (env: OPENAI_PROJECT_ID)
# google_cloud_project: "my-gcp-project"
# model_garden_project: "my-gcp-project"
# model_garden_region: "global"
# modelgarden_api_version: "v1"          # "v1" (default) or "v1beta1" for preview MaaS models
# azure_base_url: "https://your-resource.openai.azure.com"
# azure_api_version: "v1"                # "v1" for Azure OpenAI v1 (/openai/v1/...) or dated version e.g. "2024-10-21"
# azure_deployments:
#   gpt-6.2-sol: "gpt-62-sol-prod"
# bedrock_region: "us-east-1"
# huggingface_base_url: "https://router.huggingface.co/v1"
# watsonx_project_id: "your-project-id"
# watsonx_space_id: "your-space-id"      # Deployment space alternative to watsonx_project_id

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
  # Unified Vertex AI provider: routes Gemini, Imagen & claude-* models (legacy alias: vclaude)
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
        tags: ["us-residency", "residency-only"] # Region-level tags ("exclusive" / "residency-only" isolated from untagged traffic)
        models:
          - name: "gemini-3.7-flash"
            rate_key: "gemini-3.7-flash"
            rpm: 1_000
            tpm: 12_000_000
            tags: ["fast-tier"]                  # Optional model-level routing tags (merged with region tags)
      europe-west4:
        tags: ["eu-residency"]
```

> **Note on `default` regions:** The `default` block under `regions` is a template copied into every concrete region (e.g., `us-central1`, `europe-west4`). It is never routable by itself—always declare at least one concrete region. Endpoints tagged `exclusive` or `residency-only` (at either region or model level) are excluded from untagged requests and reachable only via matching `X-Ogem-Tags` / `x-litellm-tags` headers or a declarative `residency_groups` entry.

---

## 2. Environment Variable Reference

See [`../.env.template`](../.env.template) for a copy-paste template.

### Core & Lifecycle

| Variable | Default | Purpose |
|---|---|---|
| `PORT` | `8080` | HTTP listen port |
| `AUTO_DISCOVER` | `false` (`true` when `config.yaml` missing) | Zero-config auto-discovery across all 137 built-in providers from env vars |
| `DETECT_LOCAL` | `false` | Concurrently probe local Ollama (`:11434`), LM Studio (`:1234`), vLLM (`:8000`), and SGLang (`:30000`) within `250ms` (same as `--detect-local`) |
| `CONFIG_SOURCE` | `config.yaml` | Local YAML path or remote HTTP(S) URL (10 MiB max) |
| `CONFIG_TOKEN` | — | Optional Bearer token for remote `CONFIG_SOURCE` fetches |
| `OGEM_WATCH_CONFIG` | `false` | Enable `fsnotify` automatic hot-reload on config file changes (same as `ogem serve --watch`) |
| `OGEM_WATCH_DEBOUNCE` | `300ms` | Debounce window coalescing rapid write/rename bursts before hot-reloading |
| `OGEM_UI_DIR` | — | Path to built React 19 Workbench & RBAC Admin UI directory (`index.html`, served with build-time Brotli/Gzip pre-compression) |
| `OGEM_PUBLIC_CATALOG` | `false` | Permit unauthenticated read-only `GET` on `/v1/models`, `/v1/providers`, and `/v1/gateway/health` |
| `OGEM_CREDENTIAL_STRATEGY` | `fill_first` | Selection strategy for `provider_credentials` pools: `fill_first`, `weighted`, or `round_robin` |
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
| `OGEM_DATABASE_DRIVER` | `sqlite` (if DSN set) | SQL persistence driver: `sqlite` (pure-Go `CGO_ENABLED=0` WAL) or `postgres` (`pgx/v5`) |
| `OGEM_DATABASE_DSN` | — | SQLite path / `:memory:` or PostgreSQL URL (`postgres://...`) for Orgs/Teams/Users/Keys, SpendLogs & hash-chained AuditLogs |
| `VALKEY_ENDPOINT` | — | Valkey `host:port` for multi-replica HA state, keys, quotas, responses & cache |
| `OGEM_OIDC_ENABLED` | `false` | Enable OIDC Authorization Code + PKCE S256 browser SSO (auto-enabled when issuer, client ID, redirect URL & session secret are set) |
| `OGEM_OIDC_ISSUER` / `OGEM_OIDC_DISCOVERY_URL` | — | OIDC provider issuer URL (and optional `.well-known/openid-configuration` override) |
| `OGEM_OIDC_CLIENT_ID` / `OGEM_OIDC_CLIENT_SECRET` | — | OIDC client credentials (secret never logged or serialized) |
| `OGEM_OIDC_REDIRECT_URL` | — | Registered callback URL (e.g. `https://ogem.example.com/auth/callback`) |
| `OGEM_OIDC_SCOPES` | `openid,email,profile` | Comma- or space-separated OIDC scopes |
| `OGEM_OIDC_ALLOWED_ORGS` / `OGEM_OIDC_ALLOWED_DOMAINS` | — | Comma-separated IdP organization / email-domain allowlists |
| `OGEM_OIDC_ADMIN_EMAILS` | — | Comma-separated emails automatically granted the `platform_admin` RBAC role |
| `OGEM_OIDC_PROVIDER_NAME` | `SSO` | Display label shown on the login UI button |
| `OGEM_SESSION_SECRET` / `OGEM_SESSION_TTL` | — / `8h` | HMAC cookie signing secret and browser session lifetime |
| `OGEM_ENCRYPTION_KEY` | — | 32-byte AES-256-GCM key (base64 or 64-char hex) for field encryption at rest (`enc:v1:`) |
| `OGEM_KMS_KEY` | — | 32-byte master KEK (base64 or 64-char hex) for `LocalEnvelopeKMS` (`kms:v1:`) |
| `VAULT_TOKEN` | — | HashiCorp Vault token for `VaultTransitKMS` envelope encryption (`kms.provider: "vault"`) |
| `CORS_ALLOWED_ORIGINS` | — | Comma-separated explicit origins for data-plane CORS |
| `PRICING_FILE` | — | Path to JSON pricing override catalog (Ogem or LiteLLM format) |

> **Accepted Data-Plane Auth Headers:** Requests authenticate via `Authorization: Bearer <key>`, falling back to `x-api-key: <key>` when `Authorization` is omitted, to LiteLLM's **`x-litellm-api-key: <key>`** when both are absent, and to an **`API-KEY: <key>`** header (as API gateways that inject a service key send it) when all three are absent. (Gemini routes also accept `x-goog-api-key` and `?key=`; browser Realtime WebSockets also accept `Sec-WebSocket-Protocol`.)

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
| `OGEM_REALTIME_ALLOW_PRIVATE_NETWORKS` | `false` | Permit private/loopback Realtime upstream WS targets (alias: `REALTIME_ALLOW_PRIVATE_NETWORKS`) |
| `OGEM_ENABLE_RESPONSES_WS` | `false` | Enables WebSocket Responses API on `/v1/responses` (WS upgrade) & `/backend-api/codex/responses` (alias: `ENABLE_RESPONSES_WS`) |
| `OGEM_RESPONSES_WS_UPSTREAM_URL` | — | Optional direct upstream WS Responses URL (falls back to HTTP/SSE bridge when unset or on failover; alias: `RESPONSES_WS_UPSTREAM_URL`) |
| `ENABLE_TENANCY_API` | `false` | Mounts master-guarded `/tenants*` control API |
| `ENABLE_CACHE_API` | `false` | Mounts master-guarded `/cache/*` control API |
| `OGEM_OAUTH_POOL_ENCRYPTION_KEY` | — | Optional explicit AES-256-GCM key for `oauth_pool` token store (otherwise auto-generated `0600` `.key` file) |
| `OGEM_OAUTH_{CLAUDE,CODEX,COPILOT,GEMINI}_CLIENT_ID` | — | OAuth2 client IDs for opt-in consumer OAuth pool accounts (`ogem login <provider>`) |

### Usage Callback, Alerting, Vertex Batch & Gateway Headers

| Variable | Default | Purpose |
|---|---|---|
| `OGEM_USAGE_CALLBACK_URL` | — | Async post-response usage callback URL (auto-enables `usage_callback`) |
| `OGEM_USAGE_CALLBACK_API_KEY` | — | Outbound callback secret sent in `x-internal-api-key` (or `api_key_header`) |
| `OGEM_USAGE_CALLBACK_METADATA_HEADER` | `X-Ogem-Usage-Metadata` | Inbound header(s) carrying the gateway's JSON callback metadata (comma separated, first match wins) |
| `OGEM_ALERT_WEBHOOK_URL` | — | Proactive operational alert webhook URL (auto-enables `alerting` with default `burst_4xx` + `credit_exhaustion`; alias/fallback: `SLACK_WEBHOOK_URL`) |
| `SLACK_WEBHOOK_URL` | — | Slack webhook URL fallback when `OGEM_ALERT_WEBHOOK_URL` is unset |
| `OGEM_VERTEX_BATCH_BUCKET` | — | GCS bucket for Vertex AI Batch Prediction on `/v1/messages/batches` (auto-enables `vertex_batch`) |
| `OGEM_VERTEX_BATCH_REGION` | `us-east5` | Vertex AI location for Claude batch prediction jobs |
| `OGEM_VERTEX_BATCH_GEMINI_REGION` | `global` | Vertex AI location for Gemini batch prediction jobs (Gemini 3+ global batch endpoint) |
| `OGEM_CALLER_ID_HEADERS` | — | Request headers naming the calling project (`caller_id_headers`), for Activity scoping and burst alerts |
| `OGEM_COST_RESPONSE_HEADERS` | — | Extra response headers carrying the request cost in USD (`cost_response_headers`), besides `X-Ogem-Cost-USD` |
| `OGEM_CORS_EXTRA_HEADERS` | — | Extra request headers browsers may send cross-origin (`cors_extra_headers`) |

### Provider Credentials & Universal Multi-Account KeyPools

Every API-key-authenticated provider across all **137 built-in providers** (both the 17 native/enterprise adapters and all 120 `provider/compat` presets) supports **universal comma-separated `<PROVIDER>_API_KEYS`** multi-account `KeyPool` rotation with automatic per-key `429`/`401`/`403` exponential cooldown failover:

- **17 Native & Enterprise Providers**:
  - Core & Cloud LLMs: `OPENAI_API_KEY` / `OPENAI_API_KEYS`, optional **`OPENAI_ORG_ID`** (or `OPENAI_ORGANIZATION` → `openai_organization`, sends `OpenAI-Organization` header) and **`OPENAI_PROJECT_ID`** (or `OPENAI_PROJECT` → `openai_project`, sends `OpenAI-Project` header), `CLAUDE_API_KEY` / `CLAUDE_API_KEYS`, `GENAI_STUDIO_API_KEY` / `GENAI_STUDIO_API_KEYS`, `GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_REGION` (default `"us-central1"`), **`VERTEX_CLAUDE_REGION`** (legacy alias `VCLAUDE_REGION`, default `"us-east5"` for Claude-on-Vertex auto-discovery under unified `vertex`), `GOOGLE_APPLICATION_CREDENTIALS`, `MODEL_GARDEN_PROJECT`, `MODEL_GARDEN_REGION`, **`MODELGARDEN_API_VERSION`** (`modelgarden_api_version`, default `"v1"`, supports `"v1beta1"` for preview MaaS models), `AZURE_OPENAI_API_KEY` / `AZURE_OPENAI_API_KEYS` (prefix with `"Bearer "` for Entra ID tokens), `AZURE_OPENAI_ENDPOINT`, `AZURE_OPENAI_API_VERSION` (`"v1"` for Azure OpenAI v1 API), `AZURE_OPENAI_DEPLOYMENTS`, `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, optional **`BEDROCK_GUARDRAIL_ID`** & **`BEDROCK_GUARDRAIL_VERSION`** (default `"DRAFT"`, used by native Bedrock `ApplyGuardrail` on `/v1/moderations`), `HUGGINGFACE_API_KEY` / `HUGGINGFACE_API_KEYS`, `HUGGINGFACE_BASE_URL` (default `https://router.huggingface.co/v1`), `COHERE_API_KEY` / `COHERE_API_KEYS`, `GROQ_API_KEY` / `GROQ_API_KEYS`, `MISTRAL_API_KEY` / `MISTRAL_API_KEYS`, `OPENROUTER_API_KEY` / `OPENROUTER_API_KEYS`, `XAI_API_KEY` / `XAI_API_KEYS`.
  - Native Media & IBM Enterprise:
    - **ElevenLabs** (`elevenlabs`): `ELEVENLABS_API_KEY` / `ELEVENLABS_API_KEYS`, optional `ELEVENLABS_BASE_URL` (default `https://api.elevenlabs.io/v1`).
    - **Deepgram** (`deepgram`): `DEEPGRAM_API_KEY` / `DEEPGRAM_API_KEYS`, optional `DEEPGRAM_BASE_URL` (default `https://api.deepgram.com/v1`).
    - **Black Forest Labs / FLUX** (`bfl`): `BFL_API_KEY` / `BFL_API_KEYS`, optional `BFL_BASE_URL` (default `https://api.bfl.ai/v1`).
    - **IBM watsonx.ai** (`watsonx`): `WATSONX_API_KEY` / `WATSONX_API_KEYS`, `WATSONX_PROJECT_ID` or **`WATSONX_SPACE_ID`** (`watsonx_space_id`), optional `WATSONX_BASE_URL` / `WATSONX_URL` (defaults per region to `https://{region}.ml.cloud.ibm.com`), `WATSONX_REGION` (default `us-south`), `WATSONX_API_VERSION` (default `2024-05-31`), `WATSONX_IAM_URL` (default `https://iam.cloud.ibm.com/identity/token`).
- **120 Built-In Presets (`provider/compat`)**:
  - **Uniform Convention**: Every built-in preset follows `<PROVIDER>_API_KEY` (single key), `<PROVIDER>_API_KEYS` (comma-separated multi-account `KeyPool`, e.g., `DEEPSEEK_API_KEYS="sk-1,sk-2"`), and `<PROVIDER>_BASE_URL` (endpoint override).
  - **Representative Presets & Provider-Native Env Names**: `DEEPSEEK_API_KEY`, `UPSTAGE_API_KEY`, `MINIMAX_API_KEY`, `BASETEN_API_KEY`, `SCALEWAY_API_KEY` / `SCW_SECRET_KEY`, `OVHCLOUD_API_KEY`, `DATABRICKS_API_KEY`, `SNOWFLAKE_API_KEY`, `GITHUB_TOKEN` (`GITHUB_MODELS_BASE_URL`), `VERCEL_AI_GATEWAY_API_KEY` (`VERCEL_AI_GATEWAY_BASE_URL`), `FRIENDLI_TOKEN`, `REPLICATE_API_TOKEN`, `HEROKU_INFERENCE_KEY` (`HEROKU_INFERENCE_URL`), `AWS_BEARER_TOKEN_BEDROCK`, `ARK_API_KEY` (`ARK_BASE_URL`, Volcengine), `LAMBDA_API_KEY`, `HYPERBOLIC_API_KEY`, `AI21_API_KEY`, `WRITER_API_KEY`, `SILICONFLOW_API_KEY`, plus 13 self-hosted/local zero-cost engines (`OLLAMA_BASE_URL`, `VLLM_BASE_URL`, `LMSTUDIO_BASE_URL`, `SGLANG_BASE_URL`, `LLAMACPP_BASE_URL`, `DOCKER_MODEL_RUNNER_BASE_URL`, `XINFERENCE_BASE_URL`, etc.).
  - **Runtime Discovery**: Call `GET /v1/providers` (or run `ogem providers`, or open the 4-tab `/admin` console) to inspect exact `env_api_key`, `env_base_url`, capabilities, ZDR status, and active state for all 137 built-in providers. See [Providers & KeyPool](providers.md) for the complete 5-category catalog.

---

## 3. CLI Subcommands

| Subcommand | Example | Description |
|---|---|---|
| *(default / `serve`)* | `ogem serve [--config path] [--auto] [--detect-local] [--watch] [--port N]` | Starts the gateway; falls back to zero-config auto-discovery when `config.yaml` is missing or `AUTO_DISCOVER=true`. Pass `--watch` to enable `fsnotify` hot-reload on config edits, atomic renames, and K8s ConfigMap swaps. |
| **`run`** | `ogem run [--detect-local] [--target claude-code] [--listen 127.0.0.1:0] -- claude` | Starts an ephemeral in-process proxy (default `127.0.0.1:0`) with an automatic 256-bit per-session auth token (isolating upstream keys), injects target client env vars, runs `<cmd>` quietly for TUI safety, forwards signals, and propagates the exit code (`--config`, `--auto`, `--detect-local`, `--target`, `--listen`). |
| **`init`** | `ogem init` | Generates a secret-free starter `config.yaml` and companion `.env` with random 256-bit `ogem_` / `ogem_master_` tokens. |
| **`migrate`** | `ogem migrate --from litellm litellm_config.yaml --output config.yaml --env .env` | Converts LiteLLM or CLIProxyAPI (`--from cliproxyapi`) YAML into Ogem YAML + secret-isolated `.env`. |
| **`env`** | `eval "$(ogem env --target claude-code)"` | Emits strictly shell-escaped exports (`--shell sh\|fish\|powershell`) for `claude-code`, `codex`, `gemini-cli`, `openrouter`, `cursor`, `openai`, or `all`. |
| **`doctor`** | `ogem doctor` | Runs self-checks on config syntax, fail-closed auth posture, detected providers/pools, and storage writability. |
| **`providers`** | `ogem providers` | Lists all 137 built-in providers with category, auth env vars, ZDR flag, and configured state. |
| **`login`** | `ogem login <claude\|codex\|copilot\|gemini> [flags]` | Manages opt-in consumer OAuth pool accounts (PKCE S256 or RFC 8628 Device Code flow). Flags: `--config`, `--enable`, `--store-dir`, `--list`, `--status`, `--remove <id>`, `--label`, `--proxy <url>`, `--flow auto\|pkce\|device`, `--no-loopback`, `--code <code-or-url>`, `--json`. |
| **`version`** | `ogem version` | Prints the compiled release tag, Git commit hash, and Go runtime version. |

> **Embedding Ogem in Go:** You can also embed the full gateway runtime directly inside any Go application—with zero-socket direct calls (`ChatCompletion`, `ChatCompletionStream`), zero-socket in-process HTTP (`Handler()`, `RoundTripper()`, `HTTPClient()`), or an embedded server (`Start(ctx)`, `Run(ctx)`)—via **`github.com/yanolja/ogem/gateway`**. See [In-Process Proxy: Ephemeral CLI (`ogem run`) & Embeddable Go SDK (`gateway`)](migration.md#5-in-process-proxy-ephemeral-cli-ogem-run--embeddable-go-sdk-gateway).

---

## 4. State & Persistence Options

| Mode | Configuration | Best For |
|---|---|---|
| **Embedded SQLite (Pure-Go WAL)** | `database.driver: sqlite`, `database.dsn: ./data/ogem.db` (or `OGEM_DATABASE_DRIVER=sqlite`, `OGEM_DATABASE_DSN=./data/ogem.db`) | Single-binary enterprise deployments with zero external DB (`CGO_ENABLED=0` via `modernc.org/sqlite`, WAL mode, 1 pinned writer + concurrent read-only pool). Persists `Organizations → Teams → Users → Virtual Keys`, batched `SpendLogs`, and tamper-evident SHA-256 hash-chained `AuditLogs`. |
| **PostgreSQL (`pgx/v5`)** | `database.driver: postgres`, `database.dsn: postgres://...` (or `OGEM_DATABASE_DRIVER=postgres`, `OGEM_DATABASE_DSN=...`) | Multi-replica production control planes needing shared durable SQL storage for organizations, teams, users, virtual keys, spend analytics, and verifiable audit chains (combine with `VALKEY_ENDPOINT` for low-latency distributed rate limits and semantic/stream caching). |
| **Single-Binary JSON Disk Store** | `KEY_STORE_PATH=./data/keys.json` (leave `database` and `VALKEY_ENDPOINT` empty) | Lightweight single-node deployments needing only virtual-key persistence. Virtual keys, budgets, and metadata flush atomically to disk; rate-limit state uses a bounded in-memory store. |
| **Multi-Replica HA with Valkey** | `VALKEY_ENDPOINT=valkey:6379` | Horizontally scaled clusters. Uses **Valkey** (OSI-licensed open-source Redis fork) to share `ValkeyKeyManager` (with deletion tombstones), atomic `QuotaReserver`, rate limits, `StateResponseStore`, model cooldowns, session affinity, shared latency metrics, and distributed exact/semantic/stream/embeddings caches across all replicas. |

---

## 5. Deployment Options

### One-Line Verified Binary Installer

Install the SHA-256 verified single static binary on Linux or macOS (`x86_64` / `arm64`) using [`../scripts/install.sh`](../scripts/install.sh):

```bash
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." ogem
```

### One-Click Cloud & Kubernetes Deploy

- **Render** ([`../render.yaml`](../render.yaml)): [Deploy to Render Blueprint](https://render.com/deploy?repo=https://github.com/yanolja/ogem) (`AUTO_DISCOVER=true`, 1 GB `/app/data` disk, auto-generated `OPEN_GEMINI_API_KEY` & `MASTER_API_KEY`, `/healthz`).
- **Railway** ([`../railway.toml`](../railway.toml)): [Deploy on Railway](https://railway.com/new/github?repo=https://github.com/yanolja/ogem) (Dockerfile build, `/healthz` healthcheck, restart-on-failure).
- **Fly.io** ([`../fly.toml`](../fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy` (`ogem_data` mount, 512 MB VM, `AUTO_DISCOVER=true`).
- **Kubernetes Helm** ([`../deploy/helm/ogem/`](../deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...` (non-root read-only rootfs UID `10001`, `/healthz` + `/readyz`, Prometheus scrape annotations, optional PVC & ConfigMap). See [1-Click Switch & Migration](migration.md) for full deploy instructions.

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

The official [`../Dockerfile`](../Dockerfile) builds a static `CGO_ENABLED=0` Go binary on `alpine:3.22` and executes under an explicit numeric **`USER 10001`** (`ogem`) with a built-in `/healthz` `HEALTHCHECK`—satisfying strict Kubernetes `runAsNonRoot: true` and GCP Cloud Run non-root admission policies out of the box:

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

### GCP Cloud Run Deployment

Deploy Ogem directly to **Google Cloud Run** using Application Default Credentials (ADC) for Vertex AI inference (Gemini + Claude) and Vertex AI Batch Prediction (`/v1/messages/batches` via GCS JSONL):

```bash
gcloud run deploy ogem \
  --image ynext/ogem:latest \
  --region us-central1 \
  --port 8080 \
  --cpu 2 --memory 512Mi \
  --service-account ogem-vertex@my-gcp-project.iam.gserviceaccount.com \
  --set-env-vars "GOOGLE_CLOUD_PROJECT=my-gcp-project,AUTO_DISCOVER=true,OGEM_VERTEX_BATCH_BUCKET=my-vertex-batch-bucket,OGEM_VERTEX_BATCH_REGION=us-east5,OGEM_VERTEX_BATCH_GEMINI_REGION=global" \
  --set-secrets "OPEN_GEMINI_API_KEY=ogem-api-key:latest,OGEM_ALERT_WEBHOOK_URL=ogem-slack-webhook:latest,OGEM_USAGE_CALLBACK_API_KEY=ogem-usage-callback-key:latest"
# Optional multi-instance HA state (shared latency metrics, session affinity, alert dedup, quotas):
#   add --vpc-connector <connector> --set-env-vars "VALKEY_ENDPOINT=<memorystore-ip>:6379"
```

> **IAM roles for the Cloud Run service account:** Grant `roles/aiplatform.user` on the GCP project and `roles/storage.objectAdmin` on `OGEM_VERTEX_BATCH_BUCKET` (required for GCS JSONL staging and atomic `ifGenerationMatch=0` single-billing markers under `batches/{batchID}/billed`).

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

- [1-Click Switch & Migration](migration.md) — Zero-config start, ephemeral `ogem run`, embeddable Go `gateway`, 1-click migration from OpenRouter / LiteLLM / CLIProxyAPI, cloud/K8s deploy, and 4-tab `/admin` console
- [Protocols & APIs](protocols-and-apis.md) — OpenAI, `/api/v1/*`, Anthropic (+ Vertex AI batches), Gemini, MCP, generic HTTP `passthrough_routes`, `/v1/alerts/status`, `/v1/credits`, `/admin`, and Realtime endpoints
- [Providers & KeyPool](providers.md) — All 137 built-in providers (17 native/enterprise + 120 presets), `GET /v1/providers`, and custom OpenAI-compat definitions
- [Routing & Reliability](routing-and-reliability.md) — Auto-router (`ogem/auto`, `openrouter/free`), `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast` variants, `@preset/<name>`, `model_aliases`, tags & strict `residency_groups`, HRW `session_affinity`, cross-pod `shared_metrics`, cold-leg `warmup`, `provider` preferences, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md) — Auth gate (`Bearer`/`x-api-key`/`x-litellm-api-key`/`API-KEY`), guardrails, async `usage_callback`, proactive `alerting` (`/v1/alerts/status`), `/readyz`, hot-reload, and graceful shutdown
- [SDKs & Development](sdks-and-development.md) — Official SDKs and local Go 1.26+ build & test workflow
