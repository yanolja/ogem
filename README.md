English | [한국어](docs/i18n/README.ko.md) | [日本語](docs/i18n/README.ja.md) | [简体中文](docs/i18n/README.zh-CN.md) | [Español](docs/i18n/README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

Ogem is a high-performance, single-binary AI gateway written in **Go 1.26+** (~25 MB RAM, <20 ms cold start, zero Python/Postgres/Prisma overhead). It unifies **3-way inbound protocols** (OpenAI + `/api/v1/*` OpenRouter aliases, Anthropic Messages + Vertex AI Batch Prediction, and Google Gemini v1beta), a Streamable-HTTP **MCP Gateway**, **137 built-in first-class providers** (17 native/enterprise + 120 declarative presets + custom + generic HTTP pass-through routes) with universal multi-account `<PROVIDER>_API_KEYS` `KeyPool` rotation, smart routing (`:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`, `@preset/<name>`, `model_aliases`, tag/data-residency pinning, HRW session affinity, cross-pod shared latency metrics & cold-leg warmup), proactive alerting & async billing callbacks (NEXT Hub compatible), and a built-in 4-tab **`/admin`** console—**100% Apache 2.0 and never paywalled**.

---

## At a Glance

| Capability | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **Runtime & Footprint** | Single static binary (~25 MB RAM, <20 ms cold start), zero-config start, `ogem run`, & embeddable Go `gateway` | Python + Postgres + Prisma | Hosted SaaS only | Lightweight Go binary + `sdk/cliproxy` |
| **3-Way Inbound Protocols** | **OpenAI** (`/v1/*`, `/api/v1/*`, `/v1/responses`, `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + partial Anthropic/Gemini | OpenAI + Anthropic beta | OpenAI + Claude/Gemini CLI |
| **Providers & Key Rotation** | **137 built-in** (17 native + 120 presets + custom) with universal `<PROVIDER>_API_KEYS` `KeyPool` 429 cooldown & `GET /v1/providers` | ~110 real providers via Python SDKs; manual router pools | Hosted catalog | Consumer CLI / OAuth pools |
| **Smart Routing & Resilience** | `ogem/auto`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast`, `@preset/*`, `model_aliases`, tag & strict `residency_groups`, HRW session affinity, cross-pod shared metrics, cold-leg warmup, `middle-out`, hedging, 3-state breakers | Basic fallbacks & tags | Native (`openrouter/auto`, variants, `provider`, `transforms`) | Account failover + aliases |
| **MCP, Guardrails & Admin UI** | Built-in MCP `2025-06-18` (`/v1/mcp`), config-driven HTTP pass-through routes, pre/post/stream guardrails, SSE PII redaction, zero-dep 4-tab `/admin` console | Guardrails/MCP/UI often Enterprise-gated | Hosted UI + basic moderation | Not included |
| **Caching, Billing & Observability** | Policy-versioned exact/semantic cache, async `usage_callback` (NEXT Hub), proactive Slack/JSON alerting (`/v1/alerts/status`), Vertex AI `/v1/messages/batches`, OTel `gen_ai.*`, Prometheus `/metrics`, `X-Ogem-*`, `/v1/generation`, `/v1/credits` | External Redis; Enterprise audit/SSO | Hosted UI + `/v1/generation` & `/v1/credits` | Basic logs |
| **Security & License** | **100% Apache 2.0, zero paywalls** (fail-closed `auth.Gate`, Valkey HA keys, SSRF dial-control, tenancy) | SSO, RBAC, audit logs paywalled | Managed SaaS fees & markup | Open-source |

---

## Highlights

- **Zero-Config Start & 1-Click Migration**: Start immediately with environment variables only (`--detect-local` auto-discovers Ollama/LM Studio/vLLM/SGLang), migrate LiteLLM or CLIProxyAPI configs via `ogem migrate`, connect coding agents in one command via `ogem env`, and manage everything from the embedded 4-tab `/admin` console.
- **In-Process Go Proxy & Ephemeral CLI (`ogem run`)**: Embed Ogem directly in Go via `github.com/yanolja/ogem/gateway` (zero-socket `ChatCompletion`/`ChatCompletionStream`, in-memory `Handler()`/`RoundTripper()`/`HTTPClient()`, or embedded `Start(ctx)`/`Run(ctx)`), or wrap any coding agent in a zero-daemon session via `ogem run -- claude`.
- **Universal 3-Way Protocol Translation**: Route OpenAI (`/v1/*` and drop-in OpenRouter `/api/v1/*`, stateful `/v1/responses`, GA `/v1/realtime`), native Anthropic (`/v1/messages`), and native Google Gemini (`/v1beta/models/*`) clients to **any** configured backend provider.
- **137 Built-In Providers & Universal `KeyPool` Rotation**: 17 native/enterprise adapters (OpenAI, Azure, Claude, AI Studio, Vertex AI for Gemini & Claude, Model Garden, Bedrock, Cohere, Groq, Mistral, xAI, OpenRouter, HuggingFace, ElevenLabs, Deepgram, Black Forest Labs FLUX, IBM watsonx.ai) + 120 declarative presets + custom endpoints—discoverable via `GET /v1/providers`—with per-key 429 cooldown failover and origin-bound ZDR attestation.
- **Smart Routing & Data-Residency Superpowers**: `ogem/auto`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast` variants, `@preset/<name>`, glob `model_aliases`, region/model `tags` (`X-Ogem-Tags` / `x-litellm-tags`, `exclusive` / `residency-only`), declarative zero-fallback `residency_groups`, HRW + Valkey `session_affinity` for prompt-cache locality, cross-pod `shared_metrics` (zero hot-path Redis blocking), cold-leg `warmup`, `middle-out`, speculative hedging, and 3-state circuit breakers.
- **Enterprise Operations, Batches, Pass-Through & NEXT Hub**: Async post-response `usage_callback` webhooks (NEXT Hub `useUpstreamCallback` compatible), proactive alerting (multi-caller 4xx bursts, credit exhaustion, failure/latency episodes, balance checks, `GET /v1/alerts/status`), Vertex AI Batch Prediction for `/v1/messages/batches` (Claude + Gemini via pure-Go GCS JSONL with atomic `ifGenerationMatch=0` single-billing), config-defined SSRF-hardened `passthrough_routes`, `API-KEY` header auth, `GET /nexthub/service.json`, non-root `USER 10001` container, fail-closed `auth.Gate`, Valkey HA `QuotaReserver`, guardrails, SSE PII redaction, semantic caching, OTel `gen_ai.*`, and zero-downtime `SIGHUP` / `/admin/api/reload`.

---

## Quick Start — One-Click Start & Switch

### 1. One-Line Install & Zero-Config Start (No `config.yaml` Needed)

```bash
# Verified single static binary (Linux/macOS amd64/arm64, SHA-256 checked)
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh

# Start instantly with env vars only (add --detect-local for Ollama/LM Studio/vLLM/SGLang)
OPEN_GEMINI_API_KEY="ogem_secret" OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem
# Optional CLI helpers: ogem init | ogem doctor | ogem providers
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

### 3. Send Your First Request & Open `/admin`

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{"model": "gpt-6.2-sol", "messages": [{"role": "user", "content": "Explain 3-state circuit breakers in one sentence."}]}'
```

Open **`http://localhost:8080/admin`** for the 4-tab Admin Console (Overview & Account Pools, Virtual Keys & Quick Connect, 137 Providers Explorer, API Playground).

> **Local development only:** Ogem is **fail-closed by default** (`ALLOW_UNAUTHENTICATED=false`). Explicitly set `ALLOW_UNAUTHENTICATED=true` only when testing locally without an API key.

### 4. One-Click Cloud, Kubernetes & Docker Deploy

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem) [![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

- **NEXT Hub & GCP Cloud Run**: Non-root `USER 10001` container with `GET /nexthub/service.json` (`NEXTHUB_SERVICE_DEFINITION=true`), `API-KEY` header auth, and `useUpstreamCallback` billing; deploy via `nexthub runtime deploy` / `onboard` or `gcloud run deploy` (see [Configuration & Deployment](docs/configuration.md#5-deployment-options)).
- **Render** ([`render.yaml`](render.yaml)) & **Railway** ([`railway.toml`](railway.toml)): 1-click deploy with `AUTO_DISCOVER=true` and `/healthz`.
- **Fly.io** ([`fly.toml`](fly.toml)): `fly launch --no-deploy && fly secrets set OPEN_GEMINI_API_KEY=... OPENAI_API_KEY=... && fly deploy`.
- **Kubernetes Helm** ([`deploy/helm/ogem/`](deploy/helm/ogem/)): `helm install ogem ./deploy/helm/ogem --set secrets.OPEN_GEMINI_API_KEY=... --set secrets.OPENAI_API_KEY=...`.
- **Docker Compose** ([`docker-compose.yml`](docker-compose.yml)): `cp .env.template .env && docker compose up -d` (Ogem + Valkey 8 AOF + Prometheus), or run standalone `docker run -p 8080:8080 -e OPEN_GEMINI_API_KEY=... -e OPENAI_API_KEY=... ynext/ogem:latest`.

---

## Documentation

| Guide | Contents |
|---|---|
| **[1-Click Switch & Migration](docs/migration.md)** | Zero-config start (`scripts/install.sh`, `--detect-local`, `ogem init`/`doctor`/`providers`), ephemeral `ogem run`, embeddable Go `gateway`, 1-click switch from OpenRouter (`/api/v1/*`), LiteLLM & CLIProxyAPI (`ogem migrate`, `ogem env`), cloud/K8s deploy, and 4-tab `/admin` console. |
| **[Protocols & APIs](docs/protocols-and-apis.md)** | Full OpenAI surface (stateful `/v1/responses`, GA `/v1/realtime` WS, embeddings, batches, `/v1/models`, `GET /v1/providers`), `/api/v1/*` OpenRouter aliases & `/v1/credits`, native Anthropic `/v1/messages` (+ Vertex AI Batch Prediction), Google Gemini `/v1beta/*`, MCP `2025-06-18` Gateway, generic HTTP `passthrough_routes`, `GET /nexthub/service.json`, `GET /v1/alerts/status`, and `/admin`. |
| **[Providers & KeyPool](docs/providers.md)** | All 17 native/enterprise providers (incl. ElevenLabs, Deepgram, BFL FLUX, IBM watsonx.ai), all 120 declarative presets across 5 categories, `GET /v1/providers` discovery, universal `KeyPool` rotation, ZDR attestation, and custom endpoints. |
| **[Routing & Reliability](docs/routing-and-reliability.md)** | Exact multi-slash routing, `ogem/auto`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`/`:fast` variants, `@preset/<name>`, glob `model_aliases`, deployment/model `tags` & strict `residency_groups`, HRW `session_affinity`, cross-pod `shared_metrics`, cold-leg `warmup`, `provider` preferences, strict `middle-out`, speculative hedging, 3-state circuit breakers, and `@batch` / Vertex AI batches. |
| **[Security & Operations](docs/security-and-operations.md)** | Fail-closed `auth.Gate` (`Bearer`/`x-api-key`/`x-litellm-api-key`/`API-KEY`), `ValkeyKeyManager`, atomic `QuotaReserver`, guardrails, streaming SSE PII redaction, SSRF/redirect/body-tier hardening, async `usage_callback` billing webhooks, proactive `alerting` (`/v1/alerts/status`), semantic caching, OTel/Prometheus, `/readyz`, hot-reload, and graceful shutdown. |
| **[Configuration & Deployment](docs/configuration.md)** | Zero-config auto-discovery, CLI subcommands, annotated `config.yaml` reference (incl. `residency_groups`, `routing`, `usage_callback`, `alerting`, `vertex_batch`, `passthrough_routes`, `nexthub`), env vars, single-binary vs. Valkey HA, NEXT Hub/GCP Cloud Run/Render/Railway/Fly.io/Helm/Docker deployments. |
| **[SDKs & Development](docs/sdks-and-development.md)** | Official Go, Python, and JS/TS SDKs, drop-in third-party SDK & CLI setup, local Go 1.26+ workflows (`-race`, `golangci-lint` v2, `gosec` v2, `govulncheck`), benchmarks, and static builds. |

---

## License & Contributing

Licensed under the Apache 2.0 License—see [LICENSE](LICENSE). Before contributing, please review the [Contributor License Agreement](CLA.md) and [Code of Conduct](CODE_OF_CONDUCT.md).
