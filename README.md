English | [한국어](docs/i18n/README.ko.md) | [日本語](docs/i18n/README.ja.md) | [简体中文](docs/i18n/README.zh-CN.md) | [Español](docs/i18n/README.es.md)

# Ogem

[![CI](https://github.com/yanolja/ogem/actions/workflows/ci.yml/badge.svg)](https://github.com/yanolja/ogem/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

Ogem is a high-performance, single-binary AI gateway written in **Go 1.26+** (~25 MB RAM, <20 ms cold start, zero Python/Postgres/Prisma overhead). It unifies **3-way inbound protocols** (OpenAI, Anthropic Messages, and Google Gemini v1beta), a Streamable-HTTP **MCP Gateway**, **138 built-in first-class providers** (18 native/enterprise + 120 declarative presets + arbitrary custom OpenAI-compat) with multi-account `KeyPool` rotation, and OpenRouter-grade smart routing—with every security, guardrail, multi-tenancy, caching, hedging, and observability feature **100% Apache 2.0 and never paywalled**.

---

## At a Glance

| Capability | **Ogem (Go 1.26+)** | LiteLLM Proxy | OpenRouter | CLIProxyAPI |
|---|---|---|---|---|
| **Runtime & Footprint** | Single static binary (~25 MB RAM, <20 ms cold start) | Python + Postgres + Prisma | Hosted SaaS only | Lightweight Go binary |
| **3-Way Inbound Protocols** | **OpenAI** (incl. stateful `/v1/responses`, GA `/v1/realtime` WS) + **Anthropic** `/v1/messages` + **Gemini** `/v1beta/models/*` | OpenAI + partial Anthropic/Gemini | OpenAI + Anthropic beta | OpenAI + Claude/Gemini CLI |
| **Providers & Key Rotation** | **138 built-in** (18 native/enterprise + 120 presets + custom, surpassing LiteLLM's ~110) with `KeyPool` 429 cooldown failover & `GET /v1/providers` | ~110 real providers via Python SDKs; manual router pools | Hosted catalog | Consumer CLI / OAuth pools |
| **Smart Routing & Resilience** | `ogem/auto`, `models`, `provider` prefs, strict `middle-out`, speculative hedging, 3-state circuit breakers | Basic fallbacks & tags | Native (`openrouter/auto`, `provider`, `transforms`) | Account failover only |
| **MCP Gateway & Guardrails** | Built-in MCP `2025-06-18` (`/v1/mcp`), pre/post/stream guardrails, streaming SSE PII redaction | Guardrails/MCP often Enterprise-gated | Basic moderation | Not included |
| **Caching & Observability** | Policy-versioned exact/semantic cache, OTel `gen_ai.*`, Prometheus `/metrics`, `X-Ogem-*`, `/v1/generation` | External Redis; Enterprise audit/SSO | Hosted UI + `/v1/generation` | Basic logs |
| **Security & License** | **100% Apache 2.0, zero paywalls** (fail-closed `auth.Gate`, Valkey HA keys, SSRF dial-control, tenancy) | SSO, RBAC, audit logs paywalled | Managed SaaS fees & markup | Open-source |

---

## Highlights

- **Universal 3-Way Protocol Translation**: Route OpenAI (`/v1/chat/completions`, stateful `/v1/responses`, GA `/v1/realtime`), native Anthropic (`/v1/messages`), and native Google Gemini (`/v1beta/models/*`) clients to **any** configured backend provider.
- **138 Built-In Providers & `KeyPool` Rotation**: 18 native/enterprise adapters (OpenAI, Azure, Claude, Vertex Claude, AI Studio, Vertex AI, Model Garden, Bedrock, Cohere, Groq, Mistral, xAI, OpenRouter, HuggingFace, ElevenLabs, Deepgram, Black Forest Labs FLUX, IBM watsonx.ai) + 120 declarative presets + arbitrary custom OpenAI-compat—discoverable via `GET /v1/providers` alongside `/v1/models`—with automatic per-key 429 cooldown failover and origin-bound ZDR attestation.
- **OpenRouter-Grade Routing & Tail-Latency Resilience**: `ogem/auto` complexity routing, per-request `provider` filters (`order`, `only`, `ignore`, `sort`, `zdr`, `max_price`), strict `transforms: ["middle-out"]`, speculative multi-region hedging (`routing.HedgeExecutor`), and 3-state per-endpoint circuit breakers.
- **Zero-Trust Security & Operations**: Fail-closed `auth.Gate`, authoritative `ValkeyKeyManager` + atomic `QuotaReserver`, pre/post/stream guardrails, per-choice SSE PII redaction, socket-level SSRF defense, policy-versioned semantic caching, OTel `gen_ai.*`, `/readyz`, and atomic `SIGHUP` / `/admin/api/reload` hot-reload.

---

## Quick Start

### 1. Docker Compose Stack (Ogem + Valkey + Prometheus)

```bash
cp .env.template .env
# Edit .env: set OPEN_GEMINI_API_KEY and at least one provider key (e.g., OPENAI_API_KEY)
docker compose up -d
curl -fsS http://localhost:8080/healthz
```

### 2. Single Container (`docker run`)

```bash
docker run -p 8080:8080 \
  -e OPEN_GEMINI_API_KEY="ogem-master-secret" \
  -e OPENAI_API_KEY="sk-..." \
  -e CLAUDE_API_KEY="sk-ant-..." \
  -e GENAI_STUDIO_API_KEY="AIza..." \
  ynext/ogem:latest
```

### 3. Single Static Binary from Source (Go 1.26+)

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ogem ./cmd/
OPEN_GEMINI_API_KEY="ogem-master-secret" OPENAI_API_KEY="sk-..." ./ogem
```

> **Local development only:** Ogem is **fail-closed by default** (`ALLOW_UNAUTHENTICATED=false`). Explicitly set `ALLOW_UNAUTHENTICATED=true` only when testing locally without an API key.

### 4. Send Your First Request

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-sol",
    "messages": [
      {"role": "user", "content": "Explain 3-state circuit breakers in one sentence."}
    ]
  }'
```

### Drop-In for Coding Agents & Official SDKs

```bash
# Claude Code / Anthropic SDKs
export ANTHROPIC_BASE_URL="http://localhost:8080" ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

# Gemini CLI / Google GenAI SDKs
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080" GEMINI_API_KEY="$OPEN_GEMINI_API_KEY"
```

---

## Documentation

| Guide | Contents |
|---|---|
| **[Protocols & APIs](docs/protocols-and-apis.md)** | Full OpenAI surface (stateful `/v1/responses`, GA `/v1/realtime` WS, embeddings, batches, `/v1/models`, `GET /v1/providers`), native Anthropic `/v1/messages`, Google Gemini `/v1beta/*`, MCP `2025-06-18` Gateway, and OpenRouter attribution. |
| **[Providers & KeyPool](docs/providers.md)** | All 18 native/enterprise providers (incl. ElevenLabs, Deepgram, BFL FLUX, IBM watsonx.ai), all 120 declarative presets across 5 categories, `GET /v1/providers` discovery, `KeyPool` rotation, ZDR attestation, and custom endpoints. |
| **[Routing & Reliability](docs/routing-and-reliability.md)** | Exact multi-slash routing, `ogem/auto` complexity tiers, per-request `provider` preferences, strict `middle-out` compression, speculative multi-region hedging, 3-state circuit breakers, and `@batch` settlement. |
| **[Security & Operations](docs/security-and-operations.md)** | Fail-closed `auth.Gate`, `ValkeyKeyManager`, atomic `QuotaReserver`, guardrails, streaming SSE PII redaction, SSRF/redirect/body-tier hardening, semantic caching, OTel/Prometheus, `/readyz`, hot-reload, and graceful shutdown. |
| **[Configuration & Deployment](docs/configuration.md)** | Annotated `config.yaml` reference, grouped environment variables, single-binary (`KEY_STORE_PATH`) vs. Valkey HA persistence, Docker Compose, `docker run`, and multi-arch `docker buildx`. |
| **[SDKs & Development](docs/sdks-and-development.md)** | Official Go, Python, and JS/TS SDKs, drop-in third-party SDK & CLI setup, local Go 1.26+ workflows (`-race`, `golangci-lint` v2, `gosec` v2, `govulncheck`), benchmarks, and static builds. |

---

## License & Contributing

Licensed under the Apache 2.0 License—see [LICENSE](LICENSE). Before contributing, please review the [Contributor License Agreement](CLA.md) and [Code of Conduct](CODE_OF_CONDUCT.md).
