[← Back to README](../README.md)

# Routing & Reliability

Ogem combines OpenRouter-grade per-request routing controls—including model variant suffixes (`:nitro`, `:floor`, `:free`, `:thinking`, `:online`), reusable `@preset/<name>` presets, and glob-capable `model_aliases`—with enterprise tail-latency hedging, 3-state circuit breakers, strict context compression, and deduplicated batch processing.

---

## 1. Model Routing Syntax & Fallbacks

Ogem resolves the `model` identifier verbatim against your configured catalog **before** slash-splitting, so multi-slash upstream model IDs work without escaping or ambiguity:

1. **Exact configured multi-slash model ID**:
   `{"model": "accounts/fireworks/models/deepseek-v3p1"}`
   `{"model": "@cf/meta/llama-4-scout-17b-16e-instruct"}`
   `{"model": "meta/llama-4-scout-17b-16e-instruct-maas"}`
2. **Model name** (load-balanced across all healthy providers & regions):
   `{"model": "gpt-6.2-astra"}`
3. **Provider + model**:
   `{"model": "vertex/gemini-4-carbon"}`
4. **Provider + region + model**:
   `{"model": "vertex/us-central1/gemini-4-carbon"}`
5. **Comma-separated or array fallback chains**:
   `{"model": "gpt-6.2-astra,claude-sonnet-5-5,gemini-4-carbon"}`
   or OpenRouter-style `{"models": ["gpt-6.2-astra", "claude-sonnet-5-5", "gemini-4-carbon"]}`
6. **Static fallback chains** in `config.yaml` via `fallback_models` (automatically engaged when the primary model is unavailable or rate-limited).
7. **Dynamic complexity auto-router**:
   `{"model": "ogem/auto"}` (aliases: `openrouter/auto`, `auto`).
8. **Model variant suffixes & named presets**:
   `{"model": "claude-sonnet-5-5:nitro"}`, `{"model": "gpt-6.2-sol:floor"}`, `{"model": "qwen3.8:27b:free"}`, `{"model": "gpt-6.2-astra:thinking"}`, `{"model": "sonar-pro:online"}`, or `{"model": "@preset/code-review"}`.
9. **Glob-capable model aliases (`model_aliases`)**:
   Transparently rewrites incoming model IDs (e.g., `"claude-sonnet-*"` → `"gpt-6.2-sol"`) in a single cycle-safe hop before routing.

### Router Strategies & Control API

Ogem supports pluggable routing strategies (`latency`, `cost`, `round_robin`, `least_connections`, `performance_based`, and `adaptive`) configurable via `routing` in `config.yaml` and manageable at runtime through master-key protected endpoints:

- `GET /v1/routing/stats` — aggregate routing statistics
- `GET /v1/routing/health` — router status, active strategy, adaptive state, and open circuit count
- `PATCH /v1/routing/config` — hot-update routing configuration (bounded to 64 KiB)
- `GET /v1/routing/endpoints/{provider}/{region}` — per-endpoint latency, throughput, and circuit metrics

---

## 2. Dynamic Complexity Auto-Router (`ogem/auto`)

When a caller passes `"model": "ogem/auto"` (or `"openrouter/auto"` / `"auto"`), Ogem classifies request complexity by inspecting prompt length, reasoning parameters, code blocks, multimodal inputs, tool definitions, and analytical cues, then routes into one of three ordered tiers with automatic fallback:

```yaml
auto_router:
  fast_models:
    - gpt-6-luna
    - gemini-3.5-flash-lite
    - claude-haiku-5-5
    - mistral-small-2603
    - openai/gpt-oss-20b
  balanced_models:
    - gpt-6.2-sol
    - gemini-3.8-flash
    - claude-sonnet-5-5
    - grok-4.20-non-reasoning
    - mistral-large-4-0
  frontier_models:
    - gpt-6.2-astra
    - claude-opus-5-5
    - gemini-4-carbon
    - claude-fable-5-2
    - grok-4.7
```

---

## 3. Model Variant Suffixes, `@preset/<name>` & `model_aliases`

### OpenRouter Model Variant Suffixes (`routing/variants.go`)

Append any of the five canonical OpenRouter variant suffixes to a model name to dynamically augment routing preferences or reasoning directives without mutating caller preferences:

| Suffix | Routing Behavior |
|---|---|
| **`:nitro`** | Sets `provider.sort = "throughput"` (when `sort` is unset) to prioritize the highest observed output tokens/sec (`ThroughputTPS`). |
| **`:floor`** | Sets `provider.sort = "price"` (when `sort` is unset) to prioritize the lowest combined USD/1M token price. |
| **`:free`** | Enforces `provider.max_price = {prompt: 0, completion: 0}`, restricting execution strictly to `$0` free or local self-hosted endpoints. |
| **`:thinking`** | Requests elevated `"high"` reasoning effort (`VariantReasoningEffort`). |
| **`:online`** | Hints preference for web-search-capable models (`sonar-pro`, `sonar-reasoning-pro`, `sonar`). |

> **Safe tag preservation:** Only the five canonical suffixes above are stripped. Ollama/local parameter tags (e.g., `qwen3.8:27b`, `llama4:scout`, `gpt-oss:20b`) and AWS Bedrock version suffixes (e.g., `anthropic.claude-sonnet-5-5-v1:0`) are always preserved verbatim. `@batch` qualifiers also compose cleanly before or after a variant suffix (e.g., `gpt-6.2-sol:floor@batch`).

### Reusable Named Presets (`@preset/<name>`)

Register reusable model + routing bundles under `presets:` in `config.yaml` (backed by a thread-safe, hot-reloadable `PresetRegistry` that fails closed on invalid or unknown slugs) and invoke them with `"model": "@preset/<slug>"`:

```yaml
presets:
  code-review:
    model: claude-opus-5-5
    models: ["claude-opus-5-5", "gpt-6.2-astra", "gemini-4-carbon"]
    system_prompt: "Review code concisely for correctness, security, and concurrency."
    temperature: 0.2
    max_tokens: 4096
    reasoning_effort: high
    transforms: ["middle-out"]
    provider:
      zdr: true
      sort: throughput
```

### Glob-Capable Model Aliases (`model_aliases`)

`ModelAliasResolver` transparently rewrites incoming model identifiers (ideal for remapping hardcoded Claude Code, Cursor, or Codex model names onto multi-provider or local models) with hot-reload support:

- **Deterministic Precedence**: (1) Exact case-insensitive match on the full model string → (2) Exact or `*` glob match on the base model while preserving any canonical variant suffix (`:nitro`/`:floor`/`:free`/`:thinking`/`:online`) → (3) `*` glob match ordered by longest literal prefix before `*`, then largest total non-wildcard length, then lexicographically.
- **Single-Hop & Cycle-Safe**: Resolution performs strictly one hop, so swaps (`A → B`, `B → A`) and catch-all `*` fallback defaults never loop or hijack explicit targets.

```yaml
model_aliases:
  "claude-opus-*": "gpt-6.2-astra"
  "claude-sonnet-*": "qwen3.8:27b"
  "claude-haiku-*": "gemini-3.5-flash-lite"
  "fast": "gpt-6-luna:nitro"
```

---

## 4. Per-Request `provider` Preferences

Every `/v1/chat/completions` request accepts an OpenRouter-compatible `provider` object to filter and rank candidate endpoints dynamically. Slugs match either `provider` (e.g., `"vertex"`) or `provider/region` (e.g., `"vertex/us-central1"`). If no candidate satisfies the constraints, Ogem **fails closed** (`ErrNoMatchingProvider`).

| Field | Type | Behavior |
|---|---|---|
| `order` | `[]string` | Priority-ranked provider or `provider/region` slugs tried first. |
| `only` | `[]string` | Strict allowlist; all other candidates are excluded. |
| `ignore` | `[]string` | Denylist of providers or `provider/region` pairs to skip. |
| `allow_fallbacks` | `bool` | Defaults to `true`. Setting `allow_fallbacks: false` pins execution strictly to the single top-ranked matching candidate (and rejects unlisted providers when `order` is set). |
| `sort` | `string` | Secondary ranking within equal `order` rank: `"price"` (lowest combined USD/1M; unknown-pricing endpoints sorted last), `"latency"` (lowest observed latency), or `"throughput"` (highest real observed output tokens/sec via `ThroughputTPS`). |
| `zdr` | `bool` | Requires origin-bound Zero Data Retention attestation (`ZeroDataRetention == true`). |
| `data_collection` | `string` | `"allow"` or `"deny"`. Setting `"deny"` enforces the same ZDR filter as `zdr: true`. |
| `max_price` | `{prompt, completion}` | USD ceiling per 1M tokens. Distinguishes explicit `$0` free-only ceilings from omitted (uncapped) dimensions. Candidates with unknown pricing (`!HasPricing`) are excluded whenever any ceiling is specified. |

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "ogem/auto",
    "models": ["claude-opus-5-5", "gpt-6.2-astra", "gemini-4-carbon"],
    "provider": {
      "order": ["vertex/us-central1", "bedrock", "openai"],
      "ignore": ["novita"],
      "allow_fallbacks": true,
      "sort": "throughput",
      "zdr": true,
      "data_collection": "deny",
      "max_price": {"prompt": 10.0, "completion": 40.0}
    },
    "transforms": ["middle-out"],
    "messages": [
      {"role": "user", "content": "Perform a security audit of a distributed consensus state machine."}
    ]
  }'
```

---

## 5. Strict Context Compression (`transforms: ["middle-out"]`)

Include `"transforms": ["middle-out"]` to automatically compress over-budget conversations before upstream dispatch without mutating the caller's request:

- **Anchoring**: Preserves leading `system` / `developer` instructions, the first `user` message (original task intent), and the largest contiguous suffix of recent turns that fits within `contextWindow - reserveOutputTokens`.
- **Atomic Tool-Call Pairs**: Conversational turns are grouped into atomic turn units so an assistant `tool_calls` message and its corresponding `tool` result messages are always kept or omitted together—preventing invalid tool-call histories.
- **Fail-Closed Output Reservation (`ApplyMiddleOutTransformStrict`)**: Honors explicit `max_tokens` / `max_completion_tokens` reservations and fails closed with `ErrContextWindowExceeded` whenever the reserved output alone meets/exceeds the context window or non-droppable fixed content (tool schemas, images, framing) plus reserved output still overflows after compression.

---

## 6. Speculative Multi-Region Hedging (`routing.HedgeExecutor`)

Reduce P99 tail latency across multi-region or multi-provider pools without risking 2× traffic amplification during widespread outages:

```yaml
hedge:
  enabled: true
  delay: 150ms        # Wait before speculatively racing candidate #2
  max_hedge_rate: 0.10 # Fractional token-bucket cap (10% of primary requests, range [0.01, 1.0])
  adaptive: false
```

- **Race & Instant Loser Cancellation**: Launches candidate #1 immediately. If it has not responded after `delay` and the token-bucket `HedgeBudget` permits, Ogem launches candidate #2 in parallel; the first non-error response wins and immediately cancels the slower leg's context.
- **Fast Early Failover**: If candidate #1 errors before `delay` elapses, Ogem fails over to candidate #2 immediately without waiting for the timer.
- **Non-Mutating Readiness Peeking (`CanAllow`)**: Before selecting hedge candidates, Ogem peeks candidate #2's state-backed RPM and per-endpoint TPM readiness via non-mutating `CanAllow` checks so backup quota is **never consumed** unless a hedge is actually launched.
- **Telemetry**: Sets `X-Ogem-Hedged: true|false` on responses and tracks atomic `total_requests`, `hedged_requests`, `hedge_wins`, and `budget_denied` counters.

---

## 7. 3-State Per-Endpoint Circuit Breakers

Each `(provider, region)` endpoint maintains an independent 3-state circuit breaker (`CircuitBreakerRegistry`):

```yaml
circuit_breaker:
  enabled: true
  failure_threshold: 5        # Consecutive failures in closed state before opening
  success_threshold: 2        # Consecutive probe successes in half_open before closing
  open_timeout: 30s           # Cooldown before transitioning open -> half_open
  half_open_max_in_flight: 1  # Max concurrent recovery probes in half_open
```

- **State Machine**: `closed` → `open` (fast-fails traffic until `open_timeout`) → `half_open` (admits bounded probes; closes after `success_threshold` consecutive successes, or immediately re-trips to `open` on any probe failure).
- **Leak-Free Probe Release (`ReleaseProbe`)**: If an admitted `half_open` attempt is rejected locally or canceled prior to upstream dispatch, Ogem calls `ReleaseProbe` to return the probe slot without recording a spurious success or failure—preventing endpoints from wedging in `half_open`.
- **Shared Inspection & Manual Reset API** (master-key protected, wired directly to the live dispatch registry):
  - `GET /v1/routing/circuit-breakers/` — snapshot of all endpoint breakers
  - `GET /v1/routing/circuit-breakers/{provider}/{region}` (or `{provider}:{region}`) — single endpoint breaker status
  - `POST /v1/routing/circuit-breakers/{provider}/{region}/reset` — manually close and clear counters

---

## 8. Batch Processing (`@batch` & `/v1/batches`)

- **Inline `@batch` Routing**: Append `@batch` to supported OpenAI models (e.g., `"model": "gpt-5.4@batch"`) for transparent batch queueing (up to 50% cost reduction) with payload-based deduplication via deterministic `request_id`.
- **Complete Dual-File Settlement**: Batch polling reads **both** `output_file_id` and `error_file_id`, settling every queued waiter once by matching `custom_id`—cleanly handling partial outputs, per-row errors, expired batches, and missing rows without leaking waiter maps.
- **Direct Batch API (`/v1/batches`)**: Create, list, inspect, and cancel batch jobs natively. Completed `output_file_id` and `error_file_id` artifacts are durably staged into the caller's tenant-scoped `/v1/files` namespace.

---

## Related Guides

- [1-Click Switch & Migration](migration.md) — Zero-config start, OpenRouter/LiteLLM/CLIProxyAPI migration, and client `ogem env` setup
- [Protocols & APIs](protocols-and-apis.md) — OpenAI, `/api/v1/*`, Anthropic, Gemini, MCP, and OpenRouter attribution & credits
- [Providers & KeyPool](providers.md) — All 18 native/enterprise providers, 120 presets, `GET /v1/providers`, and universal `KeyPool` rotation
- [Security & Operations](security-and-operations.md) — Zero-trust auth, guardrails, `/readyz`, hot-reload, and observability
- [Configuration & Deployment](configuration.md) — Complete `config.yaml` and environment variable reference
- [SDKs & Development](sdks-and-development.md) — Official Go, Python, and JS/TS SDKs
