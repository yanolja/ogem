[← Back to README](../README.md)

# Security & Operations

Every security, guardrail, multi-tenancy, caching, and observability capability in Ogem is built directly into the single Apache 2.0 binary—never gated behind an enterprise paywall.

---

## 1. Fail-Closed Zero-Trust Perimeter

### Authentication Gate (`auth.Gate`)

- **Fail-Closed Default**: Ogem refuses to serve unauthenticated traffic unless `ALLOW_UNAUTHENTICATED=true` (`allow_unauthenticated: true`) is explicitly set for local development.
- **Constant-Time Verification**: Master keys (`OPEN_GEMINI_API_KEY` / `MASTER_API_KEY`) and virtual keys are verified using `crypto/subtle` constant-time comparison.
- **Least-Privilege Evaluation**: Virtual keys are evaluated **before** master keys so scoped tenant credentials always take precedence over administrative privileges.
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

- **Explicit Data-Plane CORS**: Empty by default (cross-origin browser calls rejected). Set `CORS_ALLOWED_ORIGINS` (`allowed_origins`) to permit explicit origins on data-plane routes only.
- **Zero Control-Plane CORS**: Administrative routes (`/admin*`, `/v1/keys*`, `/v1/routing/*`, `/tenants*`, `/cache/*`) never attach CORS headers and require master-key authorization.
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

- **Socket-Level SSRF Dial-Control**: `image.Policy`, `mcp.Client`, and `guardrails.WebhookGuardrail` validate resolved IP addresses at socket connect time, blocking private, loopback, link-local, and cloud metadata ranges (DNS-rebinding resistant). Multimodal image downloads also enforce `IMAGE_TIMEOUT` (`30s`), `IMAGE_CACHE_TTL` (`1h`), and a `20 MiB` per-image cap.
- **Shared Per-Request `image.Budget`**: Enforces cumulative multimodal bounds (default `16` images and `40 MiB` total bytes per request) atomically across data URLs, cache hits, and fresh downloads across Claude, Vertex Claude, AI Studio, and Vertex AI adapters.
- **Cross-Origin Redirect Rejection**: All authenticated provider HTTP clients (`provider.RejectCrossOriginRedirects`), MCP clients, and guardrail webhooks cap redirects at 5 same-origin hops and reject any scheme, host, or effective-port change so API keys and POST bodies cannot leak via 307/308 redirects.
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

## 6. Observability, Operational Probes, Hot-Reload & Shutdown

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
| `/tenants`, `/tenants/*` | `ENABLE_TENANCY_API=true` | Full tenant CRUD, `/activate`, `/suspend`, `/usage`, `/limits`, `/settings`, `/security`, `/subscription`, `/access-check`, `PATCH /metadata`, `DELETE /metadata/{key}`, `/analytics` |
| `/cache/*` | `ENABLE_CACHE_API=true` | `/cache/stats`, `/cache/clear`, `/cache/config`, `/cache/entries`, `/cache/adaptive/*`, `/cache/warm`, `/cache/preload` |

---

## Related Guides

- [Protocols & APIs](protocols-and-apis.md) — OpenAI, Anthropic, Gemini, MCP, and Realtime endpoints
- [Providers & KeyPool](providers.md) — Native providers, presets, `KeyPool`, and origin-bound ZDR
- [Routing & Reliability](routing-and-reliability.md) — Circuit breakers, hedging, `provider` preferences, and `@batch`
- [Configuration & Deployment](configuration.md) — Full `config.yaml`, env vars, persistence, and Docker stack
- [SDKs & Development](sdks-and-development.md) — Official Go, Python, and JS/TS SDKs
