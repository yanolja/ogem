[← Back to README](../README.md)

# Protocols & APIs

Ogem exposes a **3-way universal inbound API** (OpenAI + `/api/v1/*` OpenRouter drop-in routes + LiteLLM Proxy drop-in routes + WebSocket Responses `/v1/responses` & `/backend-api/codex/responses`, native Anthropic Messages, and native Google Gemini `v1beta`/`v1`), an **Enterprise MCP Gateway** (`2025-06-18` & `2025-11-25`, OAuth 2.1, legacy HTTP+SSE, `stdio`, toolsets, BM25 tool search), an **A2A Agent-to-Agent Proxy & Registry** (`/.well-known/agent.json`, `/a2a/{id}/*`, `/v1/agents*`, 5 cloud/agent bridges), **Native Cloud SDK Passthroughs** (`/bedrock/*`, `/vertex_ai/*`, `/vertex_ai/live`, `/v1beta/live`), **Specialized Data-Plane APIs** (Vector Stores & RAG, Videos, OCR, Search, Versioned Prompts, Evals), **Enterprise Identity** (SCIM v2 `/scim/v2/*` & SAML 2.0 SP `/auth/saml/*`), **OpenRouter-compatible discovery, attribution & credits** (`GET /api/v1/key`, `GET /v1/generation`, `GET /v1/auth/key`, `GET /v1/credits`), a full RBAC-protected **`/admin/api/*` Enterprise Control Plane**, an OpenRouter-grade React 19 Workbench & Admin UI (`/#/admin` with SAML SSO + lazy-loaded **Enterprise** tab), and an embedded zero-dep **`/admin`** console. Any client, SDK, or coding agent can call Ogem in its native protocol and route transparently to any configured backend provider.

---

## 1. OpenAI API Surface

All data-plane OpenAI endpoints accept `Authorization: Bearer <key>`, falling back in order to `x-api-key: <key>`, LiteLLM's `x-litellm-api-key: <key>`, and **`API-KEY: <key>`** (as API gateways that inject a service key send it) when preceding headers are absent. Every endpoint returns OpenAI-standard JSON error envelopes (`{"error": {"message", "type", "param", "code"}}`). Every `/v1/*` data-plane endpoint is also natively aliased under **`/api/v1/*`** so OpenRouter clients can switch to Ogem by changing only the base host (`https://openrouter.ai/api/v1` → `http://localhost:8080/api/v1`).

> **Routing, Session & Billing Request Headers:** Inference routes accept `X-Ogem-Tags` / `x-litellm-tags` (comma-separated endpoint routing tags), `X-Session-ID` / `X-Ogem-Session-ID` (HRW/Valkey sticky routing), the `caller_id_headers` (caller attribution for multi-caller 4xx burst alerting), and `X-Ogem-Usage-Metadata` (configurable `usage_callback.metadata_header`; JSON metadata forwarded into async `usage_callback` billing payloads).

### Endpoint Matrix

| Endpoint | Methods | Capabilities & Notes |
|---|---|---|
| `/v1/chat/completions` | `POST` | Sync & real SSE streaming, multimodal `image_url` (with shared `image.Budget` & SSRF dial-control), extended thinking/reasoning, prompt caching (`cached_tokens`, `cache_creation_tokens`, `5m`/`1h` TTLs), tool/function calling, versioned prompt resolution (`prompt_id`, `prompt_version`, `prompt_variables` against `/v1/prompts`), glob `model_aliases`, declarative `residency_groups`, model variant suffixes (`:nitro`, `:floor`, `:fast`, `:free`, `:thinking`, `:online`, `:exacto`), `openrouter/free` / `ogem/free` free meta-router, `@preset/<name>` presets, `HTTP-Referer` / `X-Title` / `X-OpenRouter-Title` / `X-OpenRouter-Categories` attribution headers, OpenRouter `reasoning`, `plugins`, `models` / `provider` / `transforms` extensions (automatically stripped before upstream dispatch via `StripGatewayExtensions`), and `usage.cost` / `usage.cost_details` reporting. Also served at `/api/v1/chat/completions` and root alias `/chat/completions`. |
| `/v1/responses` & `/backend-api/codex/responses` | `POST`, `GET` (WebSocket) | Stateful OpenAI Responses API supporting polymorphic `input` (`string` or item array), `instructions` kept separate from durable history, `text.format` (`text`, `json_object`, `json_schema`), flat & nested `tool_choice`, reasoning config, `response.incomplete` SSE emission with `incomplete_details`, native OpenAI passthrough, O(N) delta `previous_response_id` chaining, and **WebSocket upgrade** (`enable_responses_ws: true`) on both `/v1/responses` and `/backend-api/codex/responses` (direct upstream WS relay + automatic WS-to-HTTP/SSE bridge failover). Also served at root alias `/responses`. |
| `/v1/responses/{id}` | `GET`, `DELETE` | Retrieve or delete stored responses from the bounded, tenant-isolated `ResponseStore` (in-memory FIFO + TTL with per-owner/global byte memory caps, or multi-replica Valkey `StateResponseStore` with cycle/depth/tenant enforcement). |
| `/v1/responses/{id}/cancel` | `POST` | Cancel an in-progress or background Responses API execution (tenant-scoped). |
| `/v1/responses/{id}/input_items` | `GET` | List stored input items for a previous response (`limit`, `order`, `after`, `before` pagination; tenant-scoped). |
| `/v1/responses/input_tokens` | `POST` | Count input tokens for a Responses API payload (`model`, `input`, `instructions`, `tools`, `previous_response_id`). |
| `/v1/responses/compact` | `POST` | Compact a long Responses conversation history into an encrypted/summarized compacted context window (native OpenAI passthrough or gateway compaction). |
| `/v1/completions` | `POST` | Legacy text completions with both synchronous JSON responses and native SSE streaming (`stream: true`, `text_completion` chunks). Also served at root alias `/completions`. |
| `/v1/embeddings` | `POST` | Full OpenAI wire unions: scalar string, `[]string`, or token-ID array (`[]int` / `[][]int`) inputs, and `float` or IEEE-754 little-endian `base64` output vectors across OpenAI, Azure OpenAI, Gemini (`gemini-embedding-2`), Cohere (`embed-v4.0`), AWS Bedrock (Titan v1/v2 & Cohere), xAI, Mistral (`output_dimension`), OpenRouter, HuggingFace, IBM watsonx.ai, Voyage (`voyage-4-lite`), Jina (`jina-embeddings-v4`), and local engines. Also served at root alias `/embeddings`. |
| `/v1/images/generations` | `POST` | Image generation (`gpt-image-1.5`, Azure OpenAI, Black Forest Labs FLUX `flux-2-pro` / `flux-pro-1.1` / `flux-pro-1.1-ultra` / `flux-kontext-pro` / `flux-dev`, xAI `grok-imagine-image`, `gemini-nano-banana-2.1`, `imagen-4.0-generate-001`, Bedrock Nova Canvas & Stability SD3.5, OpenRouter, HuggingFace). |
| `/v1/images/edits` | `POST` | Multipart image editing supporting `gpt-image-1.5` and multi-image `image[]` arrays (plus `mask`, `background`, `quality`, `input_fidelity`, `output_format`, `output_compression`) across OpenAI, Azure OpenAI, xAI (`grok-imagine-image`), and Black Forest Labs FLUX.2 / Kontext / Pro Fill. |
| `/v1/audio/transcriptions` | `POST` | Speech-to-text transcription (`gpt-4o-transcribe`, Azure OpenAI, Deepgram `nova-3`, ElevenLabs `scribe_v2`, Mistral Voxtral `voxtral-mini-latest`, Groq `whisper-large-v3-turbo`, OpenRouter, HuggingFace) supporting `json`, `verbose_json`, `diarized_json`, and plain-text `text` / `srt` / `vtt` response formats, plus `timestamp_granularities[]`, `include[]`, and `chunking_strategy`. |
| `/v1/audio/translations` | `POST` | Audio translation to English text (`json`, `verbose_json`, `text`, `srt`, `vtt`). |
| `/v1/audio/speech` | `POST` | Text-to-speech synthesis across OpenAI (`gpt-4o-mini-tts` with `instructions` and `stream_format`), Azure OpenAI, ElevenLabs (`eleven_multilingual_v2` / `eleven_flash_v2_5`), Deepgram (`aura-2-thalia-en`), Groq Orpheus (`canopylabs/orpheus-v1-english`), OpenRouter, and HuggingFace. |
| `/v1/moderations` | `POST` | Content safety moderation supporting text and multimodal inputs (`omni-moderation-latest` text + `image_url` parts) on OpenAI, Azure OpenAI v1, Mistral (`mistral-moderation-latest`), **AWS Bedrock** (`ApplyGuardrail` via `BEDROCK_GUARDRAIL_ID` or `guardrail:<id>:<version>`), and **HuggingFace** (`ModerateContent`). |
| `/v1/files` & `/v1/files/{id}[/content]` | `POST`, `GET`, `DELETE` | Tenant-isolated file upload, listing with query parameters (`purpose`, `limit`, `order`, `after` cursor pagination), metadata retrieval, content download, and deletion enforced by `files.Scope`. Accepted purposes: `fine-tune`, `assistants`, `batch`, `vision`, `user_data`, `evals`, `assistants_output`, `fine-tune-results`. |
| `/v1/fine_tuning/jobs` & `/v1/fine_tuning/jobs/{id}[/{cancel,events,checkpoints,pause,resume}]` | `POST`, `GET` | Tenant-scoped fine-tuning job creation, listing, retrieval, cancellation (`POST .../cancel`), event listing (`GET .../events`), checkpoint listing (`GET .../checkpoints`), and job pausing/resuming (`POST .../pause`, `POST .../resume`). |
| `/v1/batches` & `/v1/batches/{id}[/cancel]` | `POST`, `GET` | Async batch lifecycle with durable upstream file staging (`output_file_id` and `error_file_id` staged back into the caller's tenant-scoped local file namespace) on OpenAI and Azure OpenAI. Also see inline `@batch` routing in [Routing & Reliability](routing-and-reliability.md). |
| `/v1/rerank` | `POST` | Cross-encoder document reranking (Cohere `rerank-v4.0-pro` / `rerank-v4.0-fast`, Together, Voyage with `top_k`, Jina). Also served at LiteLLM root alias `POST /rerank`. |
| `/v1/models` & `/v1/models/{id}` | `GET`, `DELETE` | Tenant-filtered catalog of configured models and context/pricing metadata (returns Anthropic-native model format when `anthropic-version` header is present), plus `DELETE /v1/models/{id}` to remove fine-tuned/custom models on supporting providers. Also served at root alias `GET /models`. |
| `/v1/providers` | `GET` | Discovery catalog of all 137 built-in providers (17 native/enterprise + 120 `provider/compat` presets) and custom endpoints, with category, capabilities, env var hints, ZDR attestation, and live configured state. Supports `?category=<native\|enterprise\|inference\|aggregator\|regional\|local\|custom>` and `?configured=true\|false` filters. |
| `/v1/tokens/count` | `POST` | Deterministic multi-script BPE token counting with `context_window`, `remaining_tokens`, and `exceeds_window` reporting (zero external vocabulary downloads). |
| `/v1/cost/estimate` | `POST` | Unauthenticated, rate-limited pre-flight USD cost estimation. |
| `/v1/realtime` | `GET` (WebSocket) | Fail-closed GA bidirectional WebSocket proxy for voice/realtime agents (`ENABLE_REALTIME=true`), accepting `model`, `call_id`, or `intent=transcription` and browser `Sec-WebSocket-Protocol` authentication. |
| `/v1/realtime/{client_secrets,sessions,transcription_sessions,calls}` | `POST` | OpenAI Realtime REST endpoints for minting ephemeral client secrets (`client_secrets`), creating Realtime/transcription sessions (`sessions`, `transcription_sessions`), and establishing WebRTC/SIP calls (`calls`). |

### GA WebSocket Realtime Proxy (`/v1/realtime`) & REST Endpoints

Ogem's `RealtimeProxy` implements the GA Realtime WebSocket handshake by default (without requiring a client `OpenAI-Beta` header), alongside OpenAI Realtime REST endpoints:

- **Pre-Upgrade Authorization & Browser Auth**: Supports `Authorization: Bearer <key>`, `x-api-key`, `x-litellm-api-key`, and browser `Sec-WebSocket-Protocol` authentication (`realtime` subprotocol negotiation with `openai-insecure-api-key.<token>`). Virtual-key and tenant model allowlists are validated before dialing upstream or upgrading the socket, and the upstream `model` query parameter is unconditionally bound to the authorized model (also forwarding `call_id` and `intent=transcription` when specified).
- **Realtime REST Surfaces**: Proxies `POST /v1/realtime/client_secrets`, `POST /v1/realtime/sessions`, `POST /v1/realtime/transcription_sessions`, and `POST /v1/realtime/calls` to supporting upstream Realtime endpoints (`provider.RealtimeRESTEndpoint`) while keeping upstream API keys isolated on the gateway.
- **Origin & Header Hardening**: Browser origins are checked against `realtime_allowed_origins` (`REALTIME_ALLOWED_ORIGINS`); custom upstream headers can be injected via `realtime_headers` in `config.yaml` (redacted from startup logs).
- **Frame Bounds & Keepalives**: Enforces bounded frame sizes (default 4 MiB) and periodic ping/pong keepalives, clearing HTTP read/write deadlines before hijacking the connection.
- **Usage Settlement (`UsageHook`)**: Inspects `response.done` events and fires a non-blocking `UsageHook` to settle real input/output/cached/audio tokens, USD cost, and tenant/key quotas asynchronously.

### WebSocket Responses API (`/v1/responses` & `/backend-api/codex/responses`)

Enable WebSocket Responses sessions for Codex CLI and stateful low-latency agents via `enable_responses_ws: true` (`OGEM_ENABLE_RESPONSES_WS=true`):

- **Dual Execution Modes (`direct` + `http_bridge`)**:
  - When `responses_ws_upstream_url` (`OGEM_RESPONSES_WS_UPSTREAM_URL`) is configured, Ogem first dials the upstream WebSocket (`direct` mode) with SSRF-safe socket dial control (`utils/safenet`) and streams JSON frames bidirectionally.
  - When no upstream WS URL is set, or when the direct upstream fails to dial or emits a retryable initial overload error during `StreamBootstrapBuffering`, Ogem transparently fails over to `http_bridge` mode, executing each `response.create` turn through the full HTTP/SSE routing pipeline and translating canonical stream chunks into Responses API WebSocket events (`response.created`, `response.output_text.delta`, `response.completed`).
- **Auto-Chained Turns & Multi-Turn Persistence**: Automatically propagates the session's previous completed response ID across consecutive `response.create` events when `previous_response_id` is omitted (preserving explicit IDs when provided) and loads conversation history from the tenant-isolated `ResponseStore`.
- **Auth, Bounds & Settlement**: Fails closed without credentials (accepts `Authorization: Bearer`, `x-api-key`, `x-litellm-api-key`, `API-KEY`, or `Sec-WebSocket-Protocol` `openai-insecure-api-key.<token>`), validates browser `Origin` against `allowed_origins`/`realtime_allowed_origins` (same-origin fail-closed default), bounds frames at `4 MiB` with `30s` ping/pong keepalives, and settles usage asynchronously from `response.completed` / `response.incomplete` events.

### OpenAI Chat Completions & Stateful Responses Examples

```bash
# Chat Completions
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-astra",
    "messages": [
      {"role": "user", "content": "Explain speculative multi-region hedging in two sentences."}
    ]
  }'

# Stateful Responses API (turn 1 with structured text.format)
RESP_ID=$(curl -s http://localhost:8080/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "gpt-6.2-sol",
    "instructions": "Respond concisely with technical precision.",
    "input": "List three benefits of 3-state circuit breakers.",
    "text": {"format": {"type": "text"}}
  }' | jq -r '.id')

# Stateful follow-up via previous_response_id delta chain
curl http://localhost:8080/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d "{
    \"model\": \"gpt-6.2-sol\",
    \"previous_response_id\": \"$RESP_ID\",
    \"input\": \"Now summarize the second benefit in one line.\"
  }"

# Retrieve or delete stored response
curl http://localhost:8080/v1/responses/"$RESP_ID" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
curl -X DELETE http://localhost:8080/v1/responses/"$RESP_ID" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Discover built-in and active providers (optional ?category=... & ?configured=true)
curl "http://localhost:8080/v1/providers?configured=true" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
```

---

## 2. Native Anthropic Messages API

Ogem natively speaks the Anthropic Messages protocol as a drop-in replacement for **Claude Code** and official Anthropic SDKs via `ANTHROPIC_BASE_URL`:

- **`POST /v1/messages`**: Sync and SSE streaming (`message_start`, `content_block_start`, `content_block_delta`, `content_block_stop`, `message_delta`, `message_stop`) with full extended thinking, system prompts, and tool calling.
- **`POST /v1/messages/count_tokens`**: Native Anthropic upstream token counting (`provider.AnthropicTokenCounter` on `claude` and `vertex`, including legacy alias `vclaude`, forwarding `anthropic-beta`) with deterministic local BPE fallback across other providers.
- **`/v1/messages/batches*`**: Full Anthropic Message Batches CRUD and streaming results: `POST /v1/messages/batches`, `GET /v1/messages/batches`, `GET /v1/messages/batches/{id}`, `POST /v1/messages/batches/{id}/cancel`, `DELETE /v1/messages/batches/{id}`, and `GET /v1/messages/batches/{id}/results` (JSONL stream).
  - **Vertex AI Batch Prediction Backend (`vertex_batch`)**: When `vertex_batch.enabled: true` (or `OGEM_VERTEX_BATCH_BUCKET` is set), batches targeting Claude-on-Vertex (`region`, default `us-east5`) or Gemini-on-Vertex (`gemini_region`, default `global`) execute over pure-Go GCS JSONL + Vertex AI `batchPredictionJobs` with `msgbatch_vtx_`-prefixed batch IDs and atomic GCS `ifGenerationMatch=0` single-billing (`batches/{batchID}/billed`) at Vertex's 50% batch discount rate. Native Anthropic and Vertex-backed batches coexist transparently in `GET /v1/messages/batches`.
- **Anthropic-Native `GET /v1/models` & `GET /v1/models/{id}`**: When the `anthropic-version` header is present, Ogem serves Anthropic's native model listing/object format (`type: "model"`, `display_name`, `created_at`, `first_id`/`last_id`/`has_more`).
- **Headers & Authentication**: Accepts `x-api-key`, `Authorization: Bearer`, `x-litellm-api-key`, or `API-KEY`. Forwards client `anthropic-beta` and `anthropic-version` headers to upstream Claude/Vertex AI Claude endpoints and returns Anthropic's `request-id` response header.
- **Extended Thinking, Structured Output & Content Blocks**:
  - Supports `thinking.type: "adaptive"` (with optional `display`) alongside `"enabled"` (`budget_tokens`) and `"disabled"`, preserving `thinking` `signature` and `redacted_thinking` (`data`) blocks faithfully across multi-turn conversations.
  - Supports `output_config` (`effort` and structured output `format` JSON Schema).
  - Supports `document` content blocks (base64 PDF, plain text, URL, and Files API `file_id`) and `tool_result` blocks with `is_error` and multimodal nested content (text, images, documents).
  - Supports `5m` and `1h` ephemeral prompt caching (`cache_control: {"type": "ephemeral", "ttl": "5m"|"1h"}`) on messages, system blocks, tool definitions, and top-level `cache_control`, with granular `ephemeral_5m_input_tokens` and `ephemeral_1h_input_tokens` usage reporting.
- **Cross-Provider Routing**: Routes transparently to **any** configured backend (Anthropic `claude`, Vertex AI (`vertex`; legacy alias `vclaude`), AWS `bedrock`, OpenAI, Gemini, DeepSeek, xAI, Mistral, Groq, etc.).

```bash
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

curl http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: $OPEN_GEMINI_API_KEY" \
  -H "anthropic-version: 2023-06-01" \
  -H "anthropic-beta: prompt-caching-2024-07-31" \
  -d '{
    "model": "claude-sonnet-5-5",
    "max_tokens": 1024,
    "thinking": {"type": "adaptive"},
    "output_config": {"effort": "medium"},
    "cache_control": {"type": "ephemeral", "ttl": "1h"},
    "messages": [
      {"role": "user", "content": "Hello from the native Anthropic Messages API!"}
    ]
  }'
```

---

## 3. Native Google Gemini API (`v1beta` & `v1`)

Ogem natively implements the Google Generative Language `v1beta` and `v1` protocols as a drop-in replacement for **Gemini CLI** and Google GenAI SDKs via `GOOGLE_GEMINI_BASE_URL`:

- `POST /v1beta/models/{model}:generateContent` (and `POST /v1/models/{model}:generateContent`)
- `POST /v1beta/models/{model}:streamGenerateContent` (and `POST /v1/models/{model}:streamGenerateContent`): emits SSE `data:` frames when `?alt=sse` is set, or Gemini's default streaming JSON array (`[ {...}, {...} ]`) when `?alt=sse` is omitted
- `POST /v1beta/models/{model}:countTokens` (and `POST /v1/models/{model}:countTokens`)
- `POST /v1beta/models/{model}:embedContent` & `POST /v1beta/models/{model}:batchEmbedContents` (and `/v1/models/{model}:{action}`)
- `POST /v1beta/models/{model}:predict` (and `POST /v1/models/{model}:predict`): Imagen image generation returning `predictions[].bytesBase64Encoded`
- `GET /v1beta/models` (tenant-filtered catalog with `pageSize` / `pageToken` / `nextPageToken` pagination) and `GET /v1beta/models/{model}` (single-model metadata)

**Protocol Fidelity & Auth**:
- Accepts `x-goog-api-key`, `?key=<api_key>` query parameter, `Authorization: Bearer`, or `x-litellm-api-key`.
- **ProtoJSON Dual-Case Parsing**: Accepts both `camelCase` and `snake_case` keys (`systemInstruction`/`system_instruction`, `generationConfig`/`generation_config`, `thinkingConfig`/`thinking_config`, `responseJsonSchema`/`response_json_schema`, etc.) without mutating nested user payloads (`functionCall.args`, `functionResponse.response`, or JSON Schemas).
- **Thinking, Structured Output & Built-In Tools**: Preserves native `contents`, `systemInstruction`, `generationConfig`, `thinkingConfig` (`thinkingBudget`, `thinkingLevel`, `includeThoughts`), `responseJsonSchema` alongside `responseSchema`/`responseMimeType`, built-in `googleSearch` / `codeExecution` / `urlContext` tools alongside `functionDeclarations` (`parameters` & `parametersJsonSchema`), explicit `safetySettings` forwarding (never silently overridden to `BLOCK_NONE`), and base64 `thoughtSignature` preservation across both sync and streaming turns.
- Supports cross-provider routing; for example, `/v1beta/models/claude-sonnet-5-5:generateContent` routes a Gemini client directly to Claude through the full guardrails, circuit-breaker, and hedging pipeline.

```bash
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080"
export GEMINI_API_KEY="$OPEN_GEMINI_API_KEY"

# Synchronous generateContent (supports both camelCase and snake_case ProtoJSON)
curl "http://localhost:8080/v1beta/models/gemini-3.8-flash:generateContent" \
  -H "Content-Type: application/json" \
  -H "x-goog-api-key: $OPEN_GEMINI_API_KEY" \
  -d '{
    "contents": [
      {"role": "user", "parts": [{"text": "Summarize Gemini v1beta routing in Ogem."}]}
    ],
    "generationConfig": {
      "maxOutputTokens": 256,
      "thinkingConfig": {"thinkingLevel": "low", "includeThoughts": true}
    }
  }'

# Streaming SSE (:streamGenerateContent?alt=sse; omit ?alt=sse for JSON array streaming)
curl -N "http://localhost:8080/v1beta/models/gemini-4-carbon:streamGenerateContent?alt=sse" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "contents": [
      {"role": "user", "parts": [{"text": "Write a concise Go benchmark tip."}]}
    ]
  }'
```

---

## 4. Enterprise MCP Gateway (`/v1/mcp*` & OAuth 2.1)

Ogem aggregates upstream Streamable-HTTP and local subprocess `stdio` Model Context Protocol (MCP) servers behind a single authenticated gateway compliant with the **`2025-06-18`** and **`2025-11-25`** Streamable HTTP specifications (plus backwards-compatible `2025-03-26` and legacy HTTP+SSE), with `<server>.<name>` namespacing for tools and prompts:

- **Streamable HTTP Transport (`/v1/mcp`)**:
  - `POST /v1/mcp`: JSON-RPC 2.0 requests, notifications, and client responses. Enforces `Content-Type: application/json` (**`415 Unsupported Media Type`** otherwise) and `Accept` header compatibility with `application/json` or `text/event-stream` (**`406 Not Acceptable`** otherwise). Returns **`202 Accepted`** (empty body) for JSON-RPC notifications (no `id`) and client responses.
  - `GET /v1/mcp`: Server-initiated SSE stream requiring `Accept: text/event-stream` (**`406 Not Acceptable`** otherwise), sending periodic keepalives and closing automatically on session termination or shutdown.
  - `DELETE /v1/mcp`: Explicit inbound session termination using `Mcp-Session-Id` (`204 No Content`, or `400`/`404` for missing/unknown sessions).
  - **Protocol & Origin Validation**: Validates `Origin` headers against configured allowed origins (or same-host/loopback equivalence when unset), returning **`403 Forbidden`** to prevent DNS rebinding. Negotiates `MCP-Protocol-Version` on `initialize` (defaulting to `2025-11-25`) and rejects unsupported or duplicate `MCP-Protocol-Version` headers with **`400 Bad Request`**. Issues per-caller isolated **`Mcp-Session-Id`** tokens (LRU + TTL bounded; `404` on unknown/expired/foreign sessions, with automatic `404` re-initialization on upstream clients).
- **Legacy HTTP+SSE & Local Subprocess `stdio` Transports**:
  - **Legacy HTTP+SSE**: `GET /v1/mcp/sse` opens an SSE stream emitting the initial `event: endpoint` frame targeting `POST /v1/mcp/messages?sessionId=...` for older MCP clients.
  - **Subprocess `stdio` (`transport: "stdio"`)**: Launches local newline-delimited JSON-RPC MCP servers (`command`, `args`, `env`) managed cleanly with bounded shutdown timeouts alongside Streamable-HTTP servers (`transport: "http"`, default).
- **MCP OAuth 2.1 Authorization Server (`mcp_oauth`)**:
  - Discovery & Registration: `GET /.well-known/oauth-protected-resource`, `GET /.well-known/oauth-protected-resource/v1/mcp` (RFC 9728), `GET /.well-known/oauth-authorization-server` (RFC 8414), and `POST /v1/mcp/oauth/register` (RFC 7591 Dynamic Client Registration; disableable via `disable_dynamic_registration: true`).
  - Token Flow: `GET /v1/mcp/oauth/authorize` (PKCE S256) and `POST /v1/mcp/oauth/token` (`authorization_code` with PKCE S256 verification, `refresh_token` rotation, and `client_credentials` grant). `/v1/mcp*` routes authenticate either standard Ogem API keys or signed MCP OAuth 2.1 Bearer tokens (`ogem_at_...`), emitting RFC 9728 `WWW-Authenticate` challenges on unauthorized calls.
- **Two-Legged Upstream Authentication (`mcp_servers[].auth`)**:
  - Supports 5 per-server modes: `static` (custom `headers`), `bearer` (static `token`), `oauth2_client_credentials` (SSRF-hardened cached token exchange via `token_url`, `client_id`, `client_secret`, `scopes`, `audience`), `caller_passthrough` (forwards caller Bearer token), and `byok` (reads per-server caller header `X-MCP-Server-Auth-{serverName}`).
- **Enterprise MCP Extensions (`mcp_enterprise`) & Dynamic Admin CRUD**:
  - **Named Toolsets (`X-MCP-Toolset`)**: Restrict exposed and callable tools per request by passing `X-MCP-Toolset: <name>` (or comma-separated toolsets configured under `mcp_enterprise.toolsets`; inspect via `GET /admin/api/mcp/toolsets`).
  - **Per-Tool Cost Metering**: Configure `mcp_enterprise.tool_costs` (USD per invocation) to emit durable `SpendLogs` (`provider: "mcp:<server>"`, `model: "<tool>"`), async telemetry exports, and `usage_callback` billing events on every `tools/call`.
  - **MCP Guardrails**: Evaluates `pre_mcp_call` guardrails on tool arguments before dispatch and `post_mcp_call` guardrails on tool outputs before returning to the caller.
  - **BM25 Virtual Tool Search**: Enable `mcp_enterprise.enable_tool_search: true` to register the built-in `ogem_search_tools` virtual tool, allowing agents to query large tool catalogs with BM25 ranking without blowing up context windows.
  - **Dynamic Server Registry**: Add, list, and remove upstream MCP servers at runtime via `GET`/`POST /admin/api/mcp/servers` and `DELETE /admin/api/mcp/servers/{name}` (persisted in SQL storage when configured).
- **Full MCP Primitives**:
  - **`tools/*`**: `tools/list` and `tools/call` (`<server>.<tool>` namespacing, preserving `title`, `outputSchema`, and `annotations`).
  - **`resources/*`**: `resources/list`, `resources/templates/list`, and `resources/read` (with linear-time RFC 6570 URI-template resolution).
  - **`prompts/*`**: `prompts/list` and `prompts/get` (`<server>.<prompt>` namespacing).
  - **`GET /v1/mcp/tools`**: REST convenience catalog filtered by caller identity and active `X-MCP-Toolset`.
- **Fail-Closed Access Control & SSRF Hardening**: All tools, resources, and prompts are enforced by `mcp.ToolPolicy`. Virtual keys are denied by default unless `metadata.allowed_tools` explicitly permits the tool, resource, prompt, or server pattern. Socket-level SSRF dial-control blocks private, loopback, link-local, and cloud metadata IPs unless `allow_private_networks: true` is explicitly set per server. Strict same-origin redirects and bounded payloads (2 MiB inbound / 8 MiB upstream) apply to all upstream calls.

```bash
# List authorized namespaced tools (REST)
curl http://localhost:8080/v1/mcp/tools \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Initialize Streamable HTTP session (2025-11-25 / 2025-06-18)
curl -i http://localhost:8080/v1/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "MCP-Protocol-Version: 2025-11-25" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {"protocolVersion": "2025-11-25", "clientInfo": {"name": "demo", "version": "1.0"}}
  }'

# Invoke a namespaced tool via JSON-RPC 2.0 Streamable HTTP
curl http://localhost:8080/v1/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json" \
  -H "MCP-Protocol-Version: 2025-11-25" \
  -H "Mcp-Session-Id: $MCP_SESSION_ID" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "jsonrpc": "2.0",
    "id": 2,
    "method": "tools/call",
    "params": {
      "name": "docs.search",
      "arguments": {"query": "circuit breaker open_timeout"}
    }
  }'
```

---

## 5. OpenRouter Drop-In API (`/api/v1/*`), Attribution & Credits

Every `/v1/*` OpenAI & OpenRouter route is mounted at **`/api/v1/*`** so existing OpenRouter apps, SDKs, and CLIs work by changing only the base host (`https://openrouter.ai/api/v1` → `http://localhost:8080/api/v1`):

- **`GET /api/v1/key`** (plus `GET /v1/auth/key` and `/api/v1/auth/key`): Returns the caller's non-secret key metadata, role, allowed models, rate/budget limits, remaining budget, and spend summary.
- **`GET /api/v1/models`**: OpenRouter-compatible model catalog returning per-token decimal string pricing (e.g., `"0.0000025"`), context lengths, and architecture metadata, with `?zdr=true` and `?output_modalities=<modality>` filters.
- **`GET /api/v1/models/count`**: Returns total matching model count (`{"data": {"count": ...}}`).
- **`GET /api/v1/models/{author}/{slug}/endpoints`**: Lists candidate provider endpoints serving `{author}/{slug}` with per-endpoint pricing, context length, and capability metadata.
- **`GET /api/v1/endpoints/zdr`**: Lists all Zero Data Retention endpoints currently available on the gateway.
- **`GET /api/v1/embeddings/models`**: Lists configured embedding models in OpenRouter catalog format.
- **`GET /v1/generation?id=<gen_id>`** (and `/api/v1/generation?id=<gen_id>`): Tenant-isolated lookup returning the OpenRouter-compatible `{"data": {...}}` envelope with provider, region, model, prompt/completion/cached/reasoning token breakdown, total latency, proxy overhead, cache status, and exact USD cost.
- **`GET /v1/credits`** (and `/api/v1/credits`): Returns the caller's credit/budget totals and cumulative USD spend in OpenRouter's `{"data": {"total_credits": ..., "total_usage": ...}}` format.
- **`GET /v1/providers`** (and `/api/v1/providers`): Supports `?category=native|custom` alongside `enterprise|inference|aggregator|regional|local`, plus `?configured=true|false`.
- **Attribution Headers**: Accepts `HTTP-Referer`, `X-Title`, **`X-OpenRouter-Title`**, and **`X-OpenRouter-Categories`** on inference requests, recording them in generation telemetry and forwarding them upstream to OpenRouter.
- **Extensions, Variants & Free Meta-Router**: Supports OpenRouter `reasoning` (`effort`, `max_tokens`, `exclude`, `enabled`), `plugins` (`web`, `file-parser`, etc.), `:exacto` & `:fast` (alongside `:nitro`, `:floor`, `:free`, `:thinking`, `:online`), `openrouter/free` / `ogem/free` free meta-routing, `@preset/<name>` presets, and `usage.cost` / `usage.cost_details` on inference responses (see [Routing & Reliability](routing-and-reliability.md) and [1-Click Switch & Migration](migration.md)).

```bash
# Inspect caller key metadata, OpenRouter models (ZDR only), and ZDR endpoints
curl http://localhost:8080/api/v1/key \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
curl "http://localhost:8080/api/v1/models?zdr=true" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
curl http://localhost:8080/api/v1/endpoints/zdr \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Look up generation attribution & credit balance
curl "http://localhost:8080/api/v1/generation?id=chatcmpl-..." \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
curl http://localhost:8080/api/v1/credits \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
```

---

## 6. LiteLLM Proxy Drop-In Routes

Existing LiteLLM Proxy clients, SDKs, and Kubernetes probes work directly against Ogem without client rewrites, including LiteLLM's **`x-litellm-api-key`** authentication header (accepted as a fallback when both `Authorization` and `x-api-key` are omitted):

| Route | Method | Auth | Behavior |
|---|---|---|---|
| `/health/liveliness` | `GET` | Public | LiteLLM liveness probe (equivalent to `/healthz`). |
| `/health/readiness` | `GET` | Public | LiteLLM readiness probe checking provider/Valkey state (equivalent to `/readyz`). |
| `/rerank` | `POST` | Data-plane | Root-level document reranking alias mapping to `/v1/rerank`. |
| `/model/info` & `/v1/model/info` | `GET` | Data-plane | Returns LiteLLM-format model catalog with `model_name`, `litellm_params`, `model_info` context limits, capabilities, and per-token pricing. |
| `/key/info` | `GET` | Data-plane | Returns caller virtual-key metadata, spend, budget, rate limits, and allowed models. |
| `/key/generate` | `POST` | Master key | Issues a new scoped virtual key (LiteLLM drop-in alias for `POST /v1/keys`). |
| `/spend/calculate` | `POST` | Data-plane | Computes exact USD cost for a `model` and token/usage breakdown using Ogem's active pricing catalog. |
| `/utils/token_counter` | `POST` | Data-plane | Deterministic multi-script BPE token count for `messages`, `prompt`/`text`, and `tools` (alias for `/v1/tokens/count`). |
| `/chat/completions`, `/completions`, `/embeddings`, `/models`, `/responses` | `POST` / `GET` | Data-plane | Root-level unprefixed aliases mapping directly onto their `/v1/*` equivalents for LiteLLM clients configured without `/v1`. |

---

## 7. Config-Defined Generic HTTP Pass-Through Routes (`passthrough_routes`)

Expose arbitrary upstream HTTP APIs (OCR, rerankers, media APIs, internal AI microservices) through Ogem's authentication, SSRF protection, metering, billing callback, and operational alerting pipeline using `passthrough_routes` in [`config.yaml`](configuration.md#1-annotated-configyaml-reference):

- **Longest-Prefix Matching & Route Safety**: Mounted on the data-plane mux without ever clobbering canonical Ogem routes; enforces `allowed_methods` (default `GET`, `POST`, `PUT`, `PATCH`, `DELETE`), optional `strip_prefix`, and bounded 32 MiB request bodies.
- **Credential Isolation & Upstream Key Injection**: Authenticates inbound callers via Ogem's `auth.Gate`, strips inbound caller credentials (`Authorization`, `x-api-key`, `x-litellm-api-key`, `API-KEY`, `Cookie`) and RFC 9110 hop-by-hop headers, then injects upstream secrets from `api_key_env` using `api_key_header` (default `"Authorization"`) + `api_key_prefix` (default `"Bearer "` for Authorization) plus optional `extra_headers`.
- **SSRF & Transport Resilience**: Validates `target_url` and redirects with socket-level SSRF dial-control (`allow_private_networks: false` default) and same-origin redirect enforcement. Automatically performs a **single retry on stale keep-alive disconnects** (`io.EOF`, `ErrUnexpectedEOF`, `ECONNRESET`, `EPIPE`) before response headers arrive (`retry_on_disconnect: true` by default; never retries context cancellations or deadlines).

---

## 8. Operational Alerting Endpoints

| Endpoint | Method | Auth | Behavior |
|---|---|---|---|
| `/v1/alerts/status` | `GET` | Master key (`Authorization: Bearer`, zero CORS) | Returns operational alerting snapshot: `enabled`, `recent_alerts` (newest-first, up to 50), `active_episodes` (live failure/latency episodes), and `counters` (`fired`, `suppressed`, `webhook_errors`). See [Security & Operations](security-and-operations.md). |

```bash
# Inspect live operational alerts and active failure/latency episodes (master-key guarded)
curl http://localhost:8080/v1/alerts/status \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

```

---

## 9. Virtual Key Lifecycle, RBAC Admin Control Plane (`/admin/api/*`) & Workbench UI

Ogem ships with two complementary administrative UIs backed by a unified **RBAC-protected Enterprise Control Plane** (zero CORS headers, `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`):

- **React 19 Workbench & RBAC Admin Control Plane (`ui_dir` / `OGEM_UI_DIR`, `/#/admin`)**: OpenRouter-grade multi-model Workbench and permission-scoped Admin UI with both OIDC and **SAML 2.0 SSO** buttons on `LoginGate` (driven by `GET /auth/config`), Virtual Keys CRUD + grace-period rotation/block/reset, Organizations/Teams/Users + forced session revocation, Durable Spend & Tamper-Evident Audit Hash-Chain Verifier, Operations (Pricing Sync, Routing Cooldowns, Credential Pools, Payload Rules, Wire Diagnostics Spool, Consumer OAuth Pool), and a lazy-loaded **Enterprise** tab (SCIM v2 tokens, SAML & Secret Manager status, Guardrails CRUD, MCP Servers/Toolsets CRUD, and A2A Agents Registry & 1-click Kill-Switch). Served directly by Ogem with build-time **Brotli (`.br`) / Gzip (`.gz`) pre-compression** (`<100 KiB` initial transfer) and strict SPA prefix isolation.
- **Zero-Dependency Embedded Console (`GET /admin`)**: Always available in the standalone binary (strict CSP, master key held strictly in browser memory) for quick Overview, Keys, 137 Providers Explorer, and API Playground workflows.

### Authentication & RBAC Enforcement on Control-Plane Routes

Control-plane endpoints authorize callers strictly in order: (1) **Master API key** (`OPEN_GEMINI_API_KEY` / `MASTER_API_KEY`) -> `platform_admin`, (2) **Active Virtual Key** -> evaluated against its RBAC role (`service_account` by default, denying admin writes), or (3) **Verified OIDC or SAML 2.0 Browser Session Cookie** (`/auth/login` or `/auth/saml/login`, mapped via `group_role_mapping` / `admin_emails`, with strict same-origin / `Sec-Fetch-Site` CSRF enforcement on all `POST`/`PUT`/`PATCH`/`DELETE` requests). See [Security & Operations](security-and-operations.md) for the full 5-role x 15-permission RBAC matrix.

### Virtual Key Lifecycle (`/v1/keys/*` & `/admin/api/keys/*`)

All key lifecycle operations are exposed identically under both `/v1/keys` (when `enable_virtual_keys: true`) and `/admin/api/keys`:

| Endpoint | Method | Permission | Behavior |
|---|---|---|---|
| `/v1/keys` · `/admin/api/keys` | `GET` | `keys:read` | List masked virtual keys (supports `?org_id=`, `?team_id=`, `?user_id=` filters). |
| `/v1/keys` · `/admin/api/keys` | `POST` | `keys:write` | Issue a scoped virtual key (models, `max_rpm`, `max_tpm`, `budget`, `budget_duration`, `soft_budget_pct`, `org_id`, `team_id`, `user_id`, `expires_at`, `metadata`). Returns the raw key secret once. |
| `/v1/keys/{id}` · `/admin/api/keys/{id}` | `GET` | `keys:read` (or self) | Fetch masked key details and usage stats (a key may inspect itself). |
| `/v1/keys/{id}` · `/admin/api/keys/{id}` | `PUT`, `PATCH` | `keys:write` | Update mutable key limits, allowed models, active state, or metadata. |
| `/v1/keys/{id}` · `/admin/api/keys/{id}` | `DELETE` | `keys:write` | Permanently revoke/delete a virtual key (`204 No Content`). |
| `/v1/keys/{id}/rotate` · `/admin/api/keys/{id}/rotate` | `POST` | `keys:write` | Mint a new secret for `{id}` with an optional overlap window (`{"grace_period": "1h"}` or `{"grace_period_seconds": 3600}`). Returns the new raw key secret once. |
| `/v1/keys/{id}/block` · `/admin/api/keys/{id}/block` | `POST` | `keys:write` | Immediately suspend `{id}` with an optional `{"reason": "..."}`. |
| `/v1/keys/{id}/unblock` · `/admin/api/keys/{id}/unblock` | `POST` | `keys:write` | Re-enable a blocked key. |
| `/v1/keys/{id}/reset-budget` · `/admin/api/keys/{id}/reset-budget` | `POST` | `keys:write` | Reset accumulated budget spend for `{id}` immediately. |

### Enterprise Control-Plane Endpoints (`/admin/api/*` & `/auth/*`)

| Endpoint | Methods | Permission | Purpose |
|---|---|---|---|
| `/admin/api/stats`, `/admin/api/providers`, `/admin/api/accounts` | `GET` | `providers:read` / Admin | Runtime KPIs, 137-provider catalog, and live `KeyPool` healthy/cooling counts. |
| `/admin/api/reload` | `POST` | `config:reload` | Trigger atomic zero-downtime configuration hot-reload. |
| `/admin/api/orgs` · `/admin/api/orgs/{id}` | `GET`, `POST`, `PUT`, `PATCH`, `DELETE` | `orgs:read` / `orgs:write` | Organizations CRUD with budget, allowed models, status, and metadata (supports `?status=`, `?q=`, `?limit=`, `?offset=`). |
| `/admin/api/teams` · `/admin/api/teams/{id}` | `GET`, `POST`, `PUT`, `PATCH`, `DELETE` | `teams:read` / `teams:write` | Teams CRUD scoped to organizations with `budget_usd`, `max_rpm`, `max_tpm`, and `allowed_models` (`?org_id=`, `?status=`, `?q=`). |
| `/admin/api/users` · `/admin/api/users/{id}` | `GET`, `POST`, `PUT`, `PATCH`, `DELETE` | `users:read` / `users:write` | Users CRUD with RBAC `role`, `sso_sub`, org/team assignment, and per-user budgets (`?org_id=`, `?team_id=`, `?role=`, `?status=`, `?q=`). |
| `/admin/api/users/{id}/sessions` | `DELETE` | `users:write` | Force-revoke all active server-side sessions for user `{id}` (and linked `sso_sub`) via `SessionManager`. |
| `/admin/api/spend/logs` | `GET` | `spend:read` | Query durable SQL `SpendLogs` (or gracefully fall back to the in-memory activity ring when SQL DB is off). Filters: `start`, `end` (RFC3339 or `YYYY-MM-DD`), `org_id`, `team_id`, `user_id`, `key_id`, `provider`, `model`, `status_code`, `cache_hit`, `limit`, `offset`. |
| `/admin/api/spend/aggregate` | `GET` | `spend:read` | Aggregate requests, errors, cache hits, tokens, average latency, and USD cost with `?group_by=day\|model\|provider\|key\|org\|team\|user`. |
| `/admin/api/audit/logs` | `GET` | `audit:read` | Query durable tamper-evident SQL `AuditLogs` (`start`, `end`, `event_type`, `category`, `severity`, `actor_id`, `actor_email`, `action`, `resource_type`, `resource_id`, `org_id`, `team_id`, `request_id`, `result`). |
| `/admin/api/audit/verify` | `GET` | `audit:read` | Walk the entire SQL `audit_logs` table and verify every SHA-256 `prev_hash` → `entry_hash` link for cryptographic tamper evidence. |
| `/admin/api/diagnostics/spool` · `/admin/api/diagnostics/spool/{request_id}` | `GET`, `DELETE` | `diagnostics:read` (`DELETE`: `config:reload`) | List (`?limit=`, `?status=`), inspect full redacted wire capture by `{request_id}`, delete one capture, or purge the spool. |
| `/admin/api/pricing/status` · `/admin/api/pricing/sync` | `GET` · `POST` | `providers:read` · `config:reload` | Inspect scheduled remote LiteLLM pricing sync state (`etag`, `model_count`, `last_sync_time`) or trigger an immediate on-demand sync. |
| `/admin/api/routing/cooldowns` · `/admin/api/routing/cooldowns/clear` | `GET` · `POST` | `providers:read` · `config:reload` | Inspect active model-scoped and account-level cooldown snapshots or clear all/filtered cooldowns (`{"provider": "...", "region": "...", "model": "..."}`). |
| `/admin/api/routing/credentials` | `GET` | `providers:read` | Inspect masked `provider_credentials` pool snapshots (masked API keys, proxy URLs, weights, priorities, active cooldowns, selection counters). |
| `/admin/api/payload-rules` | `GET` | `providers:read` | Inspect active declarative `payload_rules` engine status, rule count, and loaded configuration. |
| `/admin/api/oauth-pool/*` · `/v1/oauth-pool/*` | `GET`, `POST`, `PATCH`, `DELETE` | `oauth:manage` | Manage opt-in consumer OAuth pool: `GET .../status`, `GET/POST .../accounts` (`?provider=`), `POST .../accounts/import`, `PATCH/DELETE .../accounts/{id}`, `POST .../accounts/{id}/refresh`, `POST .../login/start` (`pkce`\|`device`), and `POST .../login/complete`. |
| `/admin/api/secrets/status` | `GET` | `keys:read` | Inspect active cloud/external Secret Manager status (`enabled`, `provider`, `read_only`, `store_virtual_keys`, `prefix`). |
| `/admin/api/scim/tokens` · `/admin/api/scim/tokens/{id}` | `GET`, `POST`, `DELETE` | `users:read` / `users:write` | List, mint (returns raw bearer token once), and revoke SCIM v2 provisioning tokens (`org_id`, `allowed_domains`). |
| `/admin/api/guardrails` · `/admin/api/guardrails/{id}` | `GET`, `POST`, `DELETE` | `providers:read` / `config:reload` | List static + SQL scoped guardrail policies (with secrets redacted), upsert dynamic policies, and delete policies with live `PolicyRouter` reload. |
| `/admin/api/mcp/servers` · `/admin/api/mcp/servers/{name}` · `/admin/api/mcp/toolsets` | `GET`, `POST`, `DELETE` | `providers:read` / `config:reload` | List runtime MCP server health, dynamically register/persist HTTP or `stdio` MCP servers, remove servers, and inspect named toolsets. |
| `/admin/api/agents` · `/admin/api/agents/{id}[/{kill,resume}]` | `GET`, `POST`, `PUT`, `DELETE` | `providers:read` / `config:reload` | RBAC control-plane aliases for the A2A agent registry and 1-click emergency kill-switch (`POST .../kill` & `POST .../resume`). |
| `/admin/api/{prompts,evals,vector_stores}*` | `GET`, `POST`, `PUT`, `DELETE` | `providers:read` / `config:reload` | RBAC control-plane aliases for managing versioned prompts, evaluations, and vector stores from the Admin UI. |
| `/auth/{config,login,callback,me,logout}` | `GET`, `POST` | Public / Session | Browser OIDC & SAML SSO discovery (`config` returns `oidc_enabled`, `provider_name`, `saml_enabled`, `saml_provider_name`), OIDC PKCE S256 login (`login`/`callback`), active principal + RBAC permissions (`me`), and instant server-side session revocation (`logout`). |
| `/auth/saml/{metadata,login,acs}` | `GET`, `POST` | Public / IdP | SAML 2.0 SP Metadata XML (`GET /metadata`), HTTP-Redirect AuthnRequest initiation (`GET /login`), and Assertion Consumer Service (`POST /acs`). |
| `/scim/v2/*` | `GET`, `POST`, `PUT`, `PATCH`, `DELETE` | SCIM Bearer | RFC 7643/7644 SCIM v2 directory provisioning (`ServiceProviderConfig`, `ResourceTypes`, `Schemas`, `Users`, `Groups`). |

```bash
# Rotate a virtual key with a 1-hour grace period for zero-downtime rollout
curl -X POST http://localhost:8080/v1/keys/vk_123/rotate \
  -H "Authorization: Bearer $MASTER_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"grace_period": "1h"}'

# Verify SHA-256 tamper-evident audit hash chain integrity
curl http://localhost:8080/admin/api/audit/verify \
  -H "Authorization: Bearer $MASTER_API_KEY"

# Aggregate spend by model over a date range
curl "http://localhost:8080/admin/api/spend/aggregate?start=2026-12-01&end=2026-12-12&group_by=model" \
  -H "Authorization: Bearer $MASTER_API_KEY"
```

---

## 10. In-Process Go Embedding (`github.com/yanolja/ogem/gateway`)

Every protocol surface above, along with Ogem's full routing, failover, circuit-breaker, hedging, guardrails, and caching pipeline, can also be consumed **in-process inside any Go binary** via `github.com/yanolja/ogem/gateway` (`gateway.NewBuilder()...Build(ctx)`), with no separate daemon required:

| Mode | Entry Points | Characteristics |
|---|---|---|
| **Zero-Socket Direct Go** | `svc.ChatCompletion(ctx, req)`, `svc.ChatCompletionStream(ctx, req)`, `WithEndpoint` / `svc.RegisterEndpoint` | 0 TCP sockets and 0 JSON/HTTP framing overhead; executes typed OpenAI requests directly through the proxy pipeline and supports custom in-process `provider.AiEndpoint` providers. |
| **Zero-Socket In-Process HTTP** | `svc.Handler()`, `svc.RoundTripper()`, `svc.HTTPClient()` | 0 TCP sockets with live SSE streaming (`gateway.NewInProcessRoundTripper`). Mount `Handler()` in any `http.Server`/Chi/Gin/Echo router or inject `HTTPClient()` into official OpenAI, Anthropic, Gemini, or Ogem Go SDKs to exercise `/v1/*`, `/api/v1/*`, `/v1/messages`, `/v1beta/*`, and `/v1/mcp` in memory. |
| **Embedded Server** | `svc.Start(ctx)` (`svc.URL()`), `svc.Run(ctx)`, `svc.Reload(ctx)`, `svc.Close(ctx)` | Binds an ephemeral loopback (`127.0.0.1:0`) or network `http.Server` with graceful draining and idempotent shutdown (also powers the one-shot `ogem run -- <cmd>` CLI wrapper). |

See [In-Process Proxy: Ephemeral CLI (`ogem run`) & Embeddable Go SDK (`gateway`)](migration.md#5-in-process-proxy-ephemeral-cli-ogem-run--embeddable-go-sdk-gateway) for full builder options and copy-paste Go examples.

---

## 11. A2A Agent-to-Agent Protocol Proxy & Registry (`a2a/`)

Ogem acts as a governed **Agent-to-Agent (A2A v0.2.5)** JSON-RPC 2.0 proxy, discovery registry, and multi-cloud bridge across 5 agent runtimes (`a2a`, `vertex_agent`, `bedrock_agentcore`, `langgraph`, `azure_foundry`):

| Endpoint | Methods | Auth | Behavior |
|---|---|---|---|
| `/.well-known/agent.json` & `/.well-known/agent-card.json` | `GET` | Public / Optional Auth | Serves the gateway catalog `AgentCard` advertising enabled, non-killed agents visible to the caller. |
| `/a2a/{id}/.well-known/agent.json` & `/.well-known/agent-card.json` | `GET` | Data-plane | Serves the individual `AgentCard` for registered agent `{id}` (enforcing RBAC and kill-switch state). |
| `/a2a/{id}`, `/a2a/{id}/message/send`, `/a2a/{id}/message/stream` | `POST` | Data-plane | Proxies JSON-RPC 2.0 (`message/send`, `message/stream`, `tasks/get`, `tasks/cancel`) and SSE streaming (`TaskStatusUpdateEvent`, `TaskArtifactUpdateEvent`) to the target agent bridge. |
| `/v1/agents` & `/v1/agents/{id}` (and `/admin/api/agents*`) | `GET`, `POST`, `PUT`, `DELETE` | Data-plane / RBAC Admin | Register, list (sanitized secrets), retrieve, update, and delete agents persisted in SQL storage or static YAML (`a2a.agents`). |
| `/v1/agents/{id}/kill` & `/v1/agents/{id}/resume` (and `/admin/api/agents/{id}/{kill,resume}`) | `POST` | Data-plane / RBAC Admin | **1-click emergency kill-switch**: immediately halts all calls to `{id}` with **HTTP `423 Locked`** (JSON-RPC error `-32004`, `agent_killed`) and optional `{"reason": "..."}`; `/resume` restores traffic. |

- **5 Upstream Agent Bridges**:
  - `a2a`: Native A2A JSON-RPC 2.0 HTTP & SSE proxy.
  - `vertex_agent`: Google Cloud Vertex AI Agent Engine (`project_id`, `location`, `reasoning_engine_id`, `class_method`).
  - `bedrock_agentcore`: AWS Bedrock AgentCore / Agent Runtime (`aws_region`, `aws_service`, SigV4 credentials, `agent_runtime_arn`, `qualifier`).
  - `langgraph`: LangGraph Server (`assistant_id`, `thread_id`).
  - `azure_foundry`: Azure AI Foundry Agents API (`agent_id`, `api_version`).
- **Security, Guardrails & Metering**: Enforces fail-closed org/team/key RBAC (`allowed_orgs`, `allowed_teams`, `allowed_keys`), injects verified caller identity headers (`X-A2A-User-ID`, `X-A2A-Org-ID`, `X-A2A-Team-ID`, `X-A2A-Key-ID`) upstream, runs pre-call/post-call guardrails on agent message text, applies SSRF dial-control (`allow_private_networks: false` default), and records durable `SpendLogs` (`provider: "a2a:<adapter>"`, `cost_per_call_usd`).

---

## 12. Native Cloud SDK Passthroughs (Bedrock, Vertex AI & Live WebSockets)

Point official **AWS SDK (`boto3` / AWS SDK v2)**, **Google Cloud Vertex AI SDK**, and **Gemini Live WebSocket** clients directly at Ogem to gain centralized auth, SSRF enforcement, and real token/USD cost metering without changing client SDK code:

| Route | Methods | Upstream Auth & Metering |
|---|---|---|
| `/bedrock/model/{modelId}/converse` & `/converse-stream` | `POST` | Re-signs outbound requests to `bedrock-runtime.{region}.amazonaws.com` with **AWS SigV4**; parses JSON and binary **`application/vnd.amazon.eventstream`** frames to settle real input/output/cached tokens and USD cost into `SpendLogs`. |
| `/bedrock/model/{modelId}/invoke` & `/invoke-with-response-stream` | `POST` | Native Bedrock `InvokeModel` & streaming EventStream passthrough with SigV4 signing and token/cost extraction. |
| `/bedrock/agents/{agentId}/agentAliases/{aliasId}/sessions/{sessionId}/text` | `POST` | Native Bedrock Agent Runtime streaming passthrough (configurable `agent_endpoint_override` and `agent_signing_service`). |
| `/vertex_ai/models/{model}:{action}` & `/vertex_ai/{v1\|v1beta1}/projects/{project}/locations/{location}/publishers/{publisher}/models/{model}:{action}` | `POST` | Injects GCP ADC OAuth2 Bearer tokens; supports `generateContent`, `streamGenerateContent`, `predict`, `rawPredict`, `streamRawPredict`, and `countTokens` with JSON & SSE usage/cost extraction. |
| `/vertex_ai/live` & `/v1beta/live` | `GET` (WebSocket) | Bidirectional WebSocket proxy for **Vertex AI Live** (GCP ADC auth) and **Gemini Studio Live** (`studio_api_key`). Accepts `Authorization: Bearer`, `x-api-key`, `x-litellm-api-key`, `x-goog-api-key`, `?key=`, or browser `Sec-WebSocket-Protocol` tokens; enforces `allowed_origins`, 4 MiB frame bounds, keepalive pings, and session usage settlement. |

---

## 13. Specialized Enterprise Data-Plane APIs

All specialized data-plane endpoints authenticate via `auth.Gate`, enforce tenant isolation, and emit `SpendLogs` (Vector Stores/RAG, Videos, Prompts, and Evals require SQL storage `database`; OCR and Search work with or without SQL):

| Domain | Endpoints | Capabilities |
|---|---|---|
| **Vector Stores & RAG** | `POST`/`GET /v1/vector_stores`, `GET`/`POST`/`DELETE /v1/vector_stores/{id}`, `POST`/`GET /v1/vector_stores/{id}/files`, `DELETE /v1/vector_stores/{id}/files/{file_id}`, `POST /v1/vector_stores/{id}/search`, `POST /v1/rag/ingest`, `POST /v1/rag/query` (Admin alias: `/admin/api/vector_stores*`) | OpenAI-compatible Vector Stores + turnkey RAG ingest (chunking + embedding via Ogem's embedding router or uploaded `/v1/files`) and hybrid similarity retrieval + grounded synthesis (`/v1/rag/query`). |
| **Videos** | `POST`/`GET /v1/videos`, `POST /v1/videos/generations`, `GET`/`DELETE /v1/videos/{id}`, `GET /v1/videos/{id}/content` | Unified async video generation across **OpenAI Sora** (`openai`), **Vertex AI Veo** (`vertex`), **Runway** (`runway`), and **fal** (`fal`) with durable job persistence, content streaming, and tenant isolation. |
| **OCR** | `POST /v1/ocr` | Mistral-compatible document OCR routing natively to **Mistral OCR** (`mistral_api_key`) with automatic universal **Vision-LLM fallback** (`default_vision_model`, default `gpt-4o`) over Ogem's chat router. |
| **Web Search** | `POST /v1/search` | Normalized web search (`title`, `url`, `snippet`, `score`, `published_date`) across **Perplexity**, **Tavily**, **Exa**, **Brave**, and **Gemini Google Search grounding** (`search.default_provider`). |
| **Versioned Prompts** | `POST`/`GET /v1/prompts`, `GET`/`PUT`/`DELETE /v1/prompts/{id}`, `GET /v1/prompts/{id}/versions`, `POST /v1/prompts/{id}/render` (Admin alias: `/admin/api/prompts*`) | Versioned prompt templates with `{{variable}}` extraction/rendering and immutable version history. Reference any stored prompt directly inside `POST /v1/chat/completions` via `prompt_id`, optional `prompt_version`, and `prompt_variables`. |
| **Evals** | `POST`/`GET /v1/evals`, `GET`/`DELETE /v1/evals/{id}`, `POST`/`GET /v1/evals/{id}/runs`, `GET /v1/evals/{id}/runs/{run_id}` (Admin alias: `/admin/api/evals*`) | Automated evaluation suites supporting deterministic graders (`exact_match`, `contains`/`string_check`, `regex`, `json_valid`, `json_keys`) and **LLM-as-a-Judge** graders (`llm_judge`, `score_model`, `label_model`) with metered inference. |

---

## 14. Enterprise Identity Routes (SCIM v2 & SAML 2.0 SP)

- **SCIM v2 Directory Provisioning (`/scim/v2/*`)**: Implements RFC 7643/7644 endpoints (`GET /scim/v2/ServiceProviderConfig`, `GET /scim/v2/ResourceTypes[/{id}]`, `GET /scim/v2/Schemas[/{id}]`, CRUD+PATCH on `/scim/v2/Users[/{id}]`, and CRUD+PATCH on `/scim/v2/Groups[/{id}]` mapped directly to `store.Team`). Authenticates via constant-time SCIM Bearer tokens (`OGEM_SCIM_TOKEN` static tokens or SQL-stored tokens minted via `/admin/api/scim/tokens`). Deactivating (`active: false`) or deleting a user immediately revokes active server-side sessions and blocks/invalidates their virtual keys.
- **SAML 2.0 Service Provider (`/auth/saml/*`)**: Serves SP Metadata XML at `GET /auth/saml/metadata`, initiates HTTP-Redirect AuthnRequests at `GET /auth/saml/login` (with validated relative `relay_state`), and verifies XMLDSig-signed `SAMLResponse` POST payloads at `POST /auth/saml/acs` (pure-Go exc-c14n canonicalization, XSW & assertion replay protection, RBAC group mapping, SQL user upsert, and signed HttpOnly `ogem_session` cookie issuance). `GET /auth/config` advertises `saml_enabled` and `saml_provider_name` so `LoginGate` renders the SAML SSO button automatically.

---

## Related Guides

- [1-Click Switch & Migration](migration.md): Zero-config start, ephemeral `ogem run`, embeddable Go `gateway`, 1-click switch from OpenRouter / LiteLLM / CLIProxyAPI, cloud/K8s deploy, and `/admin` walkthrough
- [Providers & KeyPool](providers.md): All 17 native/enterprise providers, 120 presets across 5 categories, `GET /v1/providers`, and `KeyPool` rotation
- [Routing & Reliability](routing-and-reliability.md): `ogem/auto`, variants & `@preset/<name>`, `model_aliases`, `provider` preferences, `middle-out`, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md): Auth gate, guardrails, streaming PII redaction, caching, and control-plane endpoints
- [Configuration & Deployment](configuration.md): Complete `config.yaml` and environment variable reference
- [SDKs & Development](sdks-and-development.md): Official Go, Python, and JS/TS SDKs
