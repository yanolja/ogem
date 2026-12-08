# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Ogem is a production-ready AI gateway written in **Go 1.26+** that compiles to a single static binary (~25 MB RAM, <20 ms startup, zero Python/Postgres/Prisma overhead). It provides a **dual-protocol API**—the full OpenAI API suite plus native Anthropic Messages API (`/v1/messages` and `/v1/messages/count_tokens`)—routing transparently across OpenAI, Anthropic, Google Gemini/Vertex AI, AWS Bedrock, xAI, Mistral, Cohere, Groq, and custom OpenAI-compatible providers.

All enterprise security, routing, caching, multi-tenancy, and observability capabilities are Apache 2.0 and never paywalled.

## Development Commands

### Building and Running
```bash
# Build static binary (Go 1.26+)
go build -o ogem ./cmd/main.go

# Run locally (fail-closed by default: provide OPEN_GEMINI_API_KEY or ALLOW_UNAUTHENTICATED=true for dev)
OPEN_GEMINI_API_KEY="dev-secret" go run ./cmd/main.go

# Run with custom config
OPEN_GEMINI_API_KEY="dev-secret" CONFIG_SOURCE="path/to/config.yaml" go run ./cmd/main.go

# Atomic zero-downtime config hot-reload
kill -HUP $(pgrep -f ogem)
# or via master-key protected HTTP endpoint:
curl -X POST http://localhost:8080/admin/api/reload -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Run with Docker
docker build -t ogem:latest .
docker run -p 8080:8080 -e OPEN_GEMINI_API_KEY="your-key" ogem:latest
```

### Testing
```bash
# Run all tests with race detection
go test -race ./...

# Run tests for specific packages
go test -race ./server ./auth ./routing ./protocol ./security ./cache ./cost ./sdk/go/...

# Run comprehensive test coverage analysis
./scripts/test-coverage.sh
./scripts/test-coverage.sh unit
./scripts/test-coverage.sh integration
./scripts/test-coverage.sh e2e

# Run a single test
go test -v ./routing -run TestHedge
```

### Linting
```bash
# Requires golangci-lint v2
golangci-lint run
golangci-lint run --fix
```

## Architecture Overview

### Request Flow

1. **HTTP Server & Middleware (`server/`)**: Decomposed handlers for OpenAI endpoints, Anthropic Messages API, operational probes, and admin/routing APIs. Enforces explicit `CORS_ALLOWED_ORIGINS`, bounded HTTP body tiers (64 KiB / 1 MiB / 32 MiB), and OpenAI-standard JSON error envelopes.
2. **Fail-Closed Auth Gate (`auth/`)**: `auth.Gate` verifies virtual keys and master keys (`OPEN_GEMINI_API_KEY`) in constant time (plus JWT/OAuth2). Denies all unauthenticated traffic unless `ALLOW_UNAUTHENTICATED=true` is explicitly set. Virtual keys are checked before master keys and optionally persisted atomically via `KEY_STORE_PATH`.
3. **Multi-Tenancy & Scoped Resources (`tenancy/`, `files/`)**: Resolves tenant quotas, rate limits, budgets, and enforces tenant isolation via `files.Scope` for `/v1/files` and `/v1/fine_tuning/jobs`.
4. **Security & Guardrails (`security/`, `image/`)**: Per-key/tenant rate limiting, audit logging, sync + streaming SSE PII redaction (boundary-safe lookahead buffer), and socket-level SSRF dial-control via `image.Policy` for multimodal `image_url` and remote fetches.
5. **Protocol Translation (`protocol/`)**: Translates between OpenAI Chat/Responses payloads and native Anthropic `/v1/messages` (accepting `x-api-key` or `Authorization: Bearer`) so Claude Code and Anthropic SDKs can route to any backend provider.
6. **Cache Layer (`cache/`)**: Checks exact, semantic, token-based, hybrid, or adaptive caches (in-memory or Valkey).
7. **Router & Speculative Hedging (`routing/`)**: Selects optimal provider/region endpoints with circuit breakers and optional speculative multi-region hedging (`hedge.enabled: true`, `hedge_delay`, `max_hedge_rate` cap, instant loser cancellation).
8. **Provider Execution (`provider/`)**: Dispatches requests to the selected `AiEndpoint` implementation and streams or collects responses.
9. **Attribution, Cost & Telemetry (`cost/`, `monitoring/`)**: Calculates real-time request cost, updates Prometheus/OTel/Datadog metrics, and emits attribution headers (`X-Request-ID`, `X-Ogem-Provider`, `X-Ogem-Region`, `X-Ogem-Model`, `X-Ogem-Latency-Ms`, `X-Ogem-Overhead-Us`, `X-Ogem-Cost-USD`, `X-Ogem-Cache`, `X-Ogem-Hedged`).

### Core Packages

- **`server/`**: Decomposed HTTP handlers and middleware covering:
  - OpenAI APIs: `/v1/chat/completions` (sync + SSE + vision + reasoning + prompt caching), `/v1/responses`, `/v1/completions`, `/v1/embeddings`, `/v1/images/generations`, `/v1/audio/{transcriptions,translations,speech}`, `/v1/moderations`, `/v1/files`, `/v1/fine_tuning/jobs`, `/v1/batches`, `/v1/models`, `/v1/rerank`, `/v1/tokens/count`
  - Native Anthropic APIs: `/v1/messages`, `/v1/messages/count_tokens`
  - Operational & Admin APIs: `/healthz`, `/readyz`, `/health`, `/metrics`, `/admin/api/*` (including `/admin/api/reload`), `/routing/api/*`
- **`auth/`**: `auth.Gate` fail-closed zero-trust gate, constant-time secret verification, master key, virtual keys with budgets/model scopes, JWT/OAuth2, single-binary atomic disk persistence (`KEY_STORE_PATH`).
- **`files/`**: `files.Scope` enforces tenant-scoped isolation on uploaded files and fine-tuning jobs.
- **`image/`**: `image.Policy` enforces socket-level SSRF dial-control (blocking private, loopback, link-local, and cloud metadata IPs at connect time) and bounded download limits.
- **`protocol/`**: Bidirectional translation between Anthropic Messages API and OpenAI/provider schemas, including streaming SSE event translation and token counting.
- **`routing/`**: Strategies (`StrategyLatency`, `StrategyCost`, `StrategyRoundRobin`, `StrategyLeastConnections`, `StrategyPerformanceBased`, `StrategyAdaptive`), circuit breakers, fallback chains, and speculative multi-region hedging.
- **`provider/`**: `AiEndpoint` implementations for `openai/`, `claude/`, `vertex/`, `studio/`, `vclaude/`, `bedrock/`, `xai/`, `mistral/`, `cohere/`, `groq/`, and custom OpenAI-compatible endpoints.
- **`security/`**: Multi-level rate limiting, audit logging, and PII redaction (including streaming SSE lookahead buffering so PII split across token boundaries is still masked).
- **`cache/`**: `StrategyExact`, `StrategySemantic`, `StrategyToken`, `StrategyHybrid`, `StrategyAdaptive` backed by memory or Valkey.
- **`cost/`**: Per-model December 2026 frontier pricing (input, output, cached, reasoning tokens), real-time attribution, and budget enforcement.
- **`monitoring/`**: Prometheus `/metrics`, OpenTelemetry, Datadog, and latency/overhead instrumentation.
- **`state/`**: In-memory (single instance) and Valkey (multi-instance HA) state stores.
- **`sdk/`**: Official client SDKs in Go (`sdk/go/`), Python (`sdk/python/`), and JavaScript/TypeScript (`sdk/javascript/`).

### Configuration & Hot-Reload

- `CONFIG_SOURCE`: Local path or HTTPS URL (default: `config.yaml`)
- `CONFIG_TOKEN`: Optional Bearer token for authenticated remote configs
- `OPEN_GEMINI_API_KEY`: Master key for inference and `/admin/api/*`
- `ALLOW_UNAUTHENTICATED`: Explicit opt-in (`true`) required to disable auth in local development
- `CORS_ALLOWED_ORIGINS`: Explicit allowlist of origins (fail-closed by default)
- `KEY_STORE_PATH`: Path to atomic local disk snapshot for virtual keys
- `VALKEY_ENDPOINT`: Optional Valkey `host:port` for distributed state/cache
- Provider credentials via env vars (`OPENAI_API_KEY`, `CLAUDE_API_KEY`, `GENAI_STUDIO_API_KEY`, `GOOGLE_CLOUD_PROJECT`, `XAI_API_KEY`, `MISTRAL_API_KEY`, `COHERE_API_KEY`, `GROQ_API_KEY`, etc.)

Reload configuration atomically without downtime via `SIGHUP` or `POST /admin/api/reload`.

### December 2026 Frontier Model Families

- **OpenAI**: `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.4`, `gpt-5.4-mini`, `text-embedding-3-large`, `text-embedding-3-small`, `gpt-image-1.5`, `gpt-4o-transcribe`, `gpt-4o-mini-tts`
- **Anthropic**: `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-sonnet-4-6`, `claude-haiku-4-5`
- **Google Gemini / Vertex**: `gemini-4-carbon`, `gemini-4-neon`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`, `gemini-embedding-2`
- **xAI**: `grok-4.7`, `grok-4.20-reasoning`, `grok-code-fast`
- **Mistral**: `mistral-large-4-0`, `mistral-medium-3-5`, `mistral-small-2603`
- **Cohere**: `command-a-plus-05-2026`, `command-a-03-2025`, `embed-v4.0`, `rerank-v4.0-pro`, `rerank-v4.0-fast`
- **Groq**: `openai/gpt-oss-120b`, `openai/gpt-oss-20b`, `qwen/qwen3.8-27b`, `whisper-large-v3-turbo`

### Batch Processing

- Append `@batch` to supported OpenAI models (e.g., `gpt-5.4@batch`) for transparent batch queueing (up to 50% cost reduction), with payload-based deduplication via deterministic `request_id`.
- Native async batch lifecycle endpoints are also exposed under `/v1/batches`.

## Comment Standards

**Remember: Comments must explain WHY, not WHAT**

- Comments should explain reasons, rationale, constraints, or provide concrete examples.
- Never describe what code does if it can be inferred directly from reading the code.
- Focus on business/security invariants using the "need BUT constraint" pattern.
- Don't prefix with subjects ("CallSomething does..." → "Does...").
- Only comment things that cannot be inferred from code itself.

### Examples of Good Comments
```go
// Rate limiting disabled during batch processing because upstream API
// has separate quota pools for batch vs real-time requests
client.DisableRateLimit()

// Virtual keys validated before master key to prioritize least-privilege
// tenant scopes over administrative access patterns
if virtualKey != nil { ... }
```

### Examples of Bad Comments
```go
// Set headers for SSE streaming
httpResponse.Header().Set("Content-Type", "text/event-stream")

// Create new virtual key
key := &VirtualKey{...}
```

## Key Design Patterns & Constraints

### Security Invariants
- Never bypass `auth.Gate`, `files.Scope`, or `image.Policy`.
- Always use constant-time comparisons (`crypto/subtle`) for API keys and master secrets.
- Always enforce route-appropriate HTTP body limits (`64 KiB` / `1 MiB` / `32 MiB`) before decoding JSON/multipart payloads.
- Always return OpenAI-standard JSON error envelopes (`{"error": {"message", "type", "param", "code"}}`) rather than plain text errors.

### Rate Limiting Priority
Rate limits (RPM and total TPM = input + output tokens) apply in order of specificity:
1. Virtual key limits
2. Tenant limits
3. Model / provider quota limits
4. Global system limits

### Default Region Behavior
The `default` region in `config.yaml` is a template copied into all concrete regions. It is not a routable region itself—at least one concrete region (e.g., `us-central1`) must be defined.

### Valkey vs. Redis
Ogem uses **Valkey** (the open-source Redis-compatible fork) for optional distributed HA deployments because Redis moved away from an OSI-approved open-source license. Single-node deployments need no external database at all when using `KEY_STORE_PATH`.

## Testing Guidelines

- Always run tests with `-race` (`go test -race ./...`).
- Unit tests should mock external dependencies (provider APIs, Valkey, remote HTTP via `httptest.NewServer`).
- Verify SSRF blocks, fail-closed auth defaults, body size caps, tenant isolation, SSE streaming/PII lookahead boundaries, and atomic hot-reload concurrency under `-race`.
- Target 80%+ test coverage on core packages.
