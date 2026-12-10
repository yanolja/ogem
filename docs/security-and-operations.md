[← Back to README](../README.md)

# Security & Operations

Every security, guardrail, multi-tenancy, caching, and observability capability in Ogem is built directly into the single Apache 2.0 binary—never gated behind an enterprise paywall.

---

## 1. Fail-Closed Zero-Trust Perimeter

### Authentication Gate (`auth.Gate`)

- **Fail-Closed Default**: Ogem refuses to serve unauthenticated traffic unless `ALLOW_UNAUTHENTICATED=true` (`allow_unauthenticated: true`) is explicitly set for local development.
- **Data-Plane Credential Precedence**: Evaluates `Authorization: Bearer <key>` → `x-api-key` → `x-litellm-api-key` → NEXT Hub **`API-KEY`** strictly in order when preceding headers are omitted.
- **Constant-Time Verification**: Master keys (`OPEN_GEMINI_API_KEY` / `MASTER_API_KEY`) and virtual keys are verified using `crypto/subtle` constant-time comparison.
- **Least-Privilege Evaluation**: Virtual keys are evaluated **before** master keys so scoped tenant credentials always take precedence over administrative privileges.
- **Non-Root Container Hardening**: Official [`../Dockerfile`](../Dockerfile) executes as explicit numeric **`USER 10001`** (`ogem`), passing Kubernetes `runAsNonRoot: true`, NEXT Hub Runtime, and GCP Cloud Run admission policies without overrides.
- **Enterprise Identity**: Built-in RSA PEM JWT verification and OAuth2 middleware with a pluggable `UserRoleResolver` for RBAC role mapping.

### Multi-Replica Virtual Keys & Atomic Quotas

- **Single-Node (`MemoryManager` + `KEY_STORE_PATH`)**: Virtual keys, model allowlists, budgets, and metadata persist atomically to disk—zero external database required.
- **Multi-Replica HA (`ValkeyKeyManager`)**: Authoritative per-key storage in Valkey with deletion tombstones so revoked or rotated keys never resurrect across replicas.
- **Atomic `QuotaReserver`**: Both `MemoryManager` and `ValkeyKeyManager` perform atomic pre-call quota reservation and post-call settlement, eliminating concurrent overspend races across parallel requests.

### Multi-Tenancy & Scoped Isolation (`tenancy/`, `files/`)

- **Admission & Lifecycle**: `AdmitRequest` enforces active tenant status (blocking suspended tenants immediately) and checks hourly, daily, and monthly request, token, and USD cost quotas before upstream dispatch; `RecordInferenceUsage` settles actual consumption.
- **Metadata & Snapshots**: Tenant reads return deep-copied snapshots, with atomic `PATCH /tenants/{tenant_id}/metadata` and `DELETE /tenants/{tenant_id}/metadata/{key}` mutations.
- **Scoped Data Resources**: `files.Scope` isolates `/v1/files`, `/v1/fine_tuning/jobs`, `/v1/batches`, `/v1/responses/{id}`, and `/v1/generation?id=...` strictly by caller tenant.

### CORS & HTTP Security Headers

- **Explicit Data-Plane CORS**: Empty by default (cross-origin browser calls rejected). Set `CORS_ALLOWED_ORIGINS` (`allowed_origins`) to permit explicit origins on data-plane routes only (including `API-KEY`, `X-Ogem-Tags`, `x-litellm-tags`, `X-Session-ID`, `X-Ogem-Session-ID`, `X-NextHub-Project-ID`, and `x-ncp-upstream-callback-metadata`).
- **Zero Control-Plane CORS**: Administrative routes (`/admin*`, `/v1/keys*`, `/v1/routing/*`, `/v1/alerts/*`, `/tenants*`, `/cache/*`) never attach CORS headers and require master-key authorization.
- **Defense-in-Depth Headers**: Every response sets `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and `Cache-Control: no-store`.

---

## 2. Pluggable Pre/Post/Streaming Guardrails

`guardrails.Pipeline` evaluates requests and responses across `PreCall`, `PostCall`, and `Stream` phases and defaults to **fail-closed** (`failure_mode: closed`):

| Guardrail | Phases | Behavior |
|---|---|---|
| **`PromptInjectionGuardrail`** | `PreCall` | Deterministic prompt-injection detection and scoring (`block_prompt_injection: true`). |
| **`TopicKeywordGuardrail`** | `PreCall`, `PostCall`, `Stream` | Blocks (`keyword_action: block`) or masks (`keyword_action: mask`) configured keywords and regex patterns (`blocked_keywords`). |
| **`MaxContentLengthGuardrail`** | `PreCall` / `PostCall` | Enforces character limits on prompts (`max_input_chars`) and outputs (`max_output_chars`). |
| **`WebhookGuardrail`** | `PreCall`, `PostCall`, `Stream` | Calls an external HTTP policy engine or LLM-judge (`webhook_url`, `webhook_headers`, `webhook_timeout` default `5s`). Protected by socket-level SSRF dial-control (`allow_private_networks: false` default) and strict same-origin redirect rejection; webhook headers are redacted from logs. |

---

## 3. Sync & Streaming SSE PII Redaction

- **Sync Masking (`ENABLE_PII_MASKING=true`)**: Redacts PII in prompts and responses across both `part.Text` and `part.Content.TextContent`.
- **Per-Choice Streaming SSE PII Redaction (`ENABLE_STREAM_PII_REDACTION=true`)**: Instantiates an independent `StreamPIIRedactor` per response choice using a bounded lookahead buffer (default `64` bytes lookahead, max `128` bytes holdback) so sensitive values split across SSE token chunks are masked before reaching the client.
- **Guardrail-Checked Lookahead Flush**: Streaming chunks pass through both per-choice PII redaction and a streaming guardrail overlap window (`128` bytes) prior to flushing downstream, preventing split-chunk guardrail bypasses.

---

## 4. Network, Multimodal, Timeout, Body-Size & Rate-Limit Hardening

- **Socket-Level SSRF Dial-Control**: `image.Policy`, `mcp.Client`, `guardrails.WebhookGuardrail`, `billing.CallbackDispatcher`, `alerting.Monitor` (webhooks & balance checks), and `passthrough_routes` validate URLs and resolved IPs at socket connect time, blocking private, loopback, link-local, and cloud metadata ranges (DNS-rebinding resistant) unless `allow_private_networks: true` is explicitly set. Multimodal image downloads also enforce `IMAGE_TIMEOUT` (`30s`), `IMAGE_CACHE_TTL` (`1h`), and a `20 MiB` per-image cap.
- **Shared Per-Request `image.Budget`**: Enforces cumulative multimodal bounds (default `16` images and `40 MiB` total bytes per request) atomically across data URLs, cache hits, and fresh downloads across Claude, Vertex Claude, AI Studio, and Vertex AI adapters.
- **Pass-Through Credential Isolation**: Config-defined `passthrough_routes` strip inbound caller credentials (`Authorization`, `x-api-key`, `x-litellm-api-key`, `API-KEY`, `Cookie`) and RFC 9110 hop-by-hop headers before injecting `api_key_env` secrets upstream, preventing client token leakage.
- **Cross-Origin Redirect Rejection**: All authenticated provider HTTP clients (`provider.RejectCrossOriginRedirects`), MCP clients, guardrail/billing/alert webhooks, and pass-through routes cap redirects and reject any scheme, host, or effective-port change so API keys and POST bodies cannot leak via 307/308 redirects.
- **Ingress & Streaming Timeouts**:
  - HTTP server: `ReadHeaderTimeout: 10s`, `IdleTimeout: 120s`, `MaxHeaderBytes: 1 MiB`.
  - Body-phase ingress read deadline: `30s` via `http.ResponseController`, cleared cleanly once decoded (and cleared before SSE/WebSocket transitions so long-lived streams are never killed by ingress timeouts).
  - Upstream SSE stream idle deadline: `90s` (`DefaultStreamIdleTimeout`, failing closed with `ErrStreamIdleTimeout`), plus premature-EOF truncation detection (`ErrStreamTruncated`) when an upstream stream ends without `[DONE]` or a `finish_reason`.
  - Per-request upstream timeout: `REQUEST_TIMEOUT` (default `120s`).
- **Bounded HTTP Body Tiers**:
  - `64 KiB` — Control-plane JSON (`/v1/keys`, `/v1/routing/config`)
  - `1 MiB` — Estimation, fine-tuning, and batch JSON (`/v1/cost/estimate`, `/v1/fine_tuning/jobs`, `/v1/batches`)
  - `32 MiB` — Inference JSON & multipart uploads (`/v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1beta/*`, `/v1/files`, `/v1/images/*`, `/v1/audio/*`)
  - (`2 MiB` inbound / `8 MiB` upstream for MCP; `10 MiB` cap for remote `CONFIG_SOURCE`)
- **Rule-Scoped Rate Limiting**: `security.AdvancedRateLimiter` preserves `LimitScope` in counter keys with normalized endpoint route templates (collapsing dynamic resource IDs to `:id`) and applies limits in strict specificity order: **virtual key → tenant → model/provider → global**.

---

## 5. Policy-Versioned Canonical Caching

Enable response caching with `ENABLE_CACHE=true` (`CACHE_TTL`, default `5m`), backed by in-memory storage or Valkey HA:

- **Strategies**: `exact`, `semantic`, `token`, `hybrid`, and `adaptive`, with gzip payload compression and cache warming.
- **Real Embedding-Backed Semantic Cache**: Semantic and hybrid lookups wire directly into Ogem's configured embedding providers via `cache.Embedder` (failing over safely to exact matching if no embedder is configured).
- **Unconditional Tenant Isolation**: Every exact, semantic, and token cache lookup is strictly partitioned by tenant identity—responses are never shared across tenants.
- **Canonical Request Hashing & Policy Versioning**: Cache keys hash the full canonical request (`model`, `messages`, `tools`, `tool_choice`, `response_format`, `seed`, `stop`, `provider_prefs`) combined with an automatic `policy_version`. Updating guardrails or reloading policy config bumps the policy epoch so stale responses cached under looser rules are never served.

---

## 6. Async Post-Response Usage/Cost Webhook Callback (`usage_callback`)

`billing.CallbackDispatcher` asynchronously reports completed inference, pass-through, and Vertex AI batch costs to an external billing collector without blocking client responses—fully wire-compatible with **NEXT Hub `useUpstreamCallback` (`NcpUpstreamCallback`)**:

- **Configuration & Env Vars**: Enable via `usage_callback` in [`config.yaml`](configuration.md#1-annotated-configyaml-reference) or environment variables `OGEM_USAGE_CALLBACK_URL` (fallback `NCP_UPSTREAM_CALLBACK_URL`) and `OGEM_USAGE_CALLBACK_API_KEY` (fallback `NEXTHUB_SERVICE_API_KEY`). Secrets are never serialized in YAML and are masked by `Config.Redacted()`.
- **Wire Contract**:
  - Sends `POST` with `Content-Type: application/json` and `x-internal-api-key` (configurable via `api_key_header`).
  - Parses the inbound `x-ncp-upstream-callback-metadata` JSON object (configurable via `metadata_header`, bounded to `16 KiB`) and merges its top-level fields into the payload while stripping reserved billing keys (`cost`, `upstreamCost`, `attributes`) so untrusted headers cannot spoof billing. Set `require_metadata: true` to skip dispatch when the header is absent.
  - Emits `cost` (sell cost USD) and optional `upstreamCost` (automatically emitted alongside `cost = upstreamCost * margin_multiplier` when `margin_multiplier != 1.0`, or whenever upstream cost is supplied separately).
  - Emits bounded, sanitized `attributes` (max `10` entries, keys matching `^[a-z0-9_-]{1,32}$`, string values ≤ `128` runes; defensively drops sensitive keys such as `prompt`, `response`, `messages`, `content`, `api_key`, `authorization`, `secret`, `email`, `phone`, `ssn`, `pii`).
- **Delivery & Retry Guarantees**: Runs over a bounded non-blocking worker pool (default `max_queue_size: 2048`, `workers: 4`, per-attempt `timeout: 10s`) with **5× exponential backoff retry (`1s, 2s, 4s, 8s, 16s`) strictly on HTTP `5xx` and transient transport/timeout errors**—never retrying `4xx` responses (including `429`). Pending callbacks drain cleanly during graceful shutdown.

---

## 7. Proactive Operational Alerting (`alerting`)

`alerting.Monitor` detects upstream provider incidents in real time and delivers Slack Block Kit (`webhook_format: "slack"`, default) or structured JSON (`webhook_format: "json"`) notifications via `OGEM_ALERT_WEBHOOK_URL` / `SLACK_WEBHOOK_URL` or the `alerting` YAML block:

| Detector | Config Key | Default | Trigger & Behavior |
|---|---|---|---|
| **Multi-Caller 4xx Bursts** | `burst_4xx` | Enabled (`window: 5m`, `min_distinct_callers: 3`) | Fires `passthrough_4xx_burst` when ≥ `min_distinct_callers` distinct callers (resolved from `X-NextHub-Project-ID` → virtual key ID → client IP) receive upstream 4xx errors on the same route/provider—filtering out single-caller bugs. |
| **Credit/Quota Exhaustion** | `credit_exhaustion` | Enabled (`true`) | Fires `critical` `credit_exhaustion` on upstream HTTP `402` or billing exhaustion messages (`insufficient_quota`, `credit balance is too low`, `out of credits`, `billing hard limit`, `exceeded your current quota`, `payment required`, `insufficient_balance`, `insufficient credits`). |
| **Failure & Latency Episodes** | `failure_episode` | Disabled (`window: 5m`, `min_requests: 10`, `failure_rate_threshold: 0.25`) | Fires `failure_episode` on rolling 5xx/transport error spikes and `latency_regression` when P95 exceeds `p95_latency_threshold`; automatically emits `episode_recovered` (`info`) when the episode heals. |
| **Provider Balance Checks** | `balance_checks[]` | None (`interval: 15m`) | Periodically polls upstream credit endpoints (supporting OpenRouter `data.limit_remaining` / `limit - usage` / `total_credits - total_usage` and `remaining_usd` / `balance` / `balance_usd`) and fires `balance_low` when remaining USD falls below `min_balance_usd`. |

- **Cross-Pod Deduplication**: Suppresses duplicate alerts per key for `quiet_period` (default `15m`) across replicas using Valkey/Redis (`ogem:alert:quiet:<hash>`) with a fast local in-memory cache and automatic in-memory fallback.
- **Secret Scrubbing & Inspection API**: Error snippets attached to alerts are truncated and scrubbed of Bearer/API tokens. Inspect recent alerts (up to 50 newest-first), active episodes, and delivery counters (`fired`, `suppressed`, `webhook_errors`) via master-key protected **`GET /v1/alerts/status`**.

---

## 8. Observability, Operational Probes, Hot-Reload & Shutdown

### OpenTelemetry Distributed Tracing

Enable `gen_ai.*` semantic-convention spans via `ENABLE_OTEL_TRACING=true`, `OTEL_EXPORTER_OTLP_ENDPOINT` (e.g., `http://localhost:4318`), `OTEL_SERVICE_NAME` (default `ogem`), and `OTEL_INSECURE`.

### Public Prometheus `/metrics`

- Exposes request totals, latency histograms, token counters, USD cost totals, error counters, cache hits, provider latency, active connections, and queue depth.
- **Aggregate-Only User Label Default**: `PROMETHEUS_INCLUDE_USER_LABEL` (`prometheus_include_user_label`) defaults to `false`, emitting `user_id="aggregate"` across request, token, and cost metrics to prevent unbounded label cardinality and avoid exposing user identifiers on public scrape endpoints.
- **Cardinality & Path Normalization**: Dynamic resource IDs in paths collapse to `:id`, and label cardinality caps default to `256` distinct values (overflowing cleanly to `_other`).

### Real-Time `X-Ogem-*` Attribution Headers

Every inference response includes real-time proxy attribution headers before the first body byte:

`X-Request-ID`, `X-Ogem-Provider`, `X-Ogem-Region`, `X-Ogem-Model`, `X-Ogem-Latency-Ms`, `X-Ogem-Overhead-Us`, `X-Ogem-Cost-USD`, `X-Ogem-Cache` (`HIT` | `MISS` | `BYPASS`), and `X-Ogem-Hedged` (`true` | `false`).

### Kubernetes Probes & Health

| Probe | Path | Behavior |
|---|---|---|
| **Liveness** | `GET /healthz` | Always returns `200 OK` (`{"status":"ok"}`) while the process is serving HTTP. |
| **Readiness** | `GET /readyz` | Returns `200 OK` (`status: ready`) **only** when at least one live constructed endpoint exists **and** at least one endpoint is currently routable (circuit breaker not `open` and not marked ping-unhealthy); otherwise returns `503 Service Unavailable` (`status: not_ready`). |
| **Summary** | `GET /health` | Non-sensitive component health summary. |
| **NEXT Hub Discovery** | `GET /nexthub/service.json` | Mounted when `nexthub.enabled: true` or `NEXTHUB_SERVICE_DEFINITION=true`; serves NEXT Hub `service sync` JSON (`displayName`, `description`, `baseUrl`, 17 canonical operations + `public_in_nexthub` pass-through routes). |

### Transactional Zero-Downtime Hot-Reload

Reload `config.yaml`, provider endpoints, circuit-breaker thresholds, guardrails, MCP servers, pricing catalogs (atomic `PricingCatalog` snapshots), and cache policy versions without dropping active streams:

```bash
# Signal reload
kill -HUP $(pgrep -f ogem)

# Or master-key protected HTTP reload
curl -X POST http://localhost:8080/admin/api/reload \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
```

Reloads validate and construct the new runtime state first; if validation or initialization fails, Ogem reverts cleanly and continues serving on the active configuration.

### HTTP-First Graceful Shutdown

On `SIGINT` or `SIGTERM`, Ogem executes an ordered drain bounded by `SHUTDOWN_TIMEOUT` (default `30s`):

1. Drains in-flight HTTP requests and active SSE streams **first** via `httpServer.Shutdown`.
2. Cancels the background provider ping loop and waits for exit.
3. Shuts down proxy subsystems and closes idle provider HTTP connections.
4. Flushes OpenTelemetry spans and closes the Valkey client **last**.

### Master-Key Control-Plane API Surface

| Prefix | Enable Flag | Key Routes |
|---|---|---|
| `/admin`, `/admin/api/*` | Always mounted (master-key guarded) | Dashboard, `/admin/api/stats`, `/admin/api/keys`, `/admin/api/keys/{create,delete}`, `POST /admin/api/reload` |
| `/v1/keys`, `/v1/keys/{id}` | `ENABLE_VIRTUAL_KEYS=true` | `POST`/`GET /v1/keys`, `GET`/`DELETE /v1/keys/{id}` |
| `/v1/routing/*` | Always mounted (master-key guarded) | `/v1/routing/stats`, `/v1/routing/health`, `PATCH /v1/routing/config`, `/v1/routing/endpoints/{p}/{r}`, `/v1/routing/circuit-breakers/*` |
| `/v1/alerts/status` | Always mounted (master-key guarded) | `GET /v1/alerts/status` (recent alerts, active failure/latency episodes, `fired`/`suppressed`/`webhook_errors` counters) |
| `/tenants`, `/tenants/*` | `ENABLE_TENANCY_API=true` | Full tenant CRUD, `/activate`, `/suspend`, `/usage`, `/limits`, `/settings`, `/security`, `/subscription`, `/access-check`, `PATCH /metadata`, `DELETE /metadata/{key}`, `/analytics` |
| `/cache/*` | `ENABLE_CACHE_API=true` | `/cache/stats`, `/cache/clear`, `/cache/config`, `/cache/entries`, `/cache/adaptive/*`, `/cache/warm`, `/cache/preload` |

---

## Related Guides

- [Protocols & APIs](protocols-and-apis.md) — OpenAI, Anthropic, Gemini, MCP, and Realtime endpoints
- [Providers & KeyPool](providers.md) — Native providers, presets, `KeyPool`, and origin-bound ZDR
- [Routing & Reliability](routing-and-reliability.md) — Circuit breakers, hedging, `provider` preferences, and `@batch`
- [Configuration & Deployment](configuration.md) — Full `config.yaml`, env vars, persistence, and Docker stack
- [SDKs & Development](sdks-and-development.md) — Official Go, Python, and JS/TS SDKs
