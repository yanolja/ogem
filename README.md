English | [한국어](docs/i18n/README.ko.md) | [日本語](docs/i18n/README.ja.md) | [简体中文](docs/i18n/README.zh-CN.md) | [Español](docs/i18n/README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

Ogem is a high-performance, single-binary enterprise AI gateway written in **Go 1.26+** (~25 MB RAM, <20 ms cold start, zero Python/Prisma overhead). It unifies **3-way inbound protocols** (OpenAI + `/api/v1/*` OpenRouter aliases + WebSocket `/v1/responses` & `/backend-api/codex/responses`, Anthropic Messages + Vertex AI Batch Prediction, and Google Gemini `v1beta`), a Streamable-HTTP **MCP Gateway**, **137 built-in providers** (17 native/enterprise + 120 presets + custom + per-account `provider_credentials` with HTTP/SOCKS5 proxy isolation + opt-in consumer OAuth pool), **embedded SQLite (WAL) & PostgreSQL** control-plane persistence with **5-role RBAC**, OIDC SSO, tamper-evident SHA-256 hash-chained audit logs, AES-256-GCM/KMS envelope encryption, and an **OpenRouter-grade React 19 Workbench & RBAC Admin Control Plane** (`/#/admin`, `<100 KiB` Brotli-precompressed), **100% Apache 2.0 and never paywalled**.

![The Ogem web workbench: one prompt, three models side by side, with latency, tokens and cost per answer](docs/images/workbench-chat.jpg)

---

## At a Glance

| Capability | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **Runtime & Persistence** | Single static binary (~25 MB RAM, <20 ms cold start), pure-Go **SQLite (WAL)** + **PostgreSQL (`pgx/v5`)**, `ogem run`, `ogem serve --watch`, & embeddable Go `gateway` | Python + Postgres + Prisma | Hosted SaaS only | Lightweight Go binary + `sdk/cliproxy` |
| **3-Way Inbound Protocols** | **OpenAI** (`/v1/*`, `/api/v1/*`, HTTP & WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + partial Anthropic/Gemini | OpenAI + Anthropic beta | OpenAI + Claude/Gemini CLI |
| **Providers & Credential Pools** | **137 built-in** (17 native + 120 presets + custom), `<PROVIDER>_API_KEYS` `KeyPool`, per-account `provider_credentials` (HTTP/SOCKS5 `proxy_url`, `headers`, `prefix`, `priority`, `weight`), & opt-in `oauth_pool` (`ogem login`) | ~110 providers via Python SDKs; manual router pools | Hosted catalog | Consumer CLI / OAuth pools |
| **Smart Routing & Proxy Reliability** | `ogem/auto`, `fill_first` & `usage_based`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`, inline `model(high\|16384\|none)` + thinking sanitizer, `context_window`/`content_policy` fallbacks, model-scoped cooldowns, `prompt_cache_key` & compaction-resilient affinity, `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap` failover, `residency_groups`, hedging, 3-state breakers | Basic fallbacks & tags | Native (`openrouter/auto`, variants, `provider`, `transforms`) | Account failover + aliases + payload rules |
| **RBAC, Admin UI, MCP & Guardrails** | **React 19 Workbench & RBAC `/#/admin`** (`<100 KiB` br/gzip) + embedded `/admin`, 5-role RBAC + OIDC SSO + `SessionManager` revocation + JWT, MCP `2025-11-25`, unified Guardrails + `ContentFilter` + Bedrock `ApplyGuardrail` & HF moderation, SSE PII redaction | SSO, RBAC, Guardrails, MCP & UI Enterprise-gated | Hosted UI + basic moderation | Not included |
| **Caching, Audit & Telemetry** | Valkey/Redis semantic + SSE stream replay + embeddings cache, batched `SpendLogs`, SHA-256 hash-chained `AuditLogs` (`/admin/api/audit/verify`) + ES/OCSF/webhook/syslog, redacted error-only `diagnostics` spool, scheduled `remote_pricing` sync, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, `usage_callback`, proactive alerting | External Redis; audit/SSO paywalled | Hosted UI + `/v1/generation` & `/v1/credits` | Basic logs |
| **Security & License** | **100% Apache 2.0, zero paywalls** (fail-closed `auth.Gate`, AES-256-GCM & Vault/local KMS envelope encryption, unified `utils/safenet` SSRF protection incl. WS) | SSO, RBAC, KMS, audit logs paywalled | Managed SaaS fees & markup | Open-source |

---

## Highlights

- **Zero-Config Start, Auto-Reload & In-Process Go Embedding**: Start from env vars only (`--detect-local` probes Ollama/LM Studio/vLLM/SGLang), auto-reload on file edits and Kubernetes ConfigMap swaps via `ogem serve --watch` (`fsnotify`), migrate LiteLLM/CLIProxyAPI via `ogem migrate`, connect coding agents in one command via `ogem env`, wrap any CLI ephemerally via `ogem run -- claude`, or embed directly in Go via `github.com/yanolja/ogem/gateway`.
- **Enterprise Persistence, RBAC & React 19 Control Plane (`/#/admin`)**: Embedded pure-Go **SQLite (WAL)** (`CGO_ENABLED=0`) or **PostgreSQL (`pgx/v5`)** persists `Organizations → Teams → Users → Virtual Keys` (grace-period rotation, block/unblock, budget resets), batched `SpendLogs`, and tamper-evident SHA-256 hash-chained `AuditLogs` (`/admin/api/audit/verify`). Enforces 5-role RBAC (`platform_admin`, `org_admin`, `team_admin`, `viewer`, `service_account`) with OIDC `group_role_mapping`/`admin_emails`, `SessionManager` instant logout & admin force-revocation, external `JWT`, and a pre-compressed (`<100 KiB`) React 19 Workbench & Admin UI (`/#/admin`).
- **Universal 3-Way Protocols & Coding-CLI Reliability**: Full OpenAI (`/v1/*`, `/api/v1/*`, `/v1/realtime` WS, plus **WebSocket `/v1/responses` & `/backend-api/codex/responses`** with direct relay + HTTP/SSE bridge), Anthropic `/v1/messages` (+ Vertex AI Batch Prediction), Google Gemini `/v1beta/*`, and Streamable-HTTP MCP (`/v1/mcp`). Hardened for coding agents with HTTP-200 `StreamBootstrapBuffering` overload failover, configurable SSE & non-stream `keepalive`, declarative JSON-path `payload_rules` (`default`/`override`/`replace`/`filter`), error-only redacted `diagnostics` wire spool, and scheduled SSRF-safe `remote_pricing` LiteLLM JSON sync.
- **137 Providers, Rich Credential Pools & Smart Routing**: 17 native/enterprise adapters (unified Vertex AI for Gemini & Claude, Bedrock with `ApplyGuardrail`, HuggingFace moderation, ElevenLabs, Deepgram, BFL FLUX, IBM watsonx.ai) + 120 declarative presets + per-account `provider_credentials` (HTTP/HTTPS/SOCKS5 `proxy_url`, custom `headers`, `prefix`, `excluded_models`, `priority`, `weight`) + opt-in consumer `oauth_pool` (`enabled: false` default, AES-256-GCM store, crash-safe refresh journal, min-heap proactive refresh, `ogem login`). Routes with `ogem/auto`, `fill_first` & `usage_based`, `context_window_fallbacks`/`content_policy_fallbacks`, model-scoped cooldowns, `prompt_cache_key` & compaction-resilient session affinity, inline `model(high|16384|none)` thinking suffixes + cross-provider sanitizer, strict `residency_groups`, hedging, and 3-state circuit breakers.
- **Zero-Trust Security, Caching & Observability**: AES-256-GCM & KMS envelope encryption at rest (`LocalEnvelopeKMS`, HashiCorp Vault Transit, HTTP KMS), unified `utils/safenet` SSRF protection (incl. Realtime/Responses WS), unified Guardrails + `ContentFilter` + SSE PII redaction, Valkey/Redis semantic + SSE stream replay + embeddings cache, Elasticsearch/OCSF/webhook/syslog/SQL audit sinks, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL exporters, async `usage_callback`, and proactive Slack/JSON alerting.

---

## Quick Start: One-Click Start & Switch

### 1. One-Line Install & Zero-Config Start (No `config.yaml` Needed)

```bash
# Verified single static binary (Linux/macOS amd64/arm64, SHA-256 checked)
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# Start instantly with env vars only (add --detect-local for Ollama/LM Studio/vLLM/SGLang, --watch for auto-reload)
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem serve --watch
# Optional CLI helpers: ogem init | ogem doctor | ogem providers | ogem login <claude|codex|copilot|gemini>
```

### 2. One-Command Migration & Coding Agent Switch

```bash
# Migrate existing LiteLLM or CLIProxyAPI config (secrets isolated in .env, never in YAML)
ogem migrate --from litellm litellm_config.yaml --output config.yaml --env .env
ogem migrate --from cliproxyapi config.yaml --output ogem.yaml --env .env

# Point Claude Code, Codex, Gemini CLI, or OpenRouter clients at Ogem in 1 command
eval "$(ogem env --target claude-code)"   # also: codex | gemini-cli | openrouter | cursor | all

# Or wrap any CLI in a zero-daemon ephemeral proxy (127.0.0.1:0, isolated 256-bit session key)
OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem run -- claude
```

### 3. Send Your First Request & Open the Workbench / Admin Control Plane

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-5.4-mini", "messages": [{"role": "user", "content": "Explain 3-state circuit breakers in one sentence."}]}'
```

Open **`http://localhost:8080/#/admin`** (when `ui_dir` / `OGEM_UI_DIR` is configured) for the React 19 Workbench & RBAC Admin Control Plane (Keys, Orgs/Teams/Users, Spend & Audit Verifier, Operations), or **`http://localhost:8080/admin`** for the zero-dependency embedded console.

> **Local development only:** Ogem is **fail-closed by default** (`ALLOW_UNAUTHENTICATED=false`). Explicitly set `ALLOW_UNAUTHENTICATED=true` only when testing locally without an API key.

### 4. One-Click Cloud, Kubernetes & Docker Deploy

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **GCP Cloud Run & API gateways**: Non-root `USER 10001` container, `API-KEY` header auth, SQLite/Postgres control plane, and usage callback reporting (see [Configuration & Deployment](docs/configuration.md#5-deployment-options)).
- **Render** ([`render.yaml`](render.yaml)) & **Railway** ([`railway.toml`](railway.toml)): 1-click deploy with `AUTO_DISCOVER=true` and `/healthz`.
- **Fly.io** ([`fly.toml`](fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`.
- **Kubernetes Helm** ([`deploy/helm/ogem/`](deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`.
- **Docker Compose** ([`docker-compose.yml`](docker-compose.yml)): `cp .env.template .env && docker compose up -d` (Ogem + Valkey 8 AOF + Prometheus), or run standalone `docker run -p 8080:8080 -e OPEN_GEMINI_API_KEY=... -e OPENAI_API_KEY=... ynext/ogem:latest`.

---

## Documentation

| Guide | Contents |
|---|---|
| **[1-Click Switch & Migration](docs/migration.md)** | Zero-config start (`scripts/install.sh`, `--detect-local`, `ogem init`/`doctor`/`providers`), ephemeral `ogem run`, embeddable Go `gateway`, 1-click switch from OpenRouter (`/api/v1/*`), LiteLLM & CLIProxyAPI (`ogem migrate`, `ogem env`), cloud/K8s deploy, and Admin consoles. |
| **[Protocols & APIs](docs/protocols-and-apis.md)** | OpenAI surface (HTTP & WS `/v1/responses` + `/backend-api/codex/responses`, GA `/v1/realtime` WS, embeddings, batches, `/v1/moderations`, `GET /v1/providers`), `/api/v1/*` OpenRouter aliases, Anthropic `/v1/messages` (+ Vertex AI batches), Google Gemini `/v1beta/*`, MCP Gateway, full `/v1/keys/{id}` lifecycle, and complete RBAC `/admin/api/*` control plane. |
| **[Providers & KeyPool](docs/providers.md)** | All 17 native/enterprise providers (unified Vertex AI Gemini+Claude, Bedrock `ApplyGuardrail`, HuggingFace moderation, ElevenLabs, Deepgram, BFL FLUX, watsonx.ai), 120 presets across 5 categories, `KeyPool`, per-account `provider_credentials` (HTTP/SOCKS5 proxies, headers, prefix, priority, weight), and opt-in `oauth-*` pool endpoints. |
| **[Routing & Reliability](docs/routing-and-reliability.md)** | `fill_first` & `usage_based`, `ogem/auto`, variants & inline thinking `model(high\|16384\|none)` + cross-provider sanitizer, `context_window`/`content_policy` fallbacks, model-scoped cooldowns, `prompt_cache_key` & compaction-resilient session affinity (subagent pinning), `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap` failover, `residency_groups`, `middle-out`, hedging, and 3-state circuit breakers. |
| **[Security & Operations](docs/security-and-operations.md)** | SQLite (WAL) & PostgreSQL `database` + batched `SpendLogs`, 5-role RBAC + OIDC SSO + `SessionManager` revocation + `jwt`, AES-256-GCM & Vault/local KMS encryption at rest, unified `utils/safenet` SSRF defense, unified Guardrails + `ContentFilter`, SHA-256 hash-chained `audit_log` + SIEM sinks, `diagnostics` wire spool, `remote_pricing` sync, `watch_config`, Valkey semantic/stream/embeddings cache, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL exporters, and opt-in `oauth_pool`. |
| **[Configuration & Deployment](docs/configuration.md)** | Zero-config auto-discovery, CLI subcommands (`ogem serve --watch`, `ogem login`), complete annotated `config.yaml` reference, env vars, SQLite/PostgreSQL/Valkey persistence modes, and Cloud Run/Render/Railway/Fly.io/Helm/Docker deployments. |
| **[SDKs & Development](docs/sdks-and-development.md)** | Official Go, Python, and JS/TS SDKs, drop-in third-party SDK & CLI setup, local Go 1.26+ workflows (`-race`, `golangci-lint` v2, `gosec` v2, `govulncheck`), benchmarks, and static builds. |

---

## License & Contributing

Licensed under the Apache 2.0 License. See [LICENSE](LICENSE). Before contributing, please review the [Contributor License Agreement](CLA.md) and [Code of Conduct](CODE_OF_CONDUCT.md).
