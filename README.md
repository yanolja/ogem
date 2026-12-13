English | [한국어](docs/i18n/README.ko.md) | [日本語](docs/i18n/README.ja.md) | [简体中文](docs/i18n/README.zh-CN.md) | [Español](docs/i18n/README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

Ogem is a high-performance, single-binary enterprise AI gateway written in **Go 1.26+** (~25 MB RAM, <20 ms cold start, zero Python/Prisma overhead). It unifies **3-way inbound protocols** (OpenAI + `/api/v1/*` OpenRouter aliases + WebSocket `/v1/responses` & `/backend-api/codex/responses`, Anthropic Messages + Vertex AI Batch Prediction, and Google Gemini `v1beta`), **Native Cloud SDK Passthroughs** (`/bedrock/*`, `/vertex_ai/*`, `/vertex_ai/live`, `/v1beta/live`), **Specialized Data-Plane APIs** (Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals), an **Enterprise MCP Gateway** (OAuth 2.1, legacy SSE, `stdio`, toolsets, BM25 search) & **A2A Agent Proxy** (5 bridges + HTTP 423 kill-switch), **137 built-in providers** (17 native/enterprise + 120 presets + custom + per-account `provider_credentials` + opt-in consumer OAuth pool), **SQLite (WAL) & PostgreSQL** persistence with **5-role RBAC**, **OIDC + SAML 2.0 SP + SCIM v2**, **5 Cloud Secret Managers**, **5 turnkey Guardrail adapters** (parallel `during_call` + shadow mode), **FinOps FOCUS 1.0 & 10 observability sinks**, and a **React 19 Workbench & RBAC Admin Control Plane** (`/#/admin`, `<100 KiB` Brotli-precompressed), **100% Apache 2.0 and never paywalled**.

![The Ogem web workbench: one prompt, three models side by side, with latency, tokens and cost per answer](docs/images/workbench-chat.jpg)

---

## At a Glance

| Capability | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **Runtime & Persistence** | Single static binary (~25 MB RAM, <20 ms cold start), pure-Go **SQLite (WAL)** + **PostgreSQL (`pgx/v5`)**, `ogem run`, `ogem serve --watch`, & embeddable Go `gateway` | Python + Postgres + Prisma | Hosted SaaS only | Lightweight Go binary + `sdk/cliproxy` |
| **Protocols, Cloud Passthroughs & Data APIs** | **OpenAI** (`/v1/*`, `/api/v1/*`, HTTP & WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS), **Anthropic** `/v1/messages`, **Gemini** `/v1beta/*`, **Cloud Passthroughs** (`/bedrock/*`, `/vertex_ai/*`, Live WS), & **Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals** | OpenAI + partial adapters & data APIs | OpenAI + Anthropic beta | OpenAI + Claude/Gemini CLI |
| **Providers & Credential Pools** | **137 built-in** (17 native + 120 presets + custom), `<PROVIDER>_API_KEYS` `KeyPool`, per-account `provider_credentials` (HTTP/SOCKS5 `proxy_url`, `headers`, `prefix`, `priority`, `weight`), & opt-in `oauth_pool` (`ogem login`) | ~110 providers via Python SDKs; manual router pools | Hosted catalog | Consumer CLI / OAuth pools |
| **Smart Routing & Proxy Reliability** | `ogem/auto`, `fill_first` & `usage_based`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`, inline `model(high\|16384\|none)` + thinking sanitizer, `context_window`/`content_policy` fallbacks, model-scoped cooldowns, `prompt_cache_key` & compaction-resilient affinity, `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap` failover, `residency_groups`, hedging, 3-state breakers | Basic fallbacks & tags | Native (`openrouter/auto`, variants, `provider`, `transforms`) | Account failover + aliases + payload rules |
| **Identity, RBAC, Admin UI, MCP, A2A & Guardrails** | **React 19 Workbench & RBAC `/#/admin`** (SAML button + **Enterprise** tab) + `/admin`, **5-role RBAC + OIDC + SAML 2.0 SP + SCIM v2** + JWT, **Enterprise MCP** (OAuth 2.1, SSE, `stdio`, toolsets, BM25) + **A2A Proxy** (5 bridges + HTTP 423 kill-switch), **5 Guardrail adapters** (Presidio, Lakera, Azure, OpenAI, Bedrock) + `during_call`/shadow modes | SSO, SAML, SCIM, RBAC, Guardrails, MCP, A2A & UI Enterprise-gated | Hosted UI + basic moderation | Not included |
| **Secrets, Caching, FinOps & Telemetry** | **5 Cloud Secret Managers** (Vault, AWS, GCP, Azure, Conjur) + VK mirroring, Valkey/Redis semantic + SSE replay + embeddings cache, SHA-256 `AuditLogs` + SIEM, **GCS, FinOps FOCUS 1.0, HMAC Webhook Fan-out, Braintrust, Helicone, PostHog, Arize Phoenix**, Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, `usage_callback`, alerting | Secret managers, audit & SSO paywalled | Hosted UI + `/v1/generation` & `/v1/credits` | Basic logs |
| **Security & License** | **100% Apache 2.0, zero paywalls** (fail-closed `auth.Gate`, AES-256-GCM & KMS envelope encryption, unified `utils/safenet` SSRF protection incl. WS) | Enterprise features paywalled | Managed SaaS fees & markup | Open-source |

---

## Highlights

- **Zero-Config Start, Auto-Reload & In-Process Go Embedding**: Start from env vars only (`--detect-local` probes Ollama/LM Studio/vLLM/SGLang), auto-reload on file edits and Kubernetes ConfigMap swaps via `ogem serve --watch` (`fsnotify`), migrate LiteLLM/CLIProxyAPI via `ogem migrate`, connect coding agents in one command via `ogem env`, wrap any CLI ephemerally via `ogem run -- claude`, or embed directly in Go via `github.com/yanolja/ogem/gateway`.
- **Enterprise Identity, Secret Managers & React 19 Control Plane (`/#/admin`)**: Embedded pure-Go **SQLite (WAL)** (`CGO_ENABLED=0`) or **PostgreSQL (`pgx/v5`)** persists `Organizations → Teams → Users → Virtual Keys`, batched `SpendLogs`, and SHA-256 hash-chained `AuditLogs` (`/admin/api/audit/verify`). Ships 5-role RBAC, **OIDC SSO**, **pure-Go SAML 2.0 SP** (exc-c14n XMLDSig + XSW/replay defense), **SCIM v2** (`/scim/v2/*` with instant session & virtual-key revocation), **5 Cloud Secret Managers** (Vault KV v1/v2 + AppRole, AWS SigV4, GCP ADC, Azure Entra/IMDS, Conjur with `secret://` resolution & virtual-key mirroring), and a pre-compressed (`<100 KiB`) React 19 `/#/admin` UI with SAML login and a lazy-loaded **Enterprise** tab.
- **Universal Protocols, Cloud Passthroughs & Specialized Data-Plane APIs**: Full OpenAI (`/v1/*`, `/api/v1/*`, HTTP & WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS), Anthropic `/v1/messages` (+ Vertex AI batches), Google Gemini `/v1beta/*`, **Native Cloud SDK Passthroughs** (`/bedrock/*` SigV4 + EventStream, `/vertex_ai/*` ADC, `/vertex_ai/live` & `/v1beta/live` bidirectional WS), and **Specialized APIs**: Vector Stores & RAG (`/v1/vector_stores*`, `/v1/rag/*`), Videos (`/v1/videos*` Sora/Veo/Runway/fal), OCR (`/v1/ocr`), Search (`/v1/search`), Versioned Prompts (`/v1/prompts*` + chat `prompt_id`), and Evals (`/v1/evals*`). Hardened with `StreamBootstrapBuffering`, `keepalive`, `payload_rules`, redacted `diagnostics` spool, and `remote_pricing` sync.
- **Enterprise MCP Gateway, A2A Agent Proxy & Turnkey Guardrails**: **MCP Gateway** (`/v1/mcp*`) with OAuth 2.1 (RFC 9728/8414/7591 DCR + PKCE S256), 5 two-legged upstream auth modes, legacy HTTP+SSE (`/v1/mcp/sse`, `/v1/mcp/messages`), `stdio` subprocesses, named `X-MCP-Toolset` toolsets, per-tool metering, BM25 `ogem_search_tools`, and dynamic CRUD. **A2A Proxy & Registry** (`/.well-known/agent.json`, `/a2a/{id}/*`, `/v1/agents*`) across 5 bridges (`a2a`, `vertex_agent`, `bedrock_agentcore`, `langgraph`, `azure_foundry`) with fail-closed RBAC and 1-click **HTTP 423 kill-switch**. Hierarchical **Guardrails `PolicyRouter`** (`global -> org -> team -> key`) with 5 turnkey adapters (**Presidio, Lakera v2, Azure Content Safety, OpenAI Moderation, AWS Bedrock Guardrails**) and 6 modes (`pre_call`, parallel `during_call`, `post_call`, `logging_only`, `pre_mcp_call`, `post_mcp_call`).
- **137 Providers, Smart Routing, FinOps & Observability**: 17 native/enterprise adapters + 120 presets + per-account `provider_credentials` + opt-in `oauth_pool`, routing with `ogem/auto`, `fill_first`/`usage_based`, `context_window`/`content_policy` fallbacks, session affinity, inline thinking `model(high|16384|none)`, `residency_groups`, hedging, and 3-state breakers. Includes AES-256-GCM/KMS encryption, `utils/safenet` SSRF protection, Valkey semantic/stream/embeddings cache, SIEM audit sinks, and **FinOps/Observability exporters** (GCS JSONL/gzip, **CNCF FOCUS 1.0**, HMAC Webhook Fan-out, Braintrust, Helicone, PostHog, Arize Phoenix, Datadog, OTel, Langfuse, ClickHouse, S3-JSONL, `usage_callback`, alerting).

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

Open **`http://localhost:8080/#/admin`** (when `ui_dir` / `OGEM_UI_DIR` is configured) for the React 19 Workbench & RBAC Admin Control Plane (Keys, Orgs/Teams/Users, Spend & Audit Verifier, Operations, and **Enterprise**: SCIM, SAML, Secret Managers, Guardrails, MCP, A2A Kill-Switch), or **`http://localhost:8080/admin`** for the zero-dependency embedded console.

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
| **[Protocols & APIs](docs/protocols-and-apis.md)** | OpenAI (HTTP & WS `/v1/responses` + `/backend-api/codex/responses`, `/v1/realtime` WS, `/v1/moderations`, `GET /v1/providers`), `/api/v1/*`, Anthropic `/v1/messages` (+ Vertex AI batches), Gemini `/v1beta/*`, **Enterprise MCP (OAuth 2.1, SSE, `stdio`, toolsets, BM25)**, **A2A Proxy & Registry**, **Cloud Passthroughs (`/bedrock/*`, `/vertex_ai/*`, Live WS)**, **Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals**, **SCIM v2 & SAML 2.0**, `/v1/keys/{id}`, and RBAC `/admin/api/*`. |
| **[Providers & KeyPool](docs/providers.md)** | All 17 native/enterprise providers (unified Vertex AI Gemini+Claude, Bedrock `ApplyGuardrail`, HuggingFace moderation, ElevenLabs, Deepgram, BFL FLUX, watsonx.ai), 120 presets across 5 categories, `KeyPool`, per-account `provider_credentials` (HTTP/SOCKS5 proxies, headers, prefix, priority, weight), and opt-in `oauth-*` pool endpoints. |
| **[Routing & Reliability](docs/routing-and-reliability.md)** | `fill_first` & `usage_based`, `ogem/auto`, variants & inline thinking `model(high\|16384\|none)` + cross-provider sanitizer, `context_window`/`content_policy` fallbacks, model-scoped cooldowns, `prompt_cache_key` & compaction-resilient session affinity (subagent pinning), `payload_rules`, `keepalive`, HTTP-200 `stream_bootstrap` failover, `residency_groups`, `middle-out`, hedging, and 3-state circuit breakers. |
| **[Security & Operations](docs/security-and-operations.md)** | SQLite (WAL) & PostgreSQL `database`, 5-role RBAC + **OIDC + SAML 2.0 SP + SCIM v2** + `SessionManager` + `jwt`, **5 Cloud Secret Managers** + virtual key mirroring, AES-256-GCM/KMS encryption, `utils/safenet` SSRF defense, **5 turnkey Guardrail adapters** + 6 modes (`during_call`/shadow/`pre_mcp_call`) + `PolicyRouter`, SHA-256 `audit_log` + SIEM, `diagnostics` spool, `remote_pricing`, `watch_config`, Valkey cache, **FinOps FOCUS 1.0 / GCS / Webhook Fan-out / Braintrust / Helicone / PostHog / Arize Phoenix** + Datadog/OTel/Langfuse/ClickHouse/S3-JSONL, and `oauth_pool`. |
| **[Configuration & Deployment](docs/configuration.md)** | Zero-config auto-discovery, CLI subcommands (`ogem serve --watch`, `ogem login`), complete annotated `config.yaml` reference, env vars, SQLite/PostgreSQL/Valkey persistence modes, and Cloud Run/Render/Railway/Fly.io/Helm/Docker deployments. |
| **[SDKs & Development](docs/sdks-and-development.md)** | Official Go, Python, and JS/TS SDKs, drop-in third-party SDK & CLI setup, local Go 1.26+ workflows (`-race`, `golangci-lint` v2, `gosec` v2, `govulncheck`), benchmarks, and static builds. |

---

## License & Contributing

Licensed under the Apache 2.0 License. See [LICENSE](LICENSE). Before contributing, please review the [Contributor License Agreement](CLA.md) and [Code of Conduct](CODE_OF_CONDUCT.md).
