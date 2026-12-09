[← Back to README](../README.md)

# Protocols & APIs

Ogem exposes a **3-way universal inbound API**—OpenAI (plus native `/api/v1/*` OpenRouter drop-in aliases), native Anthropic Messages, and native Google Gemini v1beta—alongside a Streamable-HTTP **MCP Gateway**, **OpenRouter-compatible attribution & credits** (`GET /v1/generation`, `GET /v1/auth/key`, `GET /v1/credits`), and an embedded 4-tab **`/admin`** console. Any client, SDK, or coding agent can call Ogem in its native protocol and route transparently to any configured backend provider.

---

## 1. OpenAI API Surface

All data-plane OpenAI endpoints accept `Authorization: Bearer <key>` (or `x-api-key: <key>` when `Authorization` is omitted) and return OpenAI-standard JSON error envelopes (`{"error": {"message", "type", "param", "code"}}`). Every `/v1/*` data-plane endpoint is also natively aliased under **`/api/v1/*`** so OpenRouter clients can switch to Ogem by changing only the base host (`https://openrouter.ai/api/v1` → `http://localhost:8080/api/v1`).

### Endpoint Matrix

| Endpoint | Methods | Capabilities & Notes |
|---|---|---|
| `/v1/chat/completions` | `POST` | Sync & real SSE streaming, multimodal `image_url` (with shared `image.Budget` & SSRF dial-control), extended thinking/reasoning, prompt caching (`cached_tokens` & `cache_creation_tokens`), tool/function calling, glob `model_aliases`, OpenRouter variant suffixes (`:nitro`, `:floor`, `:free`, `:thinking`, `:online`), `@preset/<name>` presets, `HTTP-Referer` / `X-Title` attribution headers, and `models` / `provider` / `transforms` extensions (automatically stripped before upstream dispatch via `StripGatewayExtensions`). Also served at `/api/v1/chat/completions`. |
| `/v1/responses` | `POST` | Stateful OpenAI Responses API supporting polymorphic `input` (`string` or item array), `instructions` kept separate from durable history, `text.format` (`text`, `json_object`, `json_schema`), flat & nested `tool_choice`, reasoning config, `response.incomplete` SSE emission with `incomplete_details`, and O(N) delta `previous_response_id` chaining. |
| `/v1/responses/{id}` | `GET`, `DELETE` | Retrieve or delete stored responses from the bounded, tenant-isolated `ResponseStore` (in-memory FIFO + TTL with per-owner/global byte memory caps, or multi-replica Valkey `StateResponseStore` with cycle/depth/tenant enforcement). |
| `/v1/completions` | `POST` | Legacy text completions. |
| `/v1/embeddings` | `POST` | Full OpenAI wire unions: scalar string, `[]string`, or token-ID array (`[]int` / `[][]int`) inputs, and `float` or IEEE-754 little-endian `base64` output vectors across OpenAI, Gemini (`gemini-embedding-2`), Cohere (`embed-v4.0`), IBM watsonx.ai, Voyage (`voyage-4-lite`), Jina (`jina-embeddings-v4`), and local engines. |
| `/v1/images/generations` | `POST` | Image generation (`gpt-image-1.5`, Black Forest Labs FLUX `flux-pro-1.1` / `flux-pro-1.1-ultra` / `flux-kontext-pro` / `flux-dev`, `gemini-nano-banana-2.1`, `imagen-4.0-generate-001`, Bedrock Nova Canvas). |
| `/v1/images/edits` | `POST` | Multipart image editing (`gpt-image-1.5`). |
| `/v1/audio/transcriptions` | `POST` | Speech-to-text transcription (`gpt-4o-transcribe`, Deepgram `nova-3`, ElevenLabs `scribe_v1`, `whisper-large-v3-turbo`). |
| `/v1/audio/translations` | `POST` | Audio translation to English text. |
| `/v1/audio/speech` | `POST` | Text-to-speech synthesis (`gpt-4o-mini-tts`, ElevenLabs `eleven_multilingual_v2` / `eleven_flash_v2_5`, Deepgram `aura-2-thalia-en`, `gemini-3.8-flash-tts`). |
| `/v1/moderations` | `POST` | Content safety moderation. |
| `/v1/files` & `/v1/files/{id}[/content]` | `POST`, `GET`, `DELETE` | Tenant-isolated file upload, listing, metadata retrieval, content download, and deletion enforced by `files.Scope`. |
| `/v1/fine_tuning/jobs` & `/v1/fine_tuning/jobs/{id}[/cancel]` | `POST`, `GET` | Tenant-scoped fine-tuning job creation, listing, retrieval, and cancellation. |
| `/v1/batches` & `/v1/batches/{id}[/cancel]` | `POST`, `GET` | Async batch lifecycle with durable upstream file staging (`output_file_id` and `error_file_id` staged back into the caller's tenant-scoped local file namespace). Also see inline `@batch` routing in [Routing & Reliability](routing-and-reliability.md). |
| `/v1/rerank` | `POST` | Cross-encoder document reranking (Cohere `rerank-v4.0-pro` / `rerank-v4.0-fast`, Together, Voyage, Jina). |
| `/v1/models` & `/v1/models/{id}` | `GET` | Tenant-filtered catalog of configured models and context metadata. |
| `/v1/providers` | `GET` | Discovery catalog of all 138 built-in providers (18 native/enterprise + 120 `provider/compat` presets) and custom endpoints, with category, capabilities, env var hints, ZDR attestation, and live configured state. Supports `?category=<native\|enterprise\|inference\|aggregator\|regional\|local\|custom>` and `?configured=true` filters. |
| `/v1/tokens/count` | `POST` | Deterministic multi-script BPE token counting with `context_window`, `remaining_tokens`, and `exceeds_window` reporting (zero external vocabulary downloads). |
| `/v1/cost/estimate` | `POST` | Unauthenticated, rate-limited pre-flight USD cost estimation. |
| `/v1/realtime` | `GET` (WebSocket) | Fail-closed GA bidirectional WebSocket proxy for voice/realtime agents (`ENABLE_REALTIME=true`). |

### GA WebSocket Realtime Proxy (`/v1/realtime`)

Ogem's `RealtimeProxy` implements the GA Realtime WebSocket handshake by default (without requiring a client `OpenAI-Beta` header):

- **Pre-Upgrade Authorization**: Virtual-key and tenant model allowlists are validated before dialing upstream or upgrading the socket, and the upstream `model` query parameter is unconditionally bound to the authorized model.
- **Origin & Header Hardening**: Browser origins are checked against `realtime_allowed_origins` (`REALTIME_ALLOWED_ORIGINS`); custom upstream headers can be injected via `realtime_headers` in `config.yaml` (redacted from startup logs).
- **Frame Bounds & Keepalives**: Enforces bounded frame sizes (default 4 MiB) and periodic ping/pong keepalives, clearing HTTP read/write deadlines before hijacking the connection.
- **Usage Settlement (`UsageHook`)**: Inspects `response.done` events and fires a non-blocking `UsageHook` to settle real input/output tokens, USD cost, and tenant/key quotas asynchronously.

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

- `POST /v1/messages` — sync and streaming SSE (`message_start`, `content_block_delta`, `message_delta`, `message_stop`), extended thinking blocks, system prompts, and tool calling.
- `POST /v1/messages/count_tokens` — deterministic token counting in Anthropic wire format.
- **Authentication**: Accepts `x-api-key` or `Authorization: Bearer`.
- **Cross-Provider Routing**: Routes transparently to **any** configured backend (Anthropic `claude`, Vertex `vclaude`, AWS `bedrock`, OpenAI, Gemini, DeepSeek, xAI, Mistral, Groq, etc.).

```bash
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="$OPEN_GEMINI_API_KEY"

curl http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: $OPEN_GEMINI_API_KEY" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "claude-sonnet-5-5",
    "max_tokens": 512,
    "messages": [
      {"role": "user", "content": "Hello from the native Anthropic Messages API!"}
    ]
  }'
```

---

## 3. Native Google Gemini v1beta API

Ogem natively implements the Google Generative Language `v1beta` protocol as a drop-in replacement for **Gemini CLI** and Google GenAI SDKs via `GOOGLE_GEMINI_BASE_URL`:

- `POST /v1beta/models/{model}:generateContent`
- `POST /v1beta/models/{model}:streamGenerateContent` (SSE streaming via `?alt=sse`)
- `POST /v1beta/models/{model}:countTokens`
- `GET /v1beta/models` (tenant-filtered catalog)

**Protocol Fidelity & Auth**:
- Accepts `x-goog-api-key`, `?key=<api_key>` query parameter, or `Authorization: Bearer`.
- Preserves native `contents`, `systemInstruction`, `generationConfig`, `thinkingConfig`, function declarations/calls, explicit `safetySettings` forwarding (never silently overridden to `BLOCK_NONE`), and base64 `thoughtSignature` round-trips across both sync and streaming responses.
- Supports cross-provider routing—for example, `/v1beta/models/claude-sonnet-5-5:generateContent` routes a Gemini client directly to Claude through the full guardrails, circuit-breaker, and hedging pipeline.

```bash
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080"
export GEMINI_API_KEY="$OPEN_GEMINI_API_KEY"

# Synchronous generateContent
curl "http://localhost:8080/v1beta/models/gemini-3.8-flash:generateContent" \
  -H "Content-Type: application/json" \
  -H "x-goog-api-key: $OPEN_GEMINI_API_KEY" \
  -d '{
    "contents": [
      {"role": "user", "parts": [{"text": "Summarize Gemini v1beta routing in Ogem."}]}
    ],
    "generationConfig": {"maxOutputTokens": 256}
  }'

# Streaming SSE (:streamGenerateContent)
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

## 4. MCP Gateway (`/v1/mcp` & `/v1/mcp/tools`)

Ogem aggregates upstream Streamable-HTTP Model Context Protocol (MCP) servers behind a single authenticated gateway with `<server>.<tool>` namespacing:

- `POST /v1/mcp` — JSON-RPC 2.0 Streamable HTTP implementing the **`2025-06-18`** MCP session lifecycle (`initialize`, `ping`, `tools/list`, `tools/call`), per-caller isolated `Mcp-Session-Id` caching (with automatic `404` session re-initialization retry), and ID-matched SSE response parsing (`Accept: application/json, text/event-stream`).
- `GET /v1/mcp/tools` — REST tool catalog filtered by caller identity.
- **Fail-Closed Access Control**: Enforced by `mcp.ToolPolicy`. Master keys have access to configured tools; virtual keys are denied by default unless `metadata.allowed_tools` explicitly permits the tool or server pattern.
- **SSRF & Payload Hardening**: Socket-level SSRF dial-control blocks private, loopback, link-local, and cloud metadata IPs unless `allow_private_networks: true` is explicitly set per server. Strict same-origin redirects and bounded payloads (2 MiB inbound / 8 MiB upstream) apply to all upstream calls.

```bash
# List authorized namespaced tools (REST)
curl http://localhost:8080/v1/mcp/tools \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Invoke a namespaced tool via JSON-RPC 2.0 Streamable HTTP
curl http://localhost:8080/v1/mcp \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "tools/call",
    "params": {
      "name": "docs.search",
      "arguments": {"query": "circuit breaker open_timeout"}
    }
  }'
```

---

## 5. OpenRouter Drop-In Aliases, Attribution & Credits

Every `/v1/*` OpenAI & OpenRouter route is also mounted at **`/api/v1/*`** so existing OpenRouter apps, SDKs, and CLIs work by changing only the base host (`https://openrouter.ai/api/v1` → `http://localhost:8080/api/v1`):

- **`GET /v1/generation?id=<gen_id>`** (and `/api/v1/generation?id=<gen_id>`): Tenant-isolated lookup returning the OpenRouter-compatible `{"data": {...}}` envelope with provider, region, model, prompt/completion/cached/reasoning token breakdown, total latency, proxy overhead, cache status, and exact USD cost.
- **`GET /v1/auth/key`** (and `/api/v1/auth/key`): Returns the caller's non-secret key metadata, role, allowed models, rate/budget limits, remaining budget, and spend summary.
- **`GET /v1/credits`** (and `/api/v1/credits`): Returns the caller's credit/budget totals and cumulative USD spend in OpenRouter's `{"data": {"total_credits": ..., "total_usage": ...}}` format.
- **`HTTP-Referer` & `X-Title` Headers**: Accepted on inference requests for OpenRouter-compatible app attribution and recorded cleanly alongside generation telemetry.
- **Model Variants & Presets**: Supports `:nitro`, `:floor`, `:free`, `:thinking`, `:online`, and `@preset/<name>` (see [Routing & Reliability](routing-and-reliability.md) and [1-Click Switch & Migration](migration.md)).

```bash
# Look up generation attribution (OpenRouter {"data": {...}} envelope via /v1 or /api/v1)
curl "http://localhost:8080/api/v1/generation?id=chatcmpl-..." \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Inspect caller API key metadata & limits
curl http://localhost:8080/api/v1/auth/key \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Inspect caller credit balance & cumulative usage
curl http://localhost:8080/api/v1/credits \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
```

---

## 6. Built-In 4-Tab Admin Console (`/admin`)

Ogem embeds a zero-dependency 4-tab Admin Console at **`GET /admin`** (strict CSP, master-key held strictly in browser memory and never stored in URLs, cookies, or `localStorage`), backed by master-key guarded JSON endpoints (zero CORS):

| Endpoint | Method | Purpose |
|---|---|---|
| `/admin` | `GET` | Embedded 4-tab UI: **Overview** (KPIs, reload, Account Pool Health), **Virtual Keys & Quick Connect** (key CRUD + copy-paste snippets for Claude Code, Codex/OpenAI/Cursor, Gemini CLI, OpenRouter `/api/v1`, MCP), **138 Providers Explorer**, and **API Playground** (live OpenAI/Anthropic/Gemini requests with `X-Ogem-*` headers). |
| `/admin/api/stats` | `GET` | Live runtime KPIs (requests, active requests, tokens, USD cost, active keys, endpoint count, uptime, memory, goroutines). |
| `/admin/api/keys`, `/admin/api/keys/create`, `/admin/api/keys/delete` | `GET`, `POST`, `DELETE` | List masked virtual keys, issue scoped keys (models, budget, max requests), or revoke keys immediately. |
| `/admin/api/providers` | `GET` | Non-sensitive catalog of all 138 built-in providers with category, configured state, ZDR flag, and multi-account counts. |
| `/admin/api/accounts` | `GET` | Live healthy vs. cooling key counts per provider region (`KeyPool` health). |
| `/admin/api/reload` | `POST` | Trigger atomic zero-downtime configuration hot-reload. |

---

## 7. In-Process Go Embedding (`github.com/yanolja/ogem/gateway`)

Every protocol surface above—and Ogem's full routing, failover, circuit-breaker, hedging, guardrails, and caching pipeline—can also be consumed **in-process inside any Go binary** via `github.com/yanolja/ogem/gateway` (`gateway.NewBuilder()...Build(ctx)`), with no separate daemon required:

| Mode | Entry Points | Characteristics |
|---|---|---|
| **Zero-Socket Direct Go** | `svc.ChatCompletion(ctx, req)`, `svc.ChatCompletionStream(ctx, req)`, `WithEndpoint` / `svc.RegisterEndpoint` | 0 TCP sockets and 0 JSON/HTTP framing overhead; executes typed OpenAI requests directly through the proxy pipeline and supports custom in-process `provider.AiEndpoint` providers. |
| **Zero-Socket In-Process HTTP** | `svc.Handler()`, `svc.RoundTripper()`, `svc.HTTPClient()` | 0 TCP sockets with live SSE streaming (`gateway.NewInProcessRoundTripper`). Mount `Handler()` in any `http.Server`/Chi/Gin/Echo router or inject `HTTPClient()` into official OpenAI, Anthropic, Gemini, or Ogem Go SDKs to exercise `/v1/*`, `/api/v1/*`, `/v1/messages`, `/v1beta/*`, and `/v1/mcp` in memory. |
| **Embedded Server** | `svc.Start(ctx)` (`svc.URL()`), `svc.Run(ctx)`, `svc.Reload(ctx)`, `svc.Close(ctx)` | Binds an ephemeral loopback (`127.0.0.1:0`) or network `http.Server` with graceful draining and idempotent shutdown (also powers the one-shot `ogem run -- <cmd>` CLI wrapper). |

See [In-Process Proxy: Ephemeral CLI (`ogem run`) & Embeddable Go SDK (`gateway`)](migration.md#5-in-process-proxy-ephemeral-cli-ogem-run--embeddable-go-sdk-gateway) for full builder options and copy-paste Go examples.

---

## Related Guides

- [1-Click Switch & Migration](migration.md) — Zero-config start, ephemeral `ogem run`, embeddable Go `gateway`, 1-click switch from OpenRouter / LiteLLM / CLIProxyAPI, cloud/K8s deploy, and `/admin` walkthrough
- [Providers & KeyPool](providers.md) — All 18 native/enterprise providers, 120 presets across 5 categories, `GET /v1/providers`, and `KeyPool` rotation
- [Routing & Reliability](routing-and-reliability.md) — `ogem/auto`, variants & `@preset/<name>`, `model_aliases`, `provider` preferences, `middle-out`, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md) — Auth gate, guardrails, streaming PII redaction, caching, and control-plane endpoints
- [Configuration & Deployment](configuration.md) — Complete `config.yaml` and environment variable reference
- [SDKs & Development](sdks-and-development.md) — Official Go, Python, and JS/TS SDKs
