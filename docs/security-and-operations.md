[← Back to README](../README.md)

# Security & Operations

Every security, guardrail, multi-tenancy, caching, and observability capability in Ogem is built directly into the single Apache 2.0 binary, never gated behind an enterprise paywall.

---

## 1. Fail-Closed Zero-Trust Perimeter

### Authentication Gate (`auth.Gate`)

- **Fail-Closed Default**: Ogem refuses to serve unauthenticated traffic unless `ALLOW_UNAUTHENTICATED=true` (`allow_unauthenticated: true`) is explicitly set for local development.
- **Data-Plane Credential Precedence**: Evaluates `Authorization: Bearer <key>` → `x-api-key` → `x-litellm-api-key` → **`API-KEY`** (as API gateways that inject a service key send it) strictly in order when preceding headers are omitted.
- **Constant-Time Verification**: Master keys (`OPEN_GEMINI_API_KEY` / `MASTER_API_KEY`) and virtual keys are verified using `crypto/subtle` constant-time comparison.
- **Least-Privilege Evaluation**: Virtual keys are evaluated **before** master keys so scoped tenant credentials always take precedence over administrative privileges.
- **Non-Root Container Hardening**: Official [`../Dockerfile`](../Dockerfile) executes as explicit numeric **`USER 10001`** (`ogem`), passing Kubernetes `runAsNonRoot: true` and GCP Cloud Run admission policies without overrides.
- **Granular RBAC, OIDC SSO, Server-Side Sessions & External JWT**:
  - **5 RBAC Roles & 15 Permissions (`auth/rbac.go`)**: Enforces fine-grained least-privilege authorization across all `/admin/api/*` and `/v1/keys*` routes:
    - `platform_admin` (and Master API key): full platform control (all 15 permissions, including `orgs:write`, `config:reload`, `oauth:manage`).
    - `org_admin`: manages keys, teams, users, spend, audit, providers, diagnostics, and inference within org scope (`keys:read/write`, `orgs:read`, `teams:read/write`, `users:read/write`, `spend:read`, `audit:read`, `providers:read`, `diagnostics:read`, `inference:execute`).
    - `team_admin`: manages keys and views teams/users/spend/providers (`keys:read/write`, `teams:read`, `users:read`, `spend:read`, `providers:read`, `inference:execute`).
    - `viewer` *(least-privilege default for unmapped OIDC users)*: read-only access (`keys:read`, `orgs:read`, `teams:read`, `users:read`, `spend:read`, `providers:read`, `diagnostics:read`).
    - `service_account` *(default for virtual keys)*: data-plane inference and provider discovery only (`inference:execute`, `providers:read`).
  - **OIDC Authorization Code + PKCE S256 SSO (`oidc`)**: Verifies RS256 JWKS ID tokens, enforces `allowed_orgs` / `allowed_domains`, maps IdP groups to roles via `group_role_mapping` (highest matching role wins) and `admin_emails` (`platform_admin`), signs HttpOnly cookies with `OGEM_SESSION_SECRET`, and enforces strict same-origin / `Sec-Fetch-Site` CSRF validation on all cookie-authenticated mutations.
  - **SAML 2.0 Service Provider (`saml`)**: Pure-Go stdlib SAML 2.0 SP serving `/auth/saml/metadata`, `/auth/saml/login` (HTTP-Redirect AuthnRequest with open-redirect-safe `relay_state`), and `/auth/saml/acs` (HTTP-POST). Performs strict **exclusive canonicalization (exc-c14n) XMLDSig** verification (RSA/ECDSA SHA-256/384/512) against configured `idp_cert_pem` with **XML Signature Wrapping (XSW)**, XXE, and bounded **assertion replay-cache** defenses. Maps attributes (`attr_email`, `attr_name`, `attr_groups`, `attr_org`) to `group_role_mapping` / `admin_emails`, upserts SQL users, creates `SessionManager` sessions, and issues signed HttpOnly `ogem_session` cookies. Advertises `saml_enabled` / `saml_provider_name` via `GET /auth/config` to enable the SAML SSO button on the React 19 `LoginGate`.
  - **SCIM v2 Directory Provisioning (`scim`)**: RFC 7643/7644 provisioning server at `/scim/v2/{ServiceProviderConfig,ResourceTypes,Schemas,Users,Groups}` authenticating constant-time static (`OGEM_SCIM_TOKEN`) and SQL-managed (`/admin/api/scim/tokens`) Bearer tokens with optional `default_org_id` and `allowed_domains` scoping. Maps SCIM `Groups` to `store.Team` (with optional `allow_group_role_sync` / `group_role_mapping`). Deactivating (`active: false`) or deleting a SCIM user **automatically revokes all active server-side sessions and blocks/invalidates their virtual keys**, emitting structured audit events.
  - **Server-Side `SessionManager` (`security.session_management`)**: Tracks active sessions with idle `inactivity_timeout`, absolute `max_age`, `max_concurrent_sessions`, and optional IP/User-Agent binding (`token_config.validate_ip`, `validate_user_agent`). Enables **instant logout revocation** on `/auth/logout`, **SCIM deprovisioning revocation**, and **admin force-revocation** of all sessions for a user (including linked `sso_sub`) via `DELETE /admin/api/users/{id}/sessions`.
  - **External JWT Bearer Auth (`jwt`)**: Validates HS256 or RS256 bearer tokens (`secret_key`, `public_key` PEM string/path, `issuer`, `audience`) with pluggable `UserRoleResolver` mapping.

### Durable SQL Control-Plane Persistence (`database`) & Multi-Replica Virtual Keys

- **Embedded SQLite (Pure-Go `CGO_ENABLED=0`, WAL)**: Set `database.driver: sqlite` & `database.dsn: ./data/ogem.db` (or `OGEM_DATABASE_DRIVER=sqlite` / `OGEM_DATABASE_DSN`). Uses `modernc.org/sqlite` with `WAL`, `busy_timeout(5000)`, `foreign_keys(ON)`, and `synchronous(NORMAL)`, pairing a **single pinned writer pool** (eliminating `SQLITE_BUSY` contention) with a **concurrent read-only pool** (`max(4, NumCPU)`).
- **PostgreSQL (`pgx/v5`)**: Set `database.driver: postgres` & `database.dsn: postgres://...` with configurable `max_open_conns` (default `25`) and `max_idle_conns` (default `5`).
- **Control-Plane Hierarchy & Batched `SpendLogs`**: Persists `Organizations → Teams → Users → Virtual Keys` (with grace-period rotation, block/unblock, and budget resets), records inference telemetry in single-transaction batched `SpendLogs` (`ApplySpendBatch`, 1 WAL commit per batch on SQLite updating org/team/user spend deltas atomically), and persists tamper-evident SHA-256 hash-chained `AuditLogs`.
- **Single-Node JSON (`KEY_STORE_PATH`) & Multi-Replica HA (`ValkeyKeyManager`)**: When SQL is not enabled, virtual keys persist atomically to disk via `KEY_STORE_PATH`, or share authoritative storage across replicas via `VALKEY_ENDPOINT` with deletion tombstones and atomic `QuotaReserver` pre-call reservation + post-call settlement.

### Cloud & External Secret Managers (`secrets/` & `secret_manager`)

Eliminate plaintext credentials in YAML or environment files by resolving secrets at startup from 5 SSRF-hardened secret manager backends (all supporting TTL caching via `cache_ttl`, optional `read_only: true`, and `allow_private_networks: false` by default):

| Provider | Config Value | Authentication & Capabilities |
|---|---|---|
| **HashiCorp Vault** | `vault` (aliases `hashicorp`, `hashicorp_vault`) | KV v1 & KV v2 (`kv_version: 1\|2`, default `2`), custom `mount` (default `secret`), `namespace`, `key_field` (default `value`), static `VAULT_TOKEN`, or **AppRole** (`role_id`/`secret_id`, `approle_mount`). |
| **AWS Secrets Manager** | `aws` (aliases `aws_secrets_manager`, `secretsmanager`) | Native **AWS SigV4** signing with default AWS SDK credential chain or static credentials, optional `endpoint` and `force_delete_without_recovery`. |
| **GCP Secret Manager** | `gcp` (aliases `gcp_secret_manager`, `google`) | Google Application Default Credentials (**ADC**) or static `bearer_token` against `secretmanager.googleapis.com` (`project_id` / `GCP_SECRET_PROJECT` / `GOOGLE_CLOUD_PROJECT`). |
| **Azure Key Vault** | `azure` (aliases `azure_key_vault`, `keyvault`) | Entra ID OAuth2 client credentials (`tenant_id`, `client_id`, `client_secret`), **IMDS Managed Identity**, or static `bearer_token` (`vault_url` or `vault_name`, `api_version` default `7.4`). |
| **CyberArk Conjur** | `conjur` (aliases `cyberark`, `cyberark_conjur`) | REST API token exchange (`appliance_url`, `account`, `login`, `api_key`, `token_ttl`). |

- **Startup Secret Resolution (`secret://...` & `${secret:...}`)**: `config.ResolveConfigSecrets` resolves `secret://<name>` and `${secret:<name>}` references across provider API keys, `provider_credentials`, OIDC/SAML/SCIM secrets, database DSN, encryption keys, JWT keys, MCP server tokens/headers, A2A adapter credentials, guardrail policy configs, monitoring sink keys, cloud passthrough credentials, and video/OCR/search API keys.
- **Virtual Key Secret Store Mirroring (`store_virtual_keys: true`)**: Automatically mirrors newly created, rotated, and deleted virtual keys to the configured secret manager under `prefix` (default `ogem/virtual-keys/`).
- **Status Inspection**: Query active secret manager posture via RBAC-protected **`GET /admin/api/secrets/status`** (`keys:read`).

### Encryption at Rest & KMS Envelope Encryption (`encryption`)

Protect sensitive persisted fields (such as virtual-key metadata and encrypted store payloads) at rest without hardcoded secrets:

- **Direct AES-256-GCM Field Encryption (`enc:v1:`)**: Uses `security.FieldEncryptor` with random 96-bit nonces and authenticated encryption. Loads a 32-byte key (base64 or 64-char hex) strictly from `OGEM_ENCRYPTION_KEY` (or custom `encryption.key_env_var`).
- **KMS Envelope Encryption (`kms:v1:`)**: Wraps per-record Data Encryption Keys (DEKs) via a Key Encryption Key (KEK) using `encryption.kms`:
  - **`local` (`LocalEnvelopeKMS`)**: Local AES-256-GCM KEK loaded from `OGEM_KMS_KEY` (or `kms.credentials.key_env_var`).
  - **`vault` (`VaultTransitKMS`)**: HashiCorp Vault Transit secrets engine (`/v1/{mount}/encrypt/{key_id}` & `/decrypt/{key_id}`, default mount `transit`), authenticating via `VAULT_TOKEN` with optional Vault `namespace` and SSRF-safe transport (`allow_private_networks: false` default).
  - **`http` / `aws` / `gcp` / `azure` (`HTTPKMS`)**: SSRF-hardened HTTP KMS bridge adapters for cloud KMS proxies.

### Multi-Tenancy & Scoped Isolation (`tenancy/`, `files/`)

- **Admission & Lifecycle**: `AdmitRequest` enforces active tenant status (blocking suspended tenants immediately) and checks hourly, daily, and monthly request, token, and USD cost quotas before upstream dispatch; `RecordInferenceUsage` settles actual consumption.
- **Metadata & Snapshots**: Tenant reads return deep-copied snapshots, with atomic `PATCH /tenants/{tenant_id}/metadata` and `DELETE /tenants/{tenant_id}/metadata/{key}` mutations.
- **Scoped Data Resources**: `files.Scope` isolates `/v1/files`, `/v1/fine_tuning/jobs`, `/v1/batches`, `/v1/responses/{id}`, and `/v1/generation?id=...` strictly by caller tenant.

### CORS & HTTP Security Headers

- **Explicit Data-Plane CORS**: Empty by default (cross-origin browser calls rejected). Set `CORS_ALLOWED_ORIGINS` (`allowed_origins`) to permit explicit origins on data-plane routes only (including `API-KEY`, `X-Ogem-Tags`, `x-litellm-tags`, `X-Session-ID`, `X-Ogem-Session-ID`, `X-Ogem-Caller-ID`, `X-Ogem-Usage-Metadata`, and any `cors_extra_headers` / `caller_id_headers`).
- **Zero Control-Plane CORS**: Administrative routes (`/admin*`, `/v1/keys*`, `/v1/oauth-pool*`, `/v1/routing/*`, `/v1/alerts/*`, `/tenants*`, `/cache/*`) never attach CORS headers and enforce RBAC/master-key authorization (with CSRF checks on OIDC cookie mutations).
- **Defense-in-Depth Headers**: Every response sets `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and `Cache-Control: no-store`.

---

## 2. Pluggable Enterprise Guardrails & Policy Router

`guardrails.Pipeline` and the hierarchical **`guardrails.PolicyRouter`** (`global -> org -> team -> key`) evaluate LLM requests, responses, streams, and MCP/A2A tool calls and default to **fail-closed** (`failure_mode: closed`). Policies can be declared statically in YAML (`guardrails` & `guardrail_policies`) or managed dynamically at runtime via **`GET`/`POST /admin/api/guardrails`** and **`DELETE /admin/api/guardrails/{id}`** (persisted in SQL storage with live reload and automatic cache `policy_version` invalidation).

### Built-In & Turnkey External Guardrail Adapters (`guardrails/`)

| Kind / Guardrail | Phases | Behavior |
|---|---|---|
| **`prompt_injection`** (`PromptInjectionGuardrail`) | `PreCall` | Deterministic prompt-injection detection and scoring (`block_prompt_injection: true`). |
| **`topic_keyword`** (`TopicKeywordGuardrail`) | `PreCall`, `PostCall`, `Stream` | Blocks (`action: block`) or masks (`action: mask`) configured keywords and regex patterns. |
| **`max_content_length`** (`MaxContentLengthGuardrail`) | `PreCall` / `PostCall` | Enforces character limits on prompts (`max_input_chars`) and outputs (`max_output_chars`). |
| **`webhook`** (`WebhookGuardrail`) | `PreCall`, `PostCall`, `Stream` | Calls an external HTTP policy engine or LLM-judge (`webhook_url`, `webhook_headers`, `webhook_timeout` default `5s`) with SSRF dial-control and redacted headers. |
| **`ContentFilter` (Unified)** | `PreCall`, `PostCall` | `content_filter` (or `security.content_filtering`) executes inside the guardrails pipeline for built-in lists, custom regex `custom_rules` (`block` \| `redact` \| `log`), and optional OpenAI-compatible `moderation_api`. |
| **`presidio`** (`PresidioGuardrail`) | `PreCall`, `PostCall`, `Stream` | Turnkey **Microsoft Presidio** Analyzer (`/analyze`) & Anonymizer (`/anonymize`) PII detection and masking/blocking with deterministic local span-masking fallback (`analyzer_url`, `anonymizer_url`, `language`, `entities`, `score_threshold`, `action`). |
| **`lakera`** (`LakeraGuardrail`, alias `lakera_guard`) | `PreCall`, `PostCall`, `Stream` | Turnkey **Lakera Guard v2** (`/v2/guard`) prompt injection, jailbreak, and safety screening with detector breakdown inspection (`api_key`, `project_id`, `endpoint`). |
| **`azure_content_safety`** (`AzureContentSafetyGuardrail`, alias `azure`) | `PreCall`, `PostCall`, `Stream` | Turnkey **Azure AI Content Safety** Text Analyze (`/contentsafety/text:analyze`) and **Prompt Shields** (`/contentsafety/text:shieldPrompt`) with configurable `severity_threshold` (0..6) and per-category thresholds (`Hate`, `SelfHarm`, `Sexual`, `Violence`). |
| **`openai_moderation`** (`OpenAIModerationGuardrail`, alias `openai`) | `PreCall`, `PostCall`, `Stream` | Turnkey **OpenAI Moderation** (`/v1/moderations`, default `omni-moderation-latest`) with global `score_threshold` and per-category `category_thresholds`. |
| **`bedrock_guardrail`** (`BedrockGuardrail`, aliases `bedrock`, `aws_bedrock`) | `PreCall`, `PostCall`, `Stream` | Turnkey **AWS Bedrock Guardrails** (`ApplyGuardrail`) signed with real **AWS SigV4** (`guardrail_id`, `guardrail_version`, `region`, `prefer_anonymized`). |

### Execution Modes (`guardrail_policies[].mode`)

| Mode | Behavior |
|---|---|
| **`pre_call`** | Evaluates prompts synchronously before dispatching to the upstream provider (supports `block`, `mask`, and `flag`). |
| **`during_call`** | Executes guardrails **in parallel** with the upstream provider call (`EvaluateDuringCall`). If blocked/flagged first, immediately cancels the upstream context to save latency and tokens; if upstream finishes first, holds the response until evaluation completes. |
| **`post_call`** | Evaluates completed model responses synchronously before returning to the caller. |
| **`logging_only`** | **Shadow mode** (`ShadowGuardrail`): executes the underlying guardrail, logs and records audit events (`guardrail_shadow`) + atomic counters (`WouldBlock`, `WouldMask`, `WouldFlag`), and always allows live traffic through. |
| **`pre_mcp_call`** | Evaluates MCP tool call arguments before invoking upstream MCP servers. |
| **`post_mcp_call`** | Evaluates MCP tool outputs before returning results to the caller. |

> **A2A Agent Governance & Emergency Kill-Switch**: A2A agents (`a2a/`) enforce fail-closed `allowed_orgs`/`allowed_teams`/`allowed_keys` RBAC, forward verified `X-A2A-{User,Org,Team,Key}-ID` identity headers, evaluate pre/post guardrails on agent messages, and support a 1-click **emergency kill-switch** (`POST /v1/agents/{id}/kill` or `/admin/api/agents/{id}/kill`) that immediately halts invocations with **HTTP `423 Locked`** (`agent_killed`) until `/resume` is called.

> **Provider-Native Moderation (`/v1/moderations`)**: In addition to OpenAI, Azure OpenAI, and Mistral, Ogem natively supports **AWS Bedrock `ApplyGuardrail`** (configured via `BEDROCK_GUARDRAIL_ID` / `BEDROCK_GUARDRAIL_VERSION` or per-request `model: "guardrail:<id>:<version>"`) and **HuggingFace `ModerateContent`**.

---

## 3. Sync & Streaming SSE PII Redaction

- **Sync Masking (`ENABLE_PII_MASKING=true`)**: Redacts PII in prompts and responses across both `part.Text` and `part.Content.TextContent`.
- **Per-Choice Streaming SSE PII Redaction (`ENABLE_STREAM_PII_REDACTION=true`)**: Instantiates an independent `StreamPIIRedactor` per response choice using a bounded lookahead buffer (default `64` bytes lookahead, max `128` bytes holdback) so sensitive values split across SSE token chunks are masked before reaching the client.
- **Guardrail-Checked Lookahead Flush**: Streaming chunks pass through both per-choice PII redaction and a streaming guardrail overlap window (`128` bytes) prior to flushing downstream, preventing split-chunk guardrail bypasses.

---

## 4. Network, Multimodal, Timeout, Body-Size & Rate-Limit Hardening

- **Unified `utils/safenet` Socket-Level SSRF Protection**: Every outbound subsystem shares `utils/safenet` URL validation and socket-level `DialControl`, including multimodal `image.Policy`, `mcp.Client` + MCP OAuth upstream token endpoints, `a2a.Gateway` bridges, `secrets/` providers (Vault/AWS/GCP/Azure/Conjur), `guardrails` adapters (`webhook`, `presidio`, `lakera`, `azure_content_safety`, `openai_moderation`, `bedrock_guardrail`), `ContentFilter` moderation API, `billing.CallbackDispatcher`, `alerting.Monitor` (webhooks & balance checks), `passthrough_routes` + native cloud passthroughs (`bedrock`, `vertex`, `live_ws`), `enterpriseapi` (`videos`, `ocr`, `search`), `remote_pricing`, `security.KMSProvider` (Vault/HTTP KMS), `monitoring` exporters (Langfuse/ClickHouse/S3/GCS/FOCUS/WebhookFanout/Braintrust/Helicone/PostHog/Arize Phoenix), `audit_log` destinations (webhook/Elasticsearch), and **Realtime & Responses WebSockets** (`realtime_allow_private_networks` / `OGEM_REALTIME_ALLOW_PRIVATE_NETWORKS`, default `false`). It blocks loopback, private RFC 1918/4193, link-local, cloud IMDS (`169.254.169.254`), CGNAT (`100.64.0.0/10`), multicast, and NAT64/reserved ranges at connect time (DNS-rebinding resistant) unless `allow_private_networks: true` is explicitly set. Multimodal image downloads also enforce `IMAGE_TIMEOUT` (`30s`), `IMAGE_CACHE_TTL` (`1h`), and a `20 MiB` per-image cap.
- **Shared Per-Request `image.Budget`**: Enforces cumulative multimodal bounds (default `16` images and `40 MiB` total bytes per request) atomically across data URLs, cache hits, and fresh downloads across Claude, Vertex Claude, AI Studio, and Vertex AI adapters.
- **Pass-Through Credential Isolation**: Config-defined `passthrough_routes` strip inbound caller credentials (`Authorization`, `x-api-key`, `x-litellm-api-key`, `API-KEY`, `Cookie`) and RFC 9110 hop-by-hop headers before injecting `api_key_env` secrets upstream, preventing client token leakage.
- **Cross-Origin Redirect Rejection**: All authenticated provider HTTP clients (`provider.RejectCrossOriginRedirects`), MCP clients, guardrail/billing/alert webhooks, and pass-through routes cap redirects and reject any scheme, host, or effective-port change so API keys and POST bodies cannot leak via 307/308 redirects.
- **Ingress & Streaming Timeouts**:
  - HTTP server: `ReadHeaderTimeout: 10s`, `IdleTimeout: 120s`, `MaxHeaderBytes: 1 MiB`.
  - Body-phase ingress read deadline: `30s` via `http.ResponseController`, cleared cleanly once decoded (and cleared before SSE/WebSocket transitions so long-lived streams are never killed by ingress timeouts).
  - Upstream SSE stream idle deadline: `90s` (`DefaultStreamIdleTimeout`, failing closed with `ErrStreamIdleTimeout`), plus premature-EOF truncation detection (`ErrStreamTruncated`) when an upstream stream ends without `[DONE]` or a `finish_reason`.
  - Per-request upstream timeout: `REQUEST_TIMEOUT` (default `120s`).
- **Bounded HTTP Body Tiers**:
  - `64 KiB`: Control-plane JSON (`/v1/keys`, `/v1/routing/config`)
  - `1 MiB`: Estimation, fine-tuning, and batch JSON (`/v1/cost/estimate`, `/v1/fine_tuning/jobs`, `/v1/batches`)
  - `32 MiB`: Inference JSON & multipart uploads (`/v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1beta/*`, `/v1/files`, `/v1/images/*`, `/v1/audio/*`)
  - (`2 MiB` inbound / `8 MiB` upstream for MCP; `10 MiB` cap for remote `CONFIG_SOURCE`)
- **Rule-Scoped Rate Limiting**: `security.AdvancedRateLimiter` preserves `LimitScope` in counter keys with normalized endpoint route templates (collapsing dynamic resource IDs to `:id`) and applies limits in strict specificity order: **virtual key → tenant → model/provider → global**.

---

## 5. Policy-Versioned Valkey/Redis Semantic, Stream Replay & Embeddings Cache

Enable response caching with `ENABLE_CACHE=true` (`CACHE_TTL`, default `5m`) or the full `cache:` YAML block, backed by `memory`, real `valkey-go` (`redis`), or `multi_tier` (L1 memory + L2 Valkey):

- **Strategies**: `exact`, `semantic`, `token`, `hybrid`, and `adaptive`, with gzip payload compression, configurable `key_prefix` (default `ogem:cache:`), optional `tls: true`, and cache warming.
- **Real Valkey/Redis Semantic Cache (`semantic_config`)**: Computes embeddings via Ogem's configured embedding providers (`cache.Embedder`), evaluates vector similarity (`cosine`, `euclidean`, `dot_product`, bounded by `max_candidates` default `1024`), and falls back safely to exact matching if no embedder is configured.
- **SSE Stream Replay Cache (`SetStream` / `GetStream`)**: Caches ordered SSE chunk sequences (`CachedStreamEntry`) per tenant and canonical request key so repeated streaming prompts replay deterministically as SSE streams with near-zero latency.
- **Embeddings & Dense Vector Cache (`cache/embeddings_cache.go`)**: Caches `/v1/embeddings` responses (`CachedEmbeddingEntry`) and dense float32 vectors (`CachedVectorEntry`, `semantic_config.cache_embeddings: true`) keyed by tenant, policy version, model, inputs, encoding format, and dimensions.
- **Unconditional Tenant Isolation & Policy Versioning**: Every exact, semantic, token, stream, and embedding cache lookup is strictly partitioned by tenant identity and an automatic `policy_version` hash covering guardrails and content filters, so updating guardrails or reloading policy config immediately prevents serving stale responses cached under looser rules.

---

## 6. Async Post-Response Usage/Cost Webhook Callback (`usage_callback`)

`billing.CallbackDispatcher` asynchronously reports completed inference, pass-through, and Vertex AI batch costs to an external billing collector without blocking client responses, following the upstream-callback contract of API gateways that bill after the response:

- **Configuration & Env Vars**: Enable via `usage_callback` in [`config.yaml`](configuration.md#1-annotated-configyaml-reference) or environment variables `OGEM_USAGE_CALLBACK_URL` and `OGEM_USAGE_CALLBACK_API_KEY`. Secrets are never serialized in YAML and are masked by `Config.Redacted()`.
- **Wire Contract**:
  - Sends `POST` with `Content-Type: application/json` and `x-internal-api-key` (configurable via `api_key_header`).
  - Parses the inbound `X-Ogem-Usage-Metadata` JSON object (configurable via `metadata_header`, comma separated, bounded to `16 KiB`) and merges its top-level fields into the payload while stripping reserved billing keys (`cost`, `upstreamCost`, `attributes`) so untrusted headers cannot spoof billing. Set `require_metadata: true` to skip dispatch when the header is absent.
  - Emits `cost` (sell cost USD) and optional `upstreamCost` (automatically emitted alongside `cost = upstreamCost * margin_multiplier` when `margin_multiplier != 1.0`, or whenever upstream cost is supplied separately).
  - Emits bounded, sanitized `attributes` (max `10` entries, keys matching `^[a-z0-9_-]{1,32}$`, string values ≤ `128` runes; defensively drops sensitive keys such as `prompt`, `response`, `messages`, `content`, `api_key`, `authorization`, `secret`, `email`, `phone`, `ssn`, `pii`).
- **Delivery & Retry Guarantees**: Runs over a bounded non-blocking worker pool (default `max_queue_size: 2048`, `workers: 4`, per-attempt `timeout: 10s`) with **5× exponential backoff retry (`1s, 2s, 4s, 8s, 16s`) strictly on HTTP `5xx` and transient transport/timeout errors**, never retrying `4xx` responses (including `429`). Pending callbacks drain cleanly during graceful shutdown.

---

## 7. Proactive Operational Alerting (`alerting`)

`alerting.Monitor` detects upstream provider incidents in real time and delivers Slack Block Kit (`webhook_format: "slack"`, default) or structured JSON (`webhook_format: "json"`) notifications via `OGEM_ALERT_WEBHOOK_URL` / `SLACK_WEBHOOK_URL` or the `alerting` YAML block:

| Detector | Config Key | Default | Trigger & Behavior |
|---|---|---|---|
| **Multi-Caller 4xx Bursts** | `burst_4xx` | Enabled (`window: 5m`, `min_distinct_callers: 3`) | Fires `passthrough_4xx_burst` when ≥ `min_distinct_callers` distinct callers (resolved from `caller_id_headers` → virtual key ID → client IP) receive upstream 4xx errors on the same route/provider, filtering out single-caller bugs. |
| **Credit/Quota Exhaustion** | `credit_exhaustion` | Enabled (`true`) | Fires `critical` `credit_exhaustion` on upstream HTTP `402` or billing exhaustion messages (`insufficient_quota`, `credit balance is too low`, `out of credits`, `billing hard limit`, `exceeded your current quota`, `payment required`, `insufficient_balance`, `insufficient credits`). |
| **Failure & Latency Episodes** | `failure_episode` | Disabled (`window: 5m`, `min_requests: 10`, `failure_rate_threshold: 0.25`) | Fires `failure_episode` on rolling 5xx/transport error spikes and `latency_regression` when P95 exceeds `p95_latency_threshold`; automatically emits `episode_recovered` (`info`) when the episode heals. |
| **Provider Balance Checks** | `balance_checks[]` | None (`interval: 15m`) | Periodically polls upstream credit endpoints (supporting OpenRouter `data.limit_remaining` / `limit - usage` / `total_credits - total_usage` and `remaining_usd` / `balance` / `balance_usd`) and fires `balance_low` when remaining USD falls below `min_balance_usd`. |

- **Cross-Pod Deduplication**: Suppresses duplicate alerts per key for `quiet_period` (default `15m`) across replicas using Valkey/Redis (`ogem:alert:quiet:<hash>`) with a fast local in-memory cache and automatic in-memory fallback.
- **Secret Scrubbing & Inspection API**: Error snippets attached to alerts are truncated and scrubbed of Bearer/API tokens. Inspect recent alerts (up to 50 newest-first), active episodes, and delivery counters (`fired`, `suppressed`, `webhook_errors`) via master-key protected **`GET /v1/alerts/status`**.

---

## 8. Tamper-Evident Audit Logs, Diagnostics Wire Spool, Remote Pricing & OAuth Pool

### Tamper-Evident Audit Logging (`audit_log` / `security.audit_logging`)

`security.AuditLogger` streams structured audit events asynchronously (`buffer_size`, `flush_interval`, `min_severity`) to durable SQL and external SIEM sinks:

- **SQL Hash-Chained Audit Log (`audit_logs`)**: When `database` is configured, every control-plane and security audit entry is appended atomically with a deterministic **SHA-256 `entry_hash`** chained to the previous row's hash (`prev_hash`, starting from the 64-zero genesis hash, serialized across Postgres replicas with an advisory lock). Verify the entire chain at any time via **`GET /admin/api/audit/verify`** and query entries via **`GET /admin/api/audit/logs`**.
- **External SIEM Destinations (`destinations[]`)**:
  - `file`: append-only NDJSON (`format: json`) or **OCSF** (`format: ocsf`) log files (`log_file`).
  - `webhook`: SSRF-hardened HTTP POST (`json` or `ocsf`) with configurable headers, timeout, and retries.
  - `syslog`: RFC 5424 structured syslog over TCP or UDP.
  - `elasticsearch` (aliases `es`, `opensearch`): SSRF-hardened Elasticsearch/OpenSearch indexing (`format: json` or `ocsf`, configurable `options.index`, API key or basic auth).

### Deferred Error-Only Diagnostics Wire Spool (`diagnostics`)

Capture sanitized request/response wire payloads for failed calls without impacting healthy requests or leaking credentials:

- **Error-Only Default (`capture_all: false`)**: Records only requests with `status_code >= 400` or transport errors (set `capture_all: true` temporarily when debugging healthy traffic).
- **Redacted Atomic `0600` Disk Storage**: Strips secrets/auth headers automatically before persisting atomic `0600` JSON captures under `diagnostics.dir` (`0700`), bounded by `max_entries` (default `500`), `max_body_bytes` (default `256 KiB`), `max_disk_bytes` (default `100 MiB`), and `retention` (default `24h`).
- **Control-Plane Access**: List summaries (`GET /admin/api/diagnostics/spool?limit=50&status=500`), inspect full redacted wire capture (`GET /admin/api/diagnostics/spool/{request_id}`), or delete/clear captures (`DELETE /admin/api/diagnostics/spool[/{request_id}]`).

### Scheduled SSRF-Safe Remote Pricing Sync (`remote_pricing`)

Keep Ogem's cost accounting and context-window catalog automatically synchronized with the upstream LiteLLM JSON pricing catalog (or any custom HTTPS URL):

- **Conditional GET & Anti-Shrinkage Validation**: Sends `If-None-Match` (`ETag`) / `If-Modified-Since` on `interval` (default `6h`) over an SSRF-hardened `utils/safenet` client (`allow_private_networks: false` default). Rejects corrupted or truncated feeds using `min_models` and `max_shrink_ratio` (default `0.50`, blocking >50% model drops), persists an atomic disk snapshot (`cache_path`), and swaps the live catalog lock-free.
- **Control-Plane Access**: Inspect sync state via `GET /admin/api/pricing/status` and trigger immediate refresh via `POST /admin/api/pricing/sync`.

### Opt-In Consumer OAuth Pool (`oauth_pool`)

> **Strictly opt-in (`oauth_pool.enabled: false` by default).** When disabled, no OAuth pool files are created, no refresh goroutines run, and `/admin/api/oauth-pool/*` returns `enabled: false`. Ensure usage complies with each provider's applicable Terms of Service.

For personal or authorized multi-account developer gateways, Ogem supports pooling consumer OAuth credentials for `claude`, `codex`, `copilot`, and `gemini` (exposed as `oauth-claude`, `oauth-codex`, `oauth-copilot`, `oauth-gemini` endpoints):

- **Encrypted Token Store (`accounts.enc`)**: Stores tokens exclusively inside **AES-256-GCM ciphertext** using HKDF-SHA256 key derivation (`OGEM_OAUTH_POOL_ENCRYPTION_KEY` or an auto-generated `0600` `.key` file inside `store_dir`, default `~/.ogem/oauthpool`). Raw tokens are tagged `json:"-"` on public structs and never exposed in API responses or logs.
- **Crash-Safe Refresh Journal (`journal.json`)**: Records in-flight rotations of single-use refresh tokens using only truncated SHA-256 token fingerprints (never raw secrets) so startup recovery cleanly detects committed vs. interrupted refreshes without losing credentials.
- **Min-Heap Proactive Refresh & CLI/API Management**: A background min-heap scheduler refreshes accounts `refresh_ahead` (default `10m`) before expiry with exponential backoff (`min_refresh_backoff` `5s` → `max_refresh_backoff` `15m`). Authenticate accounts via `ogem login <claude|codex|copilot|gemini>` (PKCE S256 or RFC 8628 Device Code flow, `--list`, `--status`, `--remove`) or manage them via `oauth:manage`-guarded `/admin/api/oauth-pool/*` endpoints.

---

## 9. Observability, Exporters, Operational Probes, Auto-Reload & Shutdown

### Enterprise Monitoring & Batched Async Telemetry Exporters (`monitoring`)

Configure `monitoring:` in `config.yaml` (or env vars for OTel/Prometheus) to stream metrics, traces, and spend telemetry without blocking the inference hot path:

- **Prometheus (`/metrics`)**: Request totals, latency histograms, token counters, USD cost totals, error counters, cache hits, provider latency, active connections, and queue depth. `PROMETHEUS_INCLUDE_USER_LABEL` defaults to `false` (`user_id="aggregate"`), dynamic resource IDs collapse to `:id`, and label cardinality defaults to `256` (overflowing to `_other`).
- **OpenTelemetry (`opentelemetry` / `ENABLE_OTEL_TRACING=true`)**: Emits `gen_ai.*` distributed spans via OTLP (`OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME`, `OTEL_INSECURE`).
- **Datadog (`monitoring.datadog`) & Custom Endpoints (`monitoring.custom_endpoint`)**: Pushes metrics to Datadog (`site`, `service`, `env`, `tags`) or custom `json`/`influxdb`/`statsd` endpoints.
- **Non-Blocking Batched Exporters (`monitoring/exporters.go` & `monitoring/enterprise_sinks.go`)**: Bounded ring-buffer async workers (`buffer_size` default `4096`, `batch_size` `100`, `flush_interval` `5s`, `max_retries` `2`, SSRF-hardened `utils/safenet` transport) for:
  - **Langfuse (`monitoring.langfuse`)**: Exports traces & generations via Langfuse Ingestion API (`/api/public/ingestion`, `mode: ingestion`) or OTLP JSON (`/api/public/otel/v1/traces`, `mode: otlp`).
  - **ClickHouse (`monitoring.clickhouse`)**: Streams spend/request batches via HTTP `INSERT INTO [db.]table FORMAT JSONEachRow` (`application/x-ndjson`).
  - **S3-Compatible JSONL (`monitoring.s3_jsonl`)**: Uploads partitioned `YYYY/MM/DD/<ts>-<seq>.jsonl` objects via HTTP `PUT` with native **AWS SigV4 signing** (Amazon S3, MinIO, Cloudflare R2) or Bearer token auth.
  - **Google Cloud Storage JSONL / Gzip (`monitoring.gcs`)**: Uploads plain NDJSON or gzip-compressed (`gzip: true`) batches to GCS (`uploadType=media`) via GCP ADC, service-account JSON (`credentials_json`), or `bearer_token`.
  - **CNCF FinOps FOCUS 1.0 (`monitoring.focus`)**: Transforms spend telemetry into standardized **FOCUS 1.0** billing columns (`BillingPeriodStart`, `BillingPeriodEnd`, `ChargeCategory`, `ProviderName`, `ServiceName`, `ResourceId`, `SubAccountId`, `EffectiveCost`, `BilledCost`, `ConsumedQuantity`, `ConsumedUnit`, `PricingUnit`, `Tags`) exported as `jsonl` or `csv` to `file`, `webhook` (with optional HMAC-SHA256 `X-Ogem-Signature`), `s3`, or `gcs`.
  - **Multi-Subscriber Webhook Fan-out (`monitoring.webhook_fanout`)**: Independently batches and delivers records to multiple downstream subscribers filtered by `org_ids`, `team_ids`, and `models` (supporting `*` prefix globs), signed with constant-time verifiable HMAC-SHA256 **`X-Ogem-Signature: sha256=<hex>`**.
  - **Braintrust (`monitoring.braintrust`)**: Batches LLM span/cost events to `POST /v1/project_logs/{project_id}/insert`.
  - **Helicone (`monitoring.helicone`)**: Async logging to `POST /oai/v1/log` with `Helicone-User-Id` and `Helicone-Property-*` tenant/provider metadata.
  - **PostHog LLM Analytics (`monitoring.posthog`)**: Emits `$ai_generation` events (`$ai_trace_id`, `$ai_provider`, `$ai_model`, `$ai_input_tokens`, `$ai_output_tokens`, `$ai_total_cost_usd`, `$ai_latency`) to `POST /batch`.
  - **Arize Phoenix (`monitoring.arize_phoenix`)**: Exports OTLP JSON traces annotated with **OpenInference `llm.*`** attributes to `POST /v1/traces`.

### Real-Time `X-Ogem-*` Attribution Headers

Every inference response includes real-time proxy attribution headers before the first body byte:

`X-Request-ID`, `X-Ogem-Provider`, `X-Ogem-Region`, `X-Ogem-Model`, `X-Ogem-Latency-Ms`, `X-Ogem-Overhead-Us`, `X-Ogem-Cost-USD`, `X-Ogem-Cache` (`HIT` | `MISS` | `BYPASS`), and `X-Ogem-Hedged` (`true` | `false`).

### Kubernetes Probes & Health

| Probe | Path | Behavior |
|---|---|---|
| **Liveness** | `GET /healthz` | Always returns `200 OK` (`{"status":"ok"}`) while the process is serving HTTP. |
| **Readiness** | `GET /readyz` | Returns `200 OK` (`status: ready`) **only** when at least one live constructed endpoint exists **and** at least one endpoint is currently routable (circuit breaker not `open` and not marked ping-unhealthy); otherwise returns `503 Service Unavailable` (`status: not_ready`). |
| **Summary** | `GET /health` | Non-sensitive component health summary. |

### Transactional Zero-Downtime Hot-Reload & `fsnotify` Auto-Reload (`watch_config`)

Reload `config.yaml`, provider endpoints, credential pools, circuit-breaker thresholds, guardrails, payload rules, MCP servers, pricing catalogs, and cache policy versions without dropping active streams:

```bash
# Automatic fsnotify hot-reload (handles vim/sed atomic renames & Kubernetes ConfigMap ..data symlink swaps)
ogem serve --config config.yaml --watch
# Or configure watch_config: true / OGEM_WATCH_CONFIG=true (debounce via watch_debounce / OGEM_WATCH_DEBOUNCE, default 300ms)

# Manual signal reload
kill -HUP $(pgrep -f ogem)

# Or RBAC/master-key protected HTTP reload (requires config:reload permission)
curl -X POST http://localhost:8080/admin/api/reload \
  -H "Authorization: Bearer $MASTER_API_KEY"
```

`ConfigWatcher` monitors the config file's parent directory via `fsnotify`, deduplicates writes by **SHA-256 content hash**, coalesces rapid write bursts via `watch_debounce` (default `300ms`), and isolates errors/panics so invalid YAML edits never crash the running gateway and revert cleanly to the active configuration.

### HTTP-First Graceful Shutdown

On `SIGINT` or `SIGTERM`, Ogem executes an ordered drain bounded by `SHUTDOWN_TIMEOUT` (default `30s`):

1. Drains in-flight HTTP requests and active SSE/WebSocket streams **first** via `httpServer.Shutdown`.
2. Cancels background loops (provider pings, config watcher, remote pricing sync, OAuth refresh heap) and waits for exit.
3. Flushes pending batched `SpendLogs`, `usage_callback` queues, `audit_log` buffers, and `monitoring` exporters (Langfuse/ClickHouse/S3).
4. Closes idle provider HTTP connections, OpenTelemetry providers, Valkey client, and SQL database pools **last**.

### RBAC & Master-Key Control-Plane API Surface

| Prefix | Enable Flag | Key Routes |
|---|---|---|
| `/admin`, `/admin/api/*` | Always mounted (RBAC / Master-key guarded) | Embedded console, React 19 `/#/admin` backend: `keys/*`, `orgs/*`, `teams/*`, `users/*` (+ `/sessions`), `spend/{logs,aggregate}`, `audit/{logs,verify}`, `diagnostics/spool*`, `pricing/{status,sync}`, `routing/{cooldowns,cooldowns/clear,credentials}`, `payload-rules`, `oauth-pool/*`, `secrets/status`, `scim/tokens*`, `guardrails*`, `mcp/{servers*,toolsets}`, `agents*`, `prompts*`, `evals*`, `vector_stores*`, `stats`, `providers`, `accounts`, `POST /reload` |
| `/v1/keys`, `/v1/keys/{id}*` | `ENABLE_VIRTUAL_KEYS=true` | `POST`/`GET /v1/keys`, `GET`/`PUT`/`PATCH`/`DELETE /v1/keys/{id}`, `POST /v1/keys/{id}/{rotate,block,unblock,reset-budget}` |
| `/v1/oauth-pool/*` | `oauth_pool.enabled: true` | `GET /status`, `GET`/`POST /accounts`, `POST /accounts/import`, `PATCH`/`DELETE /accounts/{id}`, `POST /accounts/{id}/refresh`, `POST /login/{start,complete}` |
| `/v1/routing/*` | Always mounted (Master-key guarded) | `/v1/routing/stats`, `/v1/routing/health`, `PATCH /v1/routing/config`, `/v1/routing/endpoints/{p}/{r}`, `/v1/routing/circuit-breakers/*` |
| `/v1/alerts/status` | Always mounted (Master-key guarded) | `GET /v1/alerts/status` (recent alerts, active failure/latency episodes, `fired`/`suppressed`/`webhook_errors` counters) |
| `/tenants`, `/tenants/*` | `ENABLE_TENANCY_API=true` | Full tenant CRUD, `/activate`, `/suspend`, `/usage`, `/limits`, `/settings`, `/security`, `/subscription`, `/access-check`, `PATCH /metadata`, `DELETE /metadata/{key}`, `/analytics` |
| `/cache/*` | `ENABLE_CACHE_API=true` | `/cache/stats`, `/cache/clear`, `/cache/config`, `/cache/entries`, `/cache/adaptive/*`, `/cache/warm`, `/cache/preload` |

---

## Related Guides

- [Protocols & APIs](protocols-and-apis.md): OpenAI, Anthropic, Gemini, MCP, and Realtime endpoints
- [Providers & KeyPool](providers.md): Native providers, presets, `KeyPool`, and origin-bound ZDR
- [Routing & Reliability](routing-and-reliability.md): Circuit breakers, hedging, `provider` preferences, and `@batch`
- [Configuration & Deployment](configuration.md): Full `config.yaml`, env vars, persistence, and Docker stack
- [SDKs & Development](sdks-and-development.md): Official Go, Python, and JS/TS SDKs
