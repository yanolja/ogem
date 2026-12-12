# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Ogem is a production-ready AI gateway written in **Go 1.26+** that compiles to a single static binary (~25 MB RAM, <20 ms startup, zero Python/Postgres/Prisma overhead). It provides a **3-way universal inbound API**: the full OpenAI API suite (including `/api/v1/*` OpenRouter drop-in routes, LiteLLM Proxy drop-in endpoints, stateful `/v1/responses` with `/cancel`, `/input_items`, `/input_tokens`, `/compact`, `/v1/completions` SSE streaming, and `/v1/realtime` WebSockets + REST endpoints), native **Anthropic Messages API** (`/v1/messages`, native `/v1/messages/count_tokens`, `/v1/messages/batches*`, `anthropic-beta`/`anthropic-version` forwarding, `adaptive` thinking, `output_config`, `document` blocks), and native **Google Gemini `v1beta`/`v1` API** (`:generateContent`, `:streamGenerateContent` SSE & JSON array, `:countTokens`, `:embedContent`, `:batchEmbedContents`, `:predict`, `GET /v1beta/models[/{model}]`). It also includes a Streamable-HTTP **MCP Gateway** (`2025-06-18` & `2025-11-25`, `/v1/mcp`, `/v1/mcp/tools`, `tools/*`, `resources/*`, `prompts/*`), OpenRouter-compatible routing & attribution (`:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto`, `openrouter/free` / `ogem/free`, `@preset/<name>`, glob `model_aliases`, `reasoning`, `plugins`, `usage.cost`, `GET /api/v1/key`, `GET /v1/generation?id=...`, `GET /v1/auth/key`, `GET /v1/credits`, `HTTP-Referer` / `X-Title` / `X-OpenRouter-Title` / `X-OpenRouter-Categories`), and an embedded zero-dependency 4-tab **`/admin`** console.

It routes across **137 built-in first-class providers** (17 native/enterprise providers + 120 declarative OpenAI-compatible presets + arbitrary custom endpoints) with **zero-config auto-discovery** (`AUTO_DISCOVER=true`, `--detect-local` for Ollama/LM Studio/vLLM/SGLang), universal multi-account `<PROVIDER>_API_KEYS` `KeyPool` rotation across all 137 providers, runtime discovery via `GET /v1/providers`, an embeddable in-process Go proxy (`github.com/yanolja/ogem/gateway`), and 1-click CLI tooling (`ogem init`, `run`, `migrate`, `env`, `doctor`, `providers`, `version`). All security, routing, guardrail, MCP, caching, observability, and multi-tenancy capabilities are **100% Apache 2.0 and never paywalled**.

## Development Commands

### Building and Running
```bash
# Build static binary (Go 1.26+)
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ogem ./cmd/

# Run locally (zero-config auto-discovery if config.yaml absent; add --detect-local for Ollama/LM Studio/vLLM/SGLang)
OPEN_GEMINI_API_KEY="dev-secret" OPENAI_API_KEY="sk-..." go run ./cmd/ --detect-local

# Run with custom config
OPEN_GEMINI_API_KEY="dev-secret" CONFIG_SOURCE="path/to/config.yaml" go run ./cmd/

# Built-in 1-click CLI subcommands
./ogem init                                                           # Generate starter config.yaml + .env
OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ./ogem run -- claude  # Ephemeral in-process CLI proxy (--config, --auto, --detect-local, --target, --listen)
./ogem migrate --from litellm litellm_config.yaml --output config.yaml --env .env
./ogem migrate --from cliproxyapi config.yaml --output ogem.yaml --env .env
eval "$(./ogem env --target claude-code)"                             # claude-code|codex|gemini-cli|openrouter|cursor|openai|all
./ogem doctor                                                         # Self-check config, auth, providers & pools
./ogem providers                                                      # List all 137 built-in providers
./ogem version                                                        # Print build version & commit

# Atomic zero-downtime config hot-reload
kill -HUP $(pgrep -f ogem)
# or via master-key protected HTTP endpoint:
curl -X POST http://localhost:8080/admin/api/reload -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Run full local stack (Ogem + Valkey 8 AOF + Prometheus)
docker compose up -d

# Build and run standalone container
docker build -t ogem:latest .
docker run -p 8080:8080 -e OPEN_GEMINI_API_KEY="your-key" ogem:latest
```

### Testing
```bash
# Run all tests with race detection
go test -race ./...

# Run tests for core packages
go test -race ./cmd ./gateway ./server ./admin ./auth ./routing ./protocol ./mcp ./guardrails ./migrate ./provider/compat ./provider/modelgarden ./provider/elevenlabs ./provider/deepgram ./provider/bfl ./provider/watsonx ./security ./cache ./cost ./config ./sdk/go/...

# Run comprehensive test coverage analysis
./scripts/test-coverage.sh
./scripts/test-coverage.sh unit
./scripts/test-coverage.sh integration
./scripts/test-coverage.sh e2e

# Run a single test
go test -v ./routing -run TestHedge
```

### Linting & Security Scanning
```bash
# Requires golangci-lint v2 (v2.15 in CI)
golangci-lint run
golangci-lint run --fix

# Security static analysis (v2.29.0 in CI)
go run github.com/securego/gosec/v2/cmd/gosec@v2.29.0 ./...
```

## Architecture Overview

### Request Flow

1. **HTTP Server & Middleware (`server/`)**: Decomposed handlers for OpenAI, Anthropic Messages, Google Gemini v1beta, Realtime WebSocket, MCP Gateway, OpenRouter attribution, operational probes, and admin/routing/tenancy/cache control APIs. Enforces explicit `CORS_ALLOWED_ORIGINS`, bounded HTTP body tiers (`64 KiB` control/admin, `1 MiB` standard inference JSON, `32 MiB` multipart audio/file uploads), and OpenAI-standard JSON error envelopes.
2. **Fail-Closed Auth Gate (`auth/`)**: `auth.Gate` verifies virtual keys and master keys (`OPEN_GEMINI_API_KEY`) in constant time, alongside RSA PEM JWT & OAuth2 with pluggable `UserRoleResolver`. Accepts `Authorization: Bearer`, falling back to `x-api-key` when `Authorization` is absent, and to LiteLLM's `x-litellm-api-key` when both `Authorization` and `x-api-key` are absent. Denies all unauthenticated traffic unless `ALLOW_UNAUTHENTICATED=true` is explicitly set. Virtual keys are checked before master keys and optionally persisted atomically via `KEY_STORE_PATH`.
3. **Multi-Tenancy & Scoped Resources (`tenancy/`, `files/`)**: Resolves tenant quotas, rate limits, budgets, optional `/tenancy/api/*`, and enforces tenant isolation via `files.Scope` for `/v1/files` (with `purpose`/`limit`/`order`/`after` cursor pagination and `vision`/`user_data`/`evals` purposes) and `/v1/fine_tuning/jobs`.
4. **Security, Guardrails & SSRF Defense (`security/`, `guardrails/`, `image/`)**: Per-key/tenant rate limiting, audit logging, sync + streaming SSE PII redaction (boundary-safe lookahead buffer), pre/post/streaming `guardrails.Pipeline` evaluation (prompt injection, topic/keyword/regex, content length, SSRF-hardened external webhooks), and socket-level SSRF dial-control via `image.Policy` (`IMAGE_TIMEOUT`, `IMAGE_CACHE_TTL`) for multimodal `image_url` downloads and remote config fetches.
5. **3-Way Protocol Translation, Transforms & State (`protocol/`)**: Translates between canonical OpenAI schemas and Anthropic Messages (`/v1/messages`, `adaptive` thinking, `thinking` `signature` / `redacted_thinking`, `output_config`, `document` blocks, `5m`/`1h` caching, `/v1/messages/batches*`), Google Gemini `v1beta`/`v1` (ProtoJSON `camelCase` + `snake_case`, `?alt=sse` vs JSON array streaming, `:embedContent`, `:batchEmbedContents`, `:predict`, `thinkingLevel`, `thoughtSignature`, `responseJsonSchema`, `googleSearch`/`codeExecution`/`urlContext`), OpenAI Responses (`/v1/responses` with `ResponseStore` for `previous_response_id`, `GET/DELETE /v1/responses/{id}`, `/cancel`, `/input_items`, `/input_tokens`, `/compact`), OpenRouter `transforms: ["middle-out"]` context compression, deterministic BPE token counting, and fail-closed Realtime WebSocket proxying (`/v1/realtime` with browser `Sec-WebSocket-Protocol` auth + REST `/v1/realtime/{client_secrets,sessions,transcription_sessions,calls}`).
6. **MCP Gateway (`mcp/`)**: Aggregates upstream Streamable-HTTP MCP servers behind `/v1/mcp` (`POST`/`GET` SSE/`DELETE`, `2025-06-18` & `2025-11-25`, `Origin` 403, `Content-Type` 415, `Accept` 406, `MCP-Protocol-Version` 400 + negotiation, `Mcp-Session-Id`, `202 Accepted` notifications) and `/v1/mcp/tools` (REST) supporting `tools/*`, `resources/*`, and `prompts/*` with `<server>.<name>` namespacing, fail-closed per-caller `ToolAuthorizer`/`ToolPolicy`, and socket-level SSRF protection.
7. **Cache Layer (`cache/`)**: Exact, real embedding-backed semantic, token, hybrid, and adaptive caching with gzip compression and cache warming (in-memory or Valkey HA), plus optional `/cache/api/*`.
8. **Router, Variants, Aliases, Presets, Auto-Router, Circuit Breakers & Hedging (`routing/`)**: Resolves single-hop exact/glob `model_aliases`, parses OpenRouter variant suffixes (`:nitro`, `:floor`, `:free`, `:thinking`, `:online`, `:exacto`), per-candidate `models[]` variants/presets, and `@preset/<name>` presets (`PresetRegistry`), resolves `ogem/auto` (`openrouter/auto`, `auto`) and free-tier `openrouter/free` (`ogem/free`) complexity tiers, filters/ranks candidates via OpenRouter `ProviderPreferences` (`sort` string/object form, `require_parameters`, `quantizations`, `preferred_min_throughput`, `preferred_max_latency`, multi-provider `order`/`only` preservation under `allow_fallbacks: false`), enforces per-endpoint 3-state circuit breakers (`CircuitBreakerRegistry`), and executes optional speculative multi-region hedging (`HedgeExecutor` + `HedgeBudget` capped at `max_hedge_rate` with instant loser cancellation).
9. **Provider Execution (`provider/`)**: Dispatches requests to 17 native/enterprise endpoints (incl. unified Google Vertex AI handling both Gemini/Imagen and Claude-on-Vertex with `vclaude` kept as a deprecated legacy alias, Azure OpenAI v1 + Entra ID, HuggingFace Inference Providers router, Groq Orpheus TTS, Mistral Magistral/Voxtral/moderations, xAI Grok images/edits/embeddings, Bedrock regional inference profiles/Claude tools & vision/Cohere embeddings/SD3.5, OpenRouter embeddings/images/audio + attribution, ElevenLabs `scribe_v2`, Deepgram Nova-3, BFL regional polling & FLUX.2/Kontext/Fill editing, IBM watsonx.ai regional URLs + `space_id` + 401 IAM retry), 120 declarative `provider/compat` presets across 5 categories (`replicate` replacing `cognition`) with multi-account `KeyPool` rotation, per-key 429 cooldown failover, `max_completion_tokens → max_tokens` mapping, and origin-bound ZDR attestation, Vertex AI Model Garden (`provider/modelgarden`, `v1`/`v1beta1`), or custom OpenAI-compatible endpoints.
10. **Attribution, Cost & Telemetry (`cost/`, `monitoring/`)**: Calculates real-time request cost across Dec 2026 catalogs, records `GenerationRecord` entries for `GET /v1/generation?id=...`, emits OpenTelemetry `gen_ai.*` distributed traces (`monitoring/tracing.go`), Prometheus `/metrics`, Datadog telemetry, and response headers (`X-Request-ID`, `X-Ogem-Provider`, `X-Ogem-Region`, `X-Ogem-Model`, `X-Ogem-Latency-Ms`, `X-Ogem-Overhead-Us`, `X-Ogem-Cost-USD`, `X-Ogem-Cache`, `X-Ogem-Hedged`).

### Core Packages

- **`cmd/`**: Single-binary entrypoint and CLI subcommand dispatcher supporting default server mode (`--config`, `--auto`, `--detect-local`, `--port`), one-shot ephemeral proxy `run` (`--config`, `--auto`, `--detect-local`, `--target`, `--listen` default `127.0.0.1:0`, isolated 256-bit session token, TUI-safe quiet logs, signal forwarding & exit-code propagation), `init`, `migrate`, `env`, `doctor`, `providers`, and `version`.
- **`gateway/`**: Embeddable in-process Go proxy facade (`github.com/yanolja/ogem/gateway`) supporting 3 modes (zero-socket direct Go calls, zero-socket in-process HTTP with SSE streaming, and embedded loopback/network serving):
  - `builder.go`: Immutable fluent `NewBuilder()` (`WithConfig`, `WithConfigPath`, `WithAutoDiscover`, `WithDetectLocal`, `WithListenAddr`, `WithPort`, `WithLogger`, `WithStateManager`, `WithEndpoint`, `WithMiddleware`, `WithDisablePingLoop`, `WithDisableTracing`, `.Build(ctx)`).
  - `service.go`: `Service` 3-state lifecycle machine exposing `ChatCompletion`, `ChatCompletionStream`, `RegisterEndpoint`, `Reload`, `Handler`, `RoundTripper`, `HTTPClient`, `Start`, `Run`, `URL`, `Addr`, and idempotent `Close`.
  - `handler.go`: Canonical `BuildHTTPHandler` (separating data-plane `/v1/*` + `/api/v1/*`, master-guarded control-plane, and operational probes with user middleware wrapping), `SetupStateManager`, and hardened `NewHTTPServer`.
  - `roundtripper.go`: Streaming-safe, zero-socket `NewInProcessRoundTripper` backed by `io.Pipe` with snapshotted headers and automatic request context cancellation on `Body.Close()`.
- **`migrate/`**: Pure, secret-safe 1-click migration & onboarding package:
  - `litellm.go` (`FromLiteLLM`): Translates LiteLLM `model_list`, `router_settings`/`litellm_settings` fallbacks, strategies, quotas, Azure deployments, and `os.environ/VAR` hints into Ogem `config.yaml` + secret-isolated `.env` draft with post-generation leak verification.
  - `cliproxyapi.go` (`FromCLIProxyAPI`): Translates CLIProxyAPI multi-account key sections into universal `<PROVIDER>_API_KEYS` pools and converts `oauth-model-alias` to `model_aliases` (deliberately refusing to import ToS-violating consumer OAuth credentials).
  - `envgen.go` (`GenerateClientEnv`, `ClientEnvVars`, `GenerateStarterFiles`, `GenerateSecretToken`): Emits strictly single-quoted, shell-injection-safe client exports (`sh`, `fish`, `powershell`) and raw `os/exec` env vars (used by `ogem run`) for `claude-code`, `codex`, `gemini-cli`, `openai`, `openrouter`, `cursor`, and `all`, plus 256-bit starter tokens for `ogem init`.
- **`admin/`**: Zero-dependency embedded 4-tab Admin Console (`admin.go`, `dashboard.go`) served at `/admin` (**Overview** + Account Pool Health, **Virtual Keys & Quick Connect**, **137 Providers Explorer**, **API Playground**) with strict CSP, memory-only master key handling, and master-key guarded JSON APIs (`/admin/api/stats`, `/admin/api/keys*`, `/admin/api/reload`, `/admin/api/providers`, `/admin/api/accounts`).
- **`config/`**:
  - `config.go`: YAML loader (`CONFIG_SOURCE` local or remote HTTPS up to `10 MiB`), env overlay, and `Config.Redacted()` secret masking.
  - `autoconfig.go` (`DiscoverConfig`, `AutoDiscoverOptions`, `DetectedProvider`): Zero-config scanner across all 17 native/enterprise providers and 120 compat presets (with universal `<PROVIDER>_API_KEYS` multi-account detection), bounded `250ms` concurrent local engine prober (Ollama, LM Studio, vLLM, SGLang), and automatic synthesis of Dec 2026 catalogs, `auto_router`, and cross-provider `fallback_models`.
- **`server/`**: Decomposed HTTP handlers and middleware covering:
  - OpenAI APIs (every `/v1/*` data-plane route also aliased at `/api/v1/*` for OpenRouter drop-in compatibility): `/v1/chat/completions`, `/v1/responses` (`POST`, `GET/DELETE /v1/responses/{id}`, `/cancel`, `/input_items`, `/input_tokens`, `/compact`), `/v1/completions` (sync & SSE streaming), `/v1/embeddings`, `/v1/images/generations`, `/v1/images/edits` (`gpt-image-1.5` & multi-image `image[]`), `/v1/audio/{transcriptions,translations,speech}` (`text`/`srt`/`vtt`/`verbose_json`, `instructions`, `timestamp_granularities[]`), `/v1/moderations` (incl. multimodal `omni-moderation-latest`), `/v1/files` (`purpose`/`limit`/`order`/`after`, `vision`/`user_data`/`evals`), `/v1/fine_tuning/jobs` (`/{id}/{cancel,events,checkpoints,pause,resume}`), `/v1/batches`, `/v1/models` (`GET`, `DELETE /v1/models/{id}`), `/v1/providers` (`?category=native|enterprise|inference|aggregator|regional|local|custom`, `?configured=true|false`), `/v1/rerank`, `/v1/tokens/count`, `/v1/realtime` (WebSocket + REST `/{client_secrets,sessions,transcription_sessions,calls}`)
  - Native Anthropic APIs: `/v1/messages`, native `/v1/messages/count_tokens`, `/v1/messages/batches*` (CRUD, cancel, results), Anthropic-native `GET /v1/models*` (when `anthropic-version` is set)
  - Native Google Gemini `v1beta` & `v1` APIs: `/v1beta/models/{model}:{generateContent,streamGenerateContent,countTokens,embedContent,batchEmbedContents,predict}`, `/v1/models/{model}:{action}`, `GET /v1beta/models` (paginated) & `GET /v1beta/models/{model}`
  - MCP Gateway & OpenRouter Discovery/Attribution: `/v1/mcp` (`POST`/`GET`/`DELETE`), `/v1/mcp/tools`, `/api/v1/key`, `/api/v1/models` (per-token string pricing + `?zdr=true`/`?output_modalities=`), `/api/v1/models/count`, `/api/v1/models/{author}/{slug}/endpoints`, `/api/v1/endpoints/zdr`, `/api/v1/embeddings/models`, `/v1/generation`, `/v1/auth/key`, `/v1/credits` (plus `HTTP-Referer` / `X-Title` / `X-OpenRouter-Title` / `X-OpenRouter-Categories` headers)
  - LiteLLM Proxy Drop-In Routes: `/health/liveliness`, `/health/readiness`, `POST /rerank`, `GET /model/info`, `GET /v1/model/info`, `GET /key/info`, `POST /key/generate`, `POST /spend/calculate`, `POST /utils/token_counter`, `x-litellm-api-key` auth header, and root aliases (`/chat/completions`, `/completions`, `/embeddings`, `/models`, `/responses`)
  - Operational & Control-Plane APIs: `/healthz`, `/readyz`, `/health`, `/metrics`, `/admin`, `/admin/api/*` (incl. `/admin/api/reload`, `/admin/api/providers`, `/admin/api/accounts`), `/v1/routing/*`, optional `/tenants*`, `/cache/*`
  - In-Process Embedding Hooks (`server/embed.go`): `RegisterEndpoint` (preserved across `Reload(ctx)`), direct zero-socket `ChatCompletion`, and typed channel-based `ChatCompletionStream` on `ModelProxy`
- **`protocol/`**:
  - `anthropic.go`: Bidirectional Anthropic Messages API ↔ OpenAI translation, SSE stream conversion, `adaptive` thinking, `thinking` `signature` & `redacted_thinking` round-trip, `output_config`, `document` blocks, `tool_result.is_error` & multimodal content, `5m`/`1h` caching, and token counting.
  - `responses.go`: OpenAI `/v1/responses` polymorphic input (`string` or item array), tool calling, reasoning config, streaming translation, `/cancel`, `/input_items`, `/input_tokens`, and `/compact`.
  - `gemini.go`: Native Google Generative Language `v1beta`/`v1` translator (`ParseGeminiModelAction`, ProtoJSON `camelCase` + `snake_case`, `?alt=sse` vs JSON array streaming, `thinkingLevel`/`thoughtSignature`, `responseJsonSchema`, `googleSearch`/`codeExecution`/`urlContext`, `:countTokens`, `:embedContent`, `:batchEmbedContents`, `:predict`, paginated `GET /v1beta/models[/{model}]`).
  - `realtime.go`: Fail-closed bidirectional WebSocket proxy (`RealtimeProxy`) for `/v1/realtime` with browser `Sec-WebSocket-Protocol` subprotocol negotiation, `model`/`call_id`/`intent=transcription` support, origin allowlist validation, bounded frame sizes (default 4 MiB), keepalive pings, and atomic session stats.
  - `transforms.go`: OpenRouter-style `ApplyMiddleOutTransform` context compression preserving leading system instructions, first user turn, and the largest contiguous suffix of recent atomic turns.
  - `response_store.go`: Bounded, tenant-isolated FIFO + TTL `ResponseStore` backing stateful `previous_response_id`, `GET/DELETE /v1/responses/{id}`, and `GET /v1/generation?id=...`.
  - `tokens.go`: Deterministic multi-script BPE token estimation and `ContextWindowEstimate` without external vocabulary downloads.
- **`mcp/`**: Streamable-HTTP (`2025-06-18` & `2025-11-25`) MCP Gateway (`gateway.go`, `client.go`, `policy.go`, `types.go`) handling `POST`/`GET` (SSE)/`DELETE`, `Origin` 403, `Content-Type` 415, `Accept` 406, `MCP-Protocol-Version` 400 + negotiation, `Mcp-Session-Id`, `202 Accepted` notifications, and `tools/*`, `resources/*`, & `prompts/*` with `<server>.<name>` namespacing, fail-closed `ToolAuthorizer`/`ToolPolicy`, bounded bodies (2 MiB inbound / 8 MiB upstream), and socket-level SSRF protection.
- **`guardrails/`**: Pluggable pre-call / post-call / streaming evaluation `Pipeline` (`guardrails.go`), deterministic built-in rails (`builtin.go`: `PromptInjectionGuardrail`, `TopicKeywordGuardrail`, `MaxContentLengthGuardrail`), and SSRF-hardened external HTTP/LLM-judge webhooks (`webhook.go`) defaulting to fail-closed (`FailureModeClosed`).
- **`routing/`**:
  - `router.go` & `api.go`: Routing strategies (`StrategyLatency`, `StrategyCost`, `StrategyRoundRobin`, `StrategyLeastConnections`, `StrategyPerformanceBased`, `StrategyAdaptive`), fallback chains, and live `/routing/api/*` controls.
  - `circuit_breaker.go`: Per-endpoint 3-state `CircuitBreakerRegistry` (`BreakerClosed`, `BreakerOpen`, `BreakerHalfOpen`) with configurable thresholds, `open_timeout`, `half_open_max_in_flight`, snapshots, and hot-reload.
  - `hedge.go`: Speculative multi-region `HedgeExecutor` and fractional token-bucket `HedgeBudget` enforcing `max_hedge_rate` cap and instant loser cancellation.
  - `preferences.go`: OpenRouter-grade `ProviderPreferences` (`order`, `only`, `ignore`, `allow_fallbacks`, `sort` string or `{"by", "partition"}`, `require_parameters`, `quantizations`, `preferred_min_throughput`, `preferred_max_latency`, `zdr`, `data_collection`, `max_price` numbers/strings + image/request caps) with fail-closed `ErrNoMatchingProvider`.
  - `variants.go`: OpenRouter model variant suffix parser (`ParseModelVariant`, `ApplyVariantToPreferences`, `VariantReasoningEffort`, `OnlinePreferredModels` for `:nitro`, `:floor`, `:free`, `:thinking`, `:online`, `:exacto` while preserving Ollama/Bedrock tags and `@batch`) and thread-safe hot-reloadable `PresetRegistry` for `@preset/<slug>`.
  - `aliases.go`: Thread-safe, single-hop, cycle-safe `ModelAliasResolver` supporting exact case-insensitive and deterministic `*` glob patterns while preserving variant suffixes.
  - `autorouter.go`: Dynamic 3-tier complexity classifier (`TierFast`, `TierBalanced`, `TierFrontier`) for `ogem/auto` (`openrouter/auto`, `auto`) and free-only meta-router `openrouter/free` (`ogem/free`, `IsFreeAutoModel` / `SelectFreeAutoModel`) with verified Dec 2026 default rankings.
- **`provider/`** (`17 native + 120 compat presets = 137 built-in providers`):
  - 17 native/enterprise `AiEndpoint` implementations: `openai/` (`OpenAI-Organization`/`OpenAI-Project`, Responses/compact/Realtime REST/streaming completions/model delete/extended fine-tuning), `azure/` (Azure OpenAI v1 `/openai/v1/...` + Entra ID Bearer auth + batches/files/completions/image edits/extended fine-tuning), `claude/` (`anthropic-beta`/`anthropic-version` forwarding, `adaptive` thinking, `output_config`, `document` blocks, `5m`/`1h` caching, native `count_tokens` & `/v1/messages/batches*`), `studio/`, `vertex/` (unified Google Vertex AI handling both Gemini/Imagen and Claude-on-Vertex `claude-*` models with full Anthropic thinking/caching/batches/`count_tokens`; `vclaude/` kept as deprecated legacy compatibility package), `bedrock/` (region-aware `us.`/`eu.`/`apac.`/`global.` inference profiles, Claude tool calling & vision, Cohere & Titan embeddings, Nova Canvas & Stability SD3.5 images), `modelgarden/` (`modelgarden.go`: Vertex AI Model Garden MaaS global/regional OpenAI-compat with GCP ADC OAuth2 and `v1`/`v1beta1`), `cohere/` (v2 chat/thinking/vision, `embed-v4.0`, `rerank-v4.0`), `groq/` (Orpheus TTS `/audio/speech` + `reasoning` output), `mistral/` (Magistral reasoning array decode, 9-char `tool_call_id` normalization, `/moderations`, Voxtral `/audio/transcriptions`), `xai/` (Grok image generation/edits & embeddings + penalty stripping), `openrouter/` (embeddings, images, audio transcriptions/speech + attribution header forwarding), `huggingface/` (Inference Providers router `https://router.huggingface.co/v1`), `elevenlabs/` (`elevenlabs.go`: native TTS & `scribe_v2` STT with `xi-api-key` auth), `deepgram/` (`deepgram.go`: native Nova-3 STT & Aura-2 TTS with `Token` auth), `bfl/` (`bfl.go`: native async Black Forest Labs FLUX image generation & FLUX.2/Kontext/Fill editing with regional `*.bfl.ai` polling), `watsonx/` (`watsonx.go`: native IBM watsonx.ai with regional `{region}.ml.cloud.ibm.com` URLs, `space_id`, and 401 IAM retry).
  - **`provider/compat/`**: Unified OpenAI-compatible runtime (`compat.go`), **120 declarative presets** (`presets.go`, incl. `replicate` replacing `cognition`, custom `/chat` for `writer`, raw auth for `assemblyai`, `top_k` rerank for `voyage`) organized into 5 closed `Category` groups (`CategoryEnterprise` 20, `CategoryInference` 54, `CategoryAggregator` 14, `CategoryRegional` 19, `CategoryLocal` 13) with automatic `max_completion_tokens → max_tokens` mapping (`MaxCompletionTokensAsMaxTokens`) and origin/host-suffix-bound ZDR attestation, plus thread-safe multi-account `KeyPool` (`keypool.go`) with per-key 429 exponential cooldowns & automatic failover.
- **`auth/`**: `auth.Gate` fail-closed zero-trust gate, constant-time secret verification, master key, virtual keys with budgets/model scopes, atomic disk persistence (`KEY_STORE_PATH`), RSA PEM JWT loading, `UserRoleResolver`, and OAuth2.
- **`files/`**: `files.Scope` enforces tenant-scoped isolation on uploaded files and fine-tuning jobs.
- **`image/`**: `image.Policy` enforces socket-level SSRF dial-control (blocking private, loopback, link-local, and cloud metadata IPs at connect time), configurable `Timeout` (`IMAGE_TIMEOUT`, default `30s`) and `CacheTTL` (`IMAGE_CACHE_TTL`, default `1h`), and 20 MiB download limits.
- **`security/`**: Multi-level rate limiting, audit logging, and sync + streaming SSE PII redaction (boundary-safe lookahead buffer).
- **`cache/`**: `StrategyExact`, `StrategySemantic` (real embedding similarity), `StrategyToken`, `StrategyHybrid`, `StrategyAdaptive`, gzip payload compression, cache warming, backed by memory or Valkey, plus optional `/cache/api/*`.
- **`cost/`**: Per-model December 2026 frontier pricing across all 137 built-in providers (input, output, cached, reasoning, image incl. BFL FLUX, audio per-minute/per-1K-char incl. ElevenLabs & Deepgram, rerank tokens), 13 self-hosted/local zero-cost engines (`ollama`, `vllm`, `lmstudio`, `sglang`, `llamacpp`, `llamafile`, `docker`, `xinference`, `infinity`, `localai`, `triton`, `oobabooga`, `lemonade`), JSON catalog overrides (`PRICING_FILE`), real-time attribution, and budget enforcement.
- **`monitoring/`**: Prometheus `/metrics` (`prometheus.go`), OpenTelemetry metrics/tracing (`opentelemetry.go`), OTel `gen_ai.*` distributed span instrumentation (`monitoring/tracing.go`), Datadog (`datadog.go`), and latency/overhead tracking.
- **`state/`**: In-memory (single instance) and Valkey (multi-instance HA) state stores.
- **`sdk/`**: Official client SDKs in Go (`sdk/go/`), Python (`sdk/python/`), and JavaScript/TypeScript (`sdk/javascript/`).

### Packaging, Cloud Deploy & CI Infrastructure

- **`scripts/install.sh` & `.goreleaser.yml`**: 1-line POSIX shell binary installer verifying SHA-256 against GoReleaser v2 `checksums.txt` across Linux/macOS (`x86_64`/`arm64`) and Windows archives.
- **1-Click Cloud & Kubernetes**: `render.yaml` (Render Blueprint), `railway.toml` (Railway), `fly.toml` (Fly.io), and `deploy/helm/ogem/` (Helm v2 chart with non-root read-only rootfs `UID 10001`, `/healthz` + `/readyz`, Prometheus scrape annotations, `autoDiscover: true`).
- **`Dockerfile`**: Multi-stage build using `golang:1.26-alpine` (`CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" ./cmd/`) onto minimal `alpine:3.22`, running as non-root `ogem` (UID `10001`) with built-in `/healthz` `HEALTHCHECK`.
- **`docker-compose.yml`**: Ready-to-run 3-service stack combining `ogem`, `valkey/valkey:8-alpine` (`--appendonly yes` with healthcheck), and `prom/prometheus:latest` scraping `/metrics` via `deploy/prometheus.yml`.
- **`.github/workflows/ci.yml`**: Uses modern GitHub Actions (`actions/checkout@v7`, `actions/setup-go@v7`, `actions/cache@v6`, `actions/upload-artifact@v7`) and `golangci/golangci-lint-action@v9` (`v2.15`), plus `gosec@v2.29.0`, `gofmt` check, static build, parallel `go test -p=8 -race -coverprofile=coverage.out`, and benchmark artifacts.

### Configuration & Hot-Reload

Top-level YAML keys in `config.yaml` (all overrideable via environment variables):
- Core, Discovery & Auth: `port`, `auto_discover` (`AUTO_DISCOVER`), `detect_local` (`DETECT_LOCAL`), `retry_interval`, `ping_interval`, `shutdown_timeout`, `request_timeout`, `allow_unauthenticated` (`ALLOW_UNAUTHENTICATED`), `enable_virtual_keys`, `key_store_path` (`KEY_STORE_PATH`), `valkey_endpoint` (`VALKEY_ENDPOINT`), `allowed_origins` (`CORS_ALLOWED_ORIGINS`), `pricing_file` (`PRICING_FILE`), `file_storage_dir` (`FILE_STORAGE_DIR`)
- Multimodal & Providers: `image_timeout` (`IMAGE_TIMEOUT`), `image_cache_ttl` (`IMAGE_CACHE_TTL`), `openai_organization` (`OPENAI_ORG_ID` / `OPENAI_ORGANIZATION`), `openai_project` (`OPENAI_PROJECT_ID` / `OPENAI_PROJECT`), `model_garden_project` (`MODEL_GARDEN_PROJECT`), `model_garden_region` (`MODEL_GARDEN_REGION`), `modelgarden_api_version` (`MODELGARDEN_API_VERSION`), `watsonx_space_id` (`WATSONX_SPACE_ID`), native media/enterprise env vars (`ELEVENLABS_*`, `DEEPGRAM_*`, `BFL_*`, `WATSONX_*`), universal `<PROVIDER>_API_KEY`/`<PROVIDER>_API_KEYS`/`<PROVIDER>_BASE_URL` multi-account `KeyPool` convention across all 137 providers, `provider_api_keys`, `provider_base_urls`, `providers`, `model_aliases`, `presets`, `fallback_models`
- Routing & Resilience: `hedge` (`enabled`, `delay`, `max_hedge_rate`, `adaptive`), `circuit_breaker` (`enabled`, `failure_threshold`, `success_threshold`, `open_timeout`, `half_open_max_in_flight`), `auto_router` (`fast_models`, `balanced_models`, `frontier_models`)
- Guardrails & MCP: `guardrails` (`enabled`, `block_prompt_injection`, `blocked_keywords`, `max_input_chars`, `max_output_chars`, `webhook_url`, `webhook_timeout`, `failure_mode`), `mcp_servers` (`name`, `url`, `headers`, `timeout`, `enabled`, `allow_private_networks`)
- Realtime, OTel & APIs: `enable_realtime` (`ENABLE_REALTIME`), `realtime_upstream_url` (`REALTIME_UPSTREAM_URL`), `realtime_allowed_origins` (`REALTIME_ALLOWED_ORIGINS`), `enable_otel_tracing` (`ENABLE_OTEL_TRACING`), `otel_endpoint` (`OTEL_EXPORTER_OTLP_ENDPOINT`), `otel_service_name` (`OTEL_SERVICE_NAME`), `otel_insecure` (`OTEL_INSECURE`), `enable_tenancy_api` (`ENABLE_TENANCY_API`), `enable_cache_api` (`ENABLE_CACHE_API`)

Reload configuration atomically without downtime via `SIGHUP` or `POST /admin/api/reload`.

### December 2026 Frontier Model Families

- **OpenAI**: `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.6`, `gpt-5.4`, `gpt-5.4-mini`, `gpt-5.4-nano`, `text-embedding-3-large`, `text-embedding-3-small`, `gpt-image-1.5`, `gpt-4o-transcribe`, `gpt-4o-mini-tts`, `omni-moderation-latest`
- **Anthropic**: `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-opus-4-8`, `claude-sonnet-4-6`, `claude-haiku-4-5`
- **Google Gemini / Vertex / Model Garden**: `gemini-4-carbon`, `gemini-4-argon`, `gemini-4-neon`, `gemini-4-hydrogen`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`, `gemini-embedding-2`, `gemini-nano-banana-2.1`, `imagen-4.0-generate-001`, `meta/llama-4-scout-17b-16e-instruct-maas`, `deepseek-ai/deepseek-v3.2-maas`, `qwen/qwen3.8-27b-maas`
- **xAI**: `grok-4.7`, `grok-4.6`, `grok-4.20-reasoning`, `grok-4.20-non-reasoning`, `grok-code-fast`, `grok-imagine-image`
- **Mistral**: `mistral-large-4-0`, `mistral-medium-3-5`, `mistral-small-2603`, `codestral-latest`, `magistral-*`, `mistral-moderation-latest`, `voxtral-mini-latest`
- **Cohere**: `command-a-plus-05-2026`, `command-a-03-2025`, `command-a-reasoning-08-2025`, `embed-v4.0`, `rerank-v4.0-pro`, `rerank-v4.0-fast`
- **Groq & Open-Weight / Compat Presets**: `openai/gpt-oss-120b`, `openai/gpt-oss-20b`, `qwen/qwen3.8-27b`, `whisper-large-v3-turbo`, `canopylabs/orpheus-v1-english`, `deepseek-chat`, `deepseek-reasoner`, `sonar-pro`, `sonar-reasoning-pro`, `kimi-k2.5`, `glm-5`, `solar-pro2`, `MiniMax-M1`, `palmyra-x5`, `jamba-large`, `mercury-coder-small`, `nova-2-lite-v1`, `doubao-1.5-pro-32k`, `hunyuan-turbo`, `voyage-4-lite`, `jina-embeddings-v4`, `llama4:scout`
- **Native Media & IBM Enterprise**: `eleven_multilingual_v2`, `eleven_flash_v2_5`, `scribe_v2` (ElevenLabs), `nova-3`, `aura-2-thalia-en` (Deepgram), `flux-2-pro`, `flux-2-max`, `flux-pro-1.1`, `flux-pro-1.1-ultra`, `flux-kontext-pro`, `flux-pro-1.0-fill`, `flux-dev` (Black Forest Labs), `ibm/granite-4-h-small`, `ibm/granite-3-8b-instruct` (IBM watsonx.ai)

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
- Never bypass `auth.Gate`, `files.Scope`, `image.Policy`, `mcp.ToolPolicy`, or `guardrails.Pipeline` SSRF/fail-closed controls.
- Always use constant-time comparisons (`crypto/subtle`) for API keys and master secrets.
- Always enforce route-appropriate HTTP body limits (`64 KiB` / `1 MiB` / `32 MiB`) before decoding JSON/multipart payloads.
- Always return OpenAI-standard JSON error envelopes (`{"error": {"message", "type", "param", "code"}}`), or native Gemini/JSON-RPC error envelopes on `/v1beta/*` and `/v1/mcp`, rather than plain text errors.

### Rate Limiting Priority
Rate limits (RPM and total TPM = input + output tokens) apply in order of specificity:
1. Virtual key limits
2. Tenant limits
3. Model / provider quota limits
4. Global system limits

### Default Region Behavior
The `default` region in `config.yaml` is a template copied into all concrete regions. It is not a routable region itself; at least one concrete region (e.g., `us-central1`) must be defined.

### Valkey vs. Redis
Ogem uses **Valkey** (the open-source Redis-compatible fork) for optional distributed HA deployments because Redis moved away from an OSI-approved open-source license. Single-node deployments need no external database at all when using `KEY_STORE_PATH`.

## Testing Guidelines

- Always run tests with `-race` (`go test -race ./...`).
- Unit tests should mock external dependencies (provider APIs, Valkey, MCP/guardrail webhooks, remote HTTP via `httptest.NewServer`).
- Verify SSRF blocks (image, MCP, guardrail webhooks), fail-closed auth & routing defaults, body size caps, tenant isolation, circuit breaker transitions, KeyPool 429 rotation, Gemini/Anthropic/Responses translation, SSE streaming/PII lookahead boundaries, and atomic hot-reload concurrency under `-race`.
- Target 80%+ test coverage on core packages.
