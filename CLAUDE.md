# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Ogem is a production-ready AI gateway written in **Go 1.26+** that compiles to a single static binary (~25 MB RAM, <20 ms startup, zero Python/Postgres/Prisma overhead). It provides a **3-way universal inbound API** (OpenAI + `/api/v1/*` OpenRouter drop-in routes + LiteLLM Proxy drop-in endpoints + HTTP & WebSocket `/v1/responses` and `/backend-api/codex/responses` + `/v1/realtime` WS/REST, native **Anthropic Messages API** + Vertex AI batches, and native **Google Gemini `v1beta`/`v1` API**), **Native Cloud SDK Passthroughs** (`/bedrock/*` SigV4 + EventStream, `/vertex_ai/*` ADC, `/vertex_ai/live` & `/v1beta/live` bidirectional WS), **Specialized Data-Plane APIs** (Vector Stores & RAG `/v1/vector_stores*` + `/v1/rag/*`, Videos `/v1/videos*`, OCR `/v1/ocr`, Search `/v1/search`, Versioned Prompts `/v1/prompts*` + chat `prompt_id` resolution, Evals `/v1/evals*`), an **Enterprise MCP Gateway** (`2025-06-18` & `2025-11-25`, OAuth 2.1 RFC 9728/8414/7591 PKCE S256, 5 two-legged upstream auth modes, legacy HTTP+SSE `/v1/mcp/sse` + `/v1/mcp/messages`, `stdio` subprocesses, named `X-MCP-Toolset` toolsets, per-tool metering, BM25 `ogem_search_tools`), an **A2A Agent-to-Agent Proxy & Registry** (`/.well-known/agent.json`, `/a2a/{id}/*`, `/v1/agents*`, HTTP 423 kill-switch, 5 bridges), **Enterprise Identity & Secret Managers** (SCIM v2 `/scim/v2/*`, pure-Go exc-c14n SAML 2.0 SP `/auth/saml/*`, OIDC SSO, 5-role RBAC, Vault/AWS/GCP/Azure/Conjur `secrets/`), **5 turnkey Guardrail adapters** (`presidio`, `lakera`, `azure_content_safety`, `openai_moderation`, `bedrock_guardrail`) with 6 execution modes (`pre_call`, `during_call`, `post_call`, `logging_only`, `pre_mcp_call`, `post_mcp_call`) and hierarchical `PolicyRouter`, **FinOps & Observability sinks** (GCS, CNCF FOCUS 1.0, HMAC webhook fan-out, Braintrust, Helicone, PostHog, Arize Phoenix, Langfuse, ClickHouse, S3-JSONL, Datadog, OTel), plus a React 19 Workbench & RBAC Admin Control Plane (`/#/admin` with SAML SSO + lazy-loaded **Enterprise** tab) and embedded zero-dep **`/admin`** console.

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
go test -race ./cmd ./gateway ./server ./admin ./auth ./secrets ./routing ./protocol ./mcp ./a2a ./guardrails ./passthrough ./enterpriseapi ./monitoring ./migrate ./provider/compat ./provider/modelgarden ./provider/elevenlabs ./provider/deepgram ./provider/bfl ./provider/watsonx ./security ./cache ./cost ./config ./sdk/go/...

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
2. **Fail-Closed Auth Gate & Enterprise Identity (`auth/`, `secrets/`)**: `auth.Gate` verifies virtual keys, master keys (`OPEN_GEMINI_API_KEY`), OIDC/SAML session cookies, and RSA/HMAC JWTs in constant time, alongside 5-role RBAC, pure-Go SAML 2.0 SP (`auth/saml.go`, exc-c14n XMLDSig + XSW/replay defense), and RFC 7643/7644 SCIM v2 provisioning (`auth/scim.go`, automatic session revocation + virtual key blocking on deactivate/delete). `secrets/` resolves `secret://...` and `${secret:...}` startup config references and optionally mirrors virtual keys across Vault, AWS, GCP, Azure, and Conjur. Accepts `Authorization: Bearer`, `x-api-key`, `x-litellm-api-key`, and `API-KEY` in strict precedence order. Denies all unauthenticated traffic unless `ALLOW_UNAUTHENTICATED=true` is explicitly set.
3. **Multi-Tenancy & Scoped Resources (`tenancy/`, `files/`, `store/`)**: Persists `Organizations -> Teams -> Users -> Virtual Keys`, batched `SpendLogs`, hash-chained `AuditLogs`, SCIM tokens, MCP servers, guardrail policies, A2A agents, vector stores, video jobs, versioned prompts, and evals in pure-Go SQLite (WAL) or PostgreSQL (`pgx/v5`), while enforcing tenant isolation via `files.Scope`.
4. **Security, Enterprise Guardrails & SSRF Defense (`security/`, `guardrails/`, `image/`, `utils/safenet/`)**: Per-key/tenant rate limiting, audit logging, sync + streaming SSE PII redaction, hierarchical `guardrails.PolicyRouter` (`global -> org -> team -> key`) supporting 6 execution modes (`pre_call`, `during_call` parallel execution + instant upstream cancel, `post_call`, `logging_only` shadow mode, `pre_mcp_call`, `post_mcp_call`), built-in rails, `ContentFilter`, webhooks, and 5 turnkey adapters (`presidio`, `lakera`, `azure_content_safety`, `openai_moderation`, `bedrock_guardrail`), plus unified socket-level `utils/safenet` SSRF dial-control across all outbound clients.
5. **3-Way Protocol Translation, Cloud Passthroughs & Specialized APIs (`protocol/`, `passthrough/`, `enterpriseapi/`)**: Translates between canonical OpenAI schemas and Anthropic Messages (`/v1/messages`, `adaptive` thinking, `output_config`, `document` blocks, `/v1/messages/batches*` + Vertex AI batches), Google Gemini `v1beta`/`v1`, OpenAI Responses (HTTP + WebSocket `/v1/responses` & `/backend-api/codex/responses`), and `/v1/realtime` WS/REST. Also serves native Cloud SDK passthroughs (`/bedrock/*` SigV4 + EventStream, `/vertex_ai/*` ADC, `/vertex_ai/live` & `/v1beta/live` bidirectional WS) and specialized data-plane APIs (`/v1/vector_stores*`, `/v1/rag/{ingest,query}`, `/v1/videos*`, `/v1/ocr`, `/v1/search`, `/v1/prompts*` + chat `prompt_id` expansion, `/v1/evals*`).
6. **Enterprise MCP Gateway & A2A Proxy (`mcp/`, `a2a/`)**: Aggregates Streamable-HTTP (`2025-06-18` & `2025-11-25`), legacy HTTP+SSE (`/v1/mcp/sse`, `/v1/mcp/messages`), and subprocess `stdio` MCP servers with MCP OAuth 2.1 (`/.well-known/oauth-*`, `/v1/mcp/oauth/{register,authorize,token}`), 5 two-legged upstream auth modes, named `X-MCP-Toolset` toolsets, per-tool cost metering, `pre_mcp_call`/`post_mcp_call` guardrails, BM25 `ogem_search_tools`, and dynamic `/admin/api/mcp/servers` CRUD. `a2a/` serves `/.well-known/agent*.json`, `/a2a/{id}/*`, `/v1/agents*` + `/admin/api/agents*`, HTTP 423 kill-switch (`/kill` & `/resume`), fail-closed RBAC, `X-A2A-*` identity headers, guardrails, SpendLogs, and 5 bridges (`a2a`, `vertex_agent`, `bedrock_agentcore`, `langgraph`, `azure_foundry`).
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
  - `config.go` & `enterprise.go`: YAML loader (`CONFIG_SOURCE` local or remote HTTPS up to `10 MiB`), env overlays (`OGEM_SCIM_*`, `OGEM_SAML_*`, `OGEM_SECRET_MANAGER_*`), `ResolveConfigSecrets` (`secret://...` / `${secret:...}`), and `Config.Redacted()` secret masking across all enterprise structs.
  - `autoconfig.go` (`DiscoverConfig`, `AutoDiscoverOptions`, `DetectedProvider`): Zero-config scanner across all 17 native/enterprise providers and 120 compat presets (with universal `<PROVIDER>_API_KEYS` multi-account detection), bounded `250ms` concurrent local engine prober (Ollama, LM Studio, vLLM, SGLang), and automatic synthesis of Dec 2026 catalogs, `auto_router`, and cross-provider `fallback_models`.
- **`server/`**: Decomposed HTTP handlers and middleware (`enterprise_wiring.go`, `saml_handlers.go`, `control_plane_handlers.go`, `oidc_handlers.go`, `chat_handlers.go`, `gateway_handlers.go`) covering:
  - OpenAI APIs (every `/v1/*` data-plane route also aliased at `/api/v1/*` for OpenRouter drop-in compatibility): `/v1/chat/completions` (incl. versioned `prompt_id`/`prompt_version`/`prompt_variables`), `/v1/responses` & `/backend-api/codex/responses` (HTTP + WS, `/cancel`, `/input_items`, `/input_tokens`, `/compact`), `/v1/completions`, `/v1/embeddings`, `/v1/images/{generations,edits}`, `/v1/audio/{transcriptions,translations,speech}`, `/v1/moderations`, `/v1/files`, `/v1/fine_tuning/jobs`, `/v1/batches`, `/v1/models`, `/v1/providers`, `/v1/rerank`, `/v1/tokens/count`, `/v1/realtime` (WS + REST)
  - Native Anthropic & Google Gemini APIs: `/v1/messages`, `/v1/messages/count_tokens`, `/v1/messages/batches*` (+ Vertex AI batches), `/v1beta/models*` & `/v1/models/{model}:{action}`
  - Enterprise MCP, A2A, Cloud Passthroughs & Specialized APIs: `/v1/mcp`, `/v1/mcp/tools`, `/v1/mcp/sse`, `/v1/mcp/messages`, `/.well-known/oauth-protected-resource*`, `/.well-known/oauth-authorization-server`, `/v1/mcp/oauth/{register,authorize,token}`, `/.well-known/agent*.json`, `/a2a/{id}/*`, `/v1/agents*`, `/bedrock/*`, `/vertex_ai/*`, `/vertex_ai/live`, `/v1beta/live`, `/v1/vector_stores*`, `/v1/rag/{ingest,query}`, `/v1/videos*`, `/v1/ocr`, `/v1/search`, `/v1/prompts*`, `/v1/evals*`
  - Identity, Operational & RBAC Control-Plane APIs: `/auth/{config,login,callback,me,logout}`, `/auth/saml/{metadata,login,acs}`, `/scim/v2/*`, `/healthz`, `/readyz`, `/health`, `/metrics`, `/admin`, `/admin/api/*` (incl. `keys*`, `orgs*`, `teams*`, `users*`, `spend/*`, `audit/*`, `diagnostics/*`, `pricing/*`, `routing/*`, `payload-rules`, `oauth-pool/*`, `secrets/status`, `scim/tokens*`, `guardrails*`, `mcp/{servers*,toolsets}`, `agents*`, `prompts*`, `evals*`, `vector_stores*`, `reload`, `stats`, `providers`, `accounts`), `/v1/routing/*`, `/v1/alerts/status`, optional `/tenants*`, `/cache/*`
  - In-Process Embedding Hooks (`server/embed.go`): `RegisterEndpoint` (preserved across `Reload(ctx)`), direct zero-socket `ChatCompletion`, and typed channel-based `ChatCompletionStream` on `ModelProxy`
- **`protocol/`**:
  - `anthropic.go`: Bidirectional Anthropic Messages API ↔ OpenAI translation, SSE stream conversion, `adaptive` thinking, `thinking` `signature` & `redacted_thinking` round-trip, `output_config`, `document` blocks, `tool_result.is_error` & multimodal content, `5m`/`1h` caching, and token counting.
  - `responses.go`: OpenAI `/v1/responses` polymorphic input (`string` or item array), tool calling, reasoning config, streaming translation, `/cancel`, `/input_items`, `/input_tokens`, and `/compact`.
  - `gemini.go`: Native Google Generative Language `v1beta`/`v1` translator (`ParseGeminiModelAction`, ProtoJSON `camelCase` + `snake_case`, `?alt=sse` vs JSON array streaming, `thinkingLevel`/`thoughtSignature`, `responseJsonSchema`, `googleSearch`/`codeExecution`/`urlContext`, `:countTokens`, `:embedContent`, `:batchEmbedContents`, `:predict`, paginated `GET /v1beta/models[/{model}]`).
  - `realtime.go`: Fail-closed bidirectional WebSocket proxy (`RealtimeProxy`) for `/v1/realtime` with browser `Sec-WebSocket-Protocol` subprotocol negotiation, `model`/`call_id`/`intent=transcription` support, origin allowlist validation, bounded frame sizes (default 4 MiB), keepalive pings, and atomic session stats.
  - `transforms.go`: OpenRouter-style `ApplyMiddleOutTransform` context compression preserving leading system instructions, first user turn, and the largest contiguous suffix of recent atomic turns.
  - `response_store.go`: Bounded, tenant-isolated FIFO + TTL `ResponseStore` backing stateful `previous_response_id`, `GET/DELETE /v1/responses/{id}`, and `GET /v1/generation?id=...`.
  - `tokens.go`: Deterministic multi-script BPE token estimation and `ContextWindowEstimate` without external vocabulary downloads.
- **`mcp/`**: Enterprise MCP Gateway (`gateway.go`, `client.go`, `policy.go`, `types.go`, `oauth.go`, `transports.go`, `enterprise.go`) supporting Streamable-HTTP (`2025-06-18` & `2025-11-25`), legacy HTTP+SSE (`/v1/mcp/sse`, `/v1/mcp/messages`), subprocess `stdio` transport, MCP OAuth 2.1 (`OAuthServer`, RFC 9728/8414/7591 DCR, PKCE S256), 5 two-legged upstream auth modes (`static`, `bearer`, `oauth2_client_credentials`, `caller_passthrough`, `byok`), named toolsets (`X-MCP-Toolset`), per-tool cost metering, `pre_mcp_call`/`post_mcp_call` guardrails, BM25 virtual `ogem_search_tools`, fail-closed `ToolPolicy`, and SSRF protection.
- **`a2a/`**: A2A v0.2.5 Agent-to-Agent Protocol Proxy & Registry (`gateway.go`, `bridges.go`, `types.go`) exposing `/.well-known/agent*.json`, `/a2a/{id}/*`, `/v1/agents*`, HTTP 423 emergency kill-switch (`/kill`, `/resume`), fail-closed org/team/key RBAC, verified `X-A2A-*` identity headers, guardrails, SpendLogs metering, and 5 bridges (`a2a`, `vertex_agent`, `bedrock_agentcore`, `langgraph`, `azure_foundry`).
- **`guardrails/`**: Pluggable evaluation `Pipeline` (`guardrails.go`), hierarchical `PolicyRouter` (`global -> org -> team -> key`) & 6 execution modes (`modes.go`: `pre_call`, `during_call` parallel execution + upstream cancel, `post_call`, `logging_only` shadow mode, `pre_mcp_call`, `post_mcp_call`), built-in rails (`builtin.go`), webhooks (`webhook.go`), and 5 turnkey adapters: `presidio.go` (Microsoft Presidio), `lakera.go` (Lakera Guard v2), `azure_content_safety.go` (Azure AI Content Safety & Prompt Shields), `openai_moderation.go` (OpenAI Moderation), and `bedrock_guardrail.go` (AWS Bedrock Guardrails SigV4).
- **`secrets/`**: SSRF-hardened external & cloud secret managers (`secrets.go`, `resolver.go`, `vault.go`, `aws.go`, `gcp.go`, `azure.go`, `conjur.go`) supporting HashiCorp Vault KV v1/v2 (+ AppRole), AWS Secrets Manager (SigV4), GCP Secret Manager (ADC), Azure Key Vault (Entra ID / IMDS), and CyberArk Conjur, with TTL caching, `secret://...` / `${secret:...}` startup config resolution, and optional `VirtualKeyMirror` (`store_virtual_keys: true`).
- **`passthrough/`**: Native Cloud SDK passthrough handlers (`bedrock.go`, `vertex.go`, `live_ws.go`, `common.go`) serving `/bedrock/*` (SigV4 + AWS EventStream binary usage/cost extraction), `/vertex_ai/*` (ADC + JSON/SSE usage/cost), and bidirectional Live WebSockets (`/vertex_ai/live`, `/v1beta/live`).
- **`enterpriseapi/`**: Specialized enterprise data-plane APIs (`vector_rag.go`, `videos.go`, `ocr.go`, `search.go`, `prompts_evals.go`, `types.go`) serving `/v1/vector_stores*` + `/v1/rag/{ingest,query}`, `/v1/videos*` (Sora/Veo/Runway/fal), `/v1/ocr` (Mistral + Vision-LLM fallback), `/v1/search` (Perplexity/Tavily/Exa/Brave/Gemini), `/v1/prompts*` (+ chat `prompt_id`/`prompt_version`/`prompt_variables`), and `/v1/evals*` (deterministic + LLM-as-a-Judge graders).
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
- **`auth/`**: `auth.Gate` fail-closed zero-trust gate, constant-time secret verification, master key, virtual keys with budgets/model scopes, 5-role RBAC (`rbac.go`), OIDC PKCE S256 SSO (`oidc.go`), pure-Go SAML 2.0 SP (`saml.go`, exc-c14n XMLDSig + XSW & replay defense), RFC 7643/7644 SCIM v2 provisioning (`scim.go`), atomic disk persistence (`KEY_STORE_PATH`), RSA/HMAC JWT (`jwt.go`), and SQL/Valkey key managers.
- **`files/`**: `files.Scope` enforces tenant-scoped isolation on uploaded files and fine-tuning jobs.
- **`image/`**: `image.Policy` enforces socket-level SSRF dial-control (blocking private, loopback, link-local, and cloud metadata IPs at connect time), configurable `Timeout` (`IMAGE_TIMEOUT`, default `30s`) and `CacheTTL` (`IMAGE_CACHE_TTL`, default `1h`), and 20 MiB download limits.
- **`security/`**: Multi-level rate limiting, SHA-256 hash-chained audit logging + SIEM sinks, AES-256-GCM & KMS envelope encryption, `SessionManager`, `ContentFilter`, and sync + streaming SSE PII redaction.
- **`cache/`**: `StrategyExact`, `StrategySemantic` (real embedding similarity), `StrategyToken`, `StrategyHybrid`, `StrategyAdaptive`, SSE stream replay cache, embeddings cache, gzip payload compression, cache warming, backed by memory or Valkey, plus optional `/cache/api/*`.
- **`cost/`**: Per-model December 2026 frontier pricing across all 137 built-in providers (input, output, cached, reasoning, image incl. BFL FLUX, audio per-minute/per-1K-char incl. ElevenLabs & Deepgram, rerank tokens), 13 self-hosted/local zero-cost engines (`ollama`, `vllm`, `lmstudio`, `sglang`, `llamacpp`, `llamafile`, `docker`, `xinference`, `infinity`, `localai`, `triton`, `oobabooga`, `lemonade`), JSON catalog overrides (`PRICING_FILE`), scheduled SSRF-safe `remote_pricing` sync, real-time attribution, and budget enforcement.
- **`monitoring/`**: Prometheus `/metrics` (`prometheus.go`), OpenTelemetry metrics/tracing (`opentelemetry.go`, `tracing.go`), Datadog (`datadog.go`), and non-blocking batched async exporters (`exporters.go`, `enterprise_sinks.go`: Langfuse, ClickHouse, S3-JSONL, GCS JSONL/gzip, CNCF FinOps FOCUS 1.0 JSONL/CSV, Multi-Subscriber HMAC Webhook Fan-out, Braintrust, Helicone, PostHog `$ai_generation`, Arize Phoenix OTLP OpenInference).
- **`web/backoffice/`**: Pre-compressed (`<100 KiB` Brotli/Gzip) React 19 Workbench & RBAC Admin Control Plane (`/#/admin`) featuring OIDC + SAML 2.0 SSO buttons on `LoginGate` and a lazy-loaded **Enterprise** tab (`EnterprisePanel.tsx`: SCIM tokens, SAML/Secret Manager status, Guardrails CRUD, MCP Servers/Toolsets CRUD, A2A Agents Registry & Kill-Switch).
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
- Guardrails, MCP & A2A: `guardrails` (`enabled`, `block_prompt_injection`, `blocked_keywords`, `max_input_chars`, `max_output_chars`, `webhook_url`, `webhook_timeout`, `failure_mode`), `guardrail_policies` (`name`, `kind`, `mode`, `scope_org_id`, `scope_team_id`, `scope_key_id`, `enabled`, `config`), `mcp_servers` (`name`, `transport`, `url`, `command`, `args`, `env`, `headers`, `auth`, `timeout`, `enabled`, `allow_private_networks`), `mcp_oauth`, `mcp_enterprise` (`toolsets`, `tool_costs`, `enable_tool_search`), `a2a` (`enabled`, `base_url`, `allow_private_networks`, `agents`)
- Enterprise Identity, Secrets, Passthroughs & Data-Plane APIs: `oidc`, `saml` (`OGEM_SAML_*`), `scim` (`OGEM_SCIM_*`), `secret_manager` (`OGEM_SECRET_MANAGER_*`), `cloud_passthrough` (`bedrock`, `vertex`, `live_ws`), `videos`, `ocr`, `search`, `monitoring` (`datadog`, `opentelemetry`, `langfuse`, `clickhouse`, `s3_jsonl`, `gcs`, `focus`, `webhook_fanout`, `braintrust`, `helicone`, `posthog`, `arize_phoenix`)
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
