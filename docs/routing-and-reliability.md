[← Back to README](../README.md)

# Routing & Reliability

Ogem combines OpenRouter-grade per-request routing controls—including model variant suffixes (`:nitro`, `:floor`, `:free`, `:thinking`, `:online`, `:exacto`, `:fast`), inline thinking suffixes `model(high|16384|none)` with cross-provider thinking sanitization, free-tier meta-routing (`openrouter/free` / `ogem/free`), per-candidate `models[]` variants/presets, reusable `@preset/<name>` presets, glob-capable `model_aliases`, and `reasoning`/`plugins` extensions—with `fill_first` / `usage_based` routing, error-class-aware `fallbacks`, model-scoped cooldowns, tag & strict data-residency pinning (`residency_groups`), compaction-resilient coding-agent session affinity, declarative JSON-path `payload_rules`, per-account `provider_credentials` pools, SSE/non-stream `keepalive`, HTTP-200 `stream_bootstrap` overload failover, speculative hedging, 3-state circuit breakers, strict context compression, and deduplicated/Vertex AI batch processing.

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
5. **Comma-separated or array fallback chains (with per-candidate variants & presets)**:
   `{"model": "gpt-6.2-astra,claude-sonnet-5-5,gemini-4-carbon"}`
   or OpenRouter-style `{"models": ["claude-sonnet-5-5:exacto", "gpt-6.2-sol:floor", "@preset/code-review"]}` — each entry in `models[]` independently resolves its own variant suffix (`:nitro`, `:floor`, `:free`, `:thinking`, `:online`, `:exacto`, `:fast`) or `@preset/<slug>` overrides when attempted.
6. **Static fallback chains** in `config.yaml` via `fallback_models` (automatically engaged when the primary model is unavailable or rate-limited).
7. **Dynamic complexity & free-tier auto-routers**:
   `{"model": "ogem/auto"}` (aliases: `openrouter/auto`, `auto`) for full 3-tier complexity routing, or `{"model": "openrouter/free"}` (alias: `ogem/free`) to route strictly across available `$0` free and local endpoints.
8. **Model variant suffixes & named presets**:
   `{"model": "claude-sonnet-5-5:nitro"}`, `{"model": "gpt-6.2-sol:floor"}`, `{"model": "gemini-3.8-flash:fast"}`, `{"model": "qwen3.8:27b:free"}`, `{"model": "gpt-6.2-astra:thinking"}`, `{"model": "sonar-pro:online"}`, `{"model": "claude-sonnet-5-5:exacto"}`, or `{"model": "@preset/code-review"}`.
9. **Glob-capable model aliases (`model_aliases`)**:
   Transparently rewrites incoming model IDs (e.g., `"claude-sonnet-*"` → `"gpt-6.2-sol"`) in a single cycle-safe hop before routing.
10. **Strict data-residency groups (`residency_groups`)**:
   Resolved verbatim (case-insensitive) before variant suffix stripping, pinning virtual model IDs such as `{"model": "gemini-3.7-flash:us"}` strictly to compliant providers, regions, and tags with `allow_fallbacks: false` by default.

### Router Strategies & Control API

Ogem supports ten pluggable routing strategies configurable via `routing.strategy` in `config.yaml` and manageable at runtime through RBAC/master-key protected endpoints:

- **`latency`** *(default)* — routes to the healthy endpoint with the lowest observed latency (optionally blended across pods via `shared_metrics`).
- **`cost`** — routes to the lowest-cost endpoint for the requested model.
- **`fill_first`** — sticks to the highest-priority healthy, non-cooled-down endpoint until it hits quota, rate-limit, or cooldown, maximizing upstream prompt-cache hit rates across coding agents and multi-turn chats.
- **`usage_based`** — routes to the endpoint with the lowest current RPM/TPM utilization ratio using sliding-window local counters and optional shared state, balancing load proportionally to each endpoint's declared `rpm` / `tpm` ceilings.
- **`round_robin`**, **`weighted_round_robin`**, **`least_connections`**, **`random_weighted`**, **`performance_based`**, and **`adaptive`** — load-balanced and multi-signal composite strategies.

Control APIs:

- `GET /v1/routing/stats` — aggregate routing statistics
- `GET /v1/routing/health` — router status, active strategy, adaptive state, and open circuit count
- `PATCH /v1/routing/config` — hot-update routing configuration (bounded to 64 KiB)
- `GET /v1/routing/endpoints/{provider}/{region}` — per-endpoint latency, throughput, and circuit metrics
- `GET /admin/api/routing/cooldowns` & `POST /admin/api/routing/cooldowns/clear` — inspect and clear model-scoped / account-level cooldowns
- `GET /admin/api/routing/credentials` — inspect masked per-account `provider_credentials` pool status

### Error-Class-Aware Fallbacks (`fallbacks`) & Model-Scoped Cooldowns

Configure error-class-aware model fallback chains and pre-call context window checks under `fallbacks:` in `config.yaml`:

```yaml
fallbacks:
  enable_pre_call_checks: true   # Skip models whose context window is smaller than estimated prompt tokens
  context_window_fallbacks:
    gpt-5.4-mini: ["gemini-3.7-flash", "claude-sonnet-4-6"]
  content_policy_fallbacks:
    claude-sonnet-4-6: ["gpt-5.4-mini"]
  default_fallbacks:
    gpt-5.4-mini: ["claude-sonnet-4-6"]
  request_scoped_errors:
    - "invalid_tool_schema"      # Custom regexes classified as request_scoped (never trip cooldowns/breakers)
```

- **Error Classification & Health Isolation (`routing.ErrorClassifier`)**: Classifies upstream errors into `context_window`, `content_policy`, `rate_limit`, `quota`, `overload`, `auth`, `request_scoped`, and `unknown`. **`request_scoped`, `context_window`, and `content_policy` errors are properties of the caller's prompt and NEVER trip endpoint cooldowns or circuit breakers.**
- **Precedence**: Class-specific chains (`context_window_fallbacks`, `content_policy_fallbacks`) take precedence over `default_fallbacks` (and support exact and `*` glob model keys).
- **Pre-Call Context Checks (`enable_pre_call_checks: true`)**: Estimates input token count before dispatch and automatically promotes a larger-window fallback model when the primary model's context window would be exceeded.
- **Model-Scoped & Account-Level Cooldowns (`ModelCooldownTracker`)**: Tracks independent cooldowns keyed by `(provider, region, model)` alongside account-level cooldowns keyed by `(provider, region, account_id)`. An HTTP 429 on `claude-opus-4-6` cools down only `claude-opus-4-6` on that endpoint without penalizing `claude-sonnet-4-6` on the same key. Supports exponential backoff (`15s` base → `5m` max, `2.0x` multiplier, `10m` reset), honors upstream `Retry-After` headers, syncs across pods via Valkey/Redis, and can be inspected/cleared via `GET /admin/api/routing/cooldowns` and `POST /admin/api/routing/cooldowns/clear`.

---

## 2. Dynamic Complexity Auto-Router (`ogem/auto` & `openrouter/free`)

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

### Free-Tier Meta-Router (`openrouter/free` & `ogem/free`)

Passing `"model": "openrouter/free"` or `"model": "ogem/free"` engages Ogem's free-only auto-router (`routing.IsFreeAutoModel` / `routing.SelectFreeAutoModel`):

- Runs the same 3-tier complexity classification (`fast` / `balanced` / `frontier`) over the caller's available `$0` free and local endpoints (matching both plain free/local model IDs and `:free`-suffixed IDs).
- Automatically generates ordered free-tier fallback chains without spilling onto paid endpoints, failing closed with `ErrNoAvailableModels` if no free/local endpoints are available.

---

## 3. Model Variant Suffixes, `@preset/<name>` & `model_aliases`

### Model Variant Suffixes (`routing/variants.go`)

Append any of the seven canonical variant suffixes to a model name (or to individual entries inside `models[]`) to dynamically augment routing preferences or reasoning directives without mutating caller preferences:

| Suffix | Routing Behavior |
|---|---|
| **`:nitro`** | Sets `provider.sort = "throughput"` (when `sort` is unset) to prioritize the highest observed output tokens/sec (`ThroughputTPS`). |
| **`:floor`** | Sets `provider.sort = "price"` (when `sort` is unset) to prioritize the lowest combined USD/1M token price. |
| **`:fast`** | Sets `provider.sort = "latency"` (when `sort` is unset) to prioritize the lowest observed latency (the OpenRouter-style `<model>:fast` speed variant). |
| **`:free`** | Enforces `provider.max_price = {prompt: 0, completion: 0}`, restricting execution strictly to `$0` free or local self-hosted endpoints. |
| **`:thinking`** | Requests elevated `"high"` reasoning effort (`VariantReasoningEffort`). |
| **`:online`** | Hints preference for web-search-capable models (`sonar-pro`, `sonar-reasoning-pro`, `sonar`). |
| **`:exacto`** | Sets `provider.require_parameters = true`, routing strictly to high-reliability endpoints supporting the request's required parameters (tools, structured output, vision, reasoning). |

> **Safe tag preservation:** Only the seven canonical suffixes above are stripped. Registered `residency_groups` keys (e.g., `gemini-3.7-flash:us`), Ollama/local parameter tags (e.g., `qwen3.8:27b`, `llama4:scout`, `gpt-oss:20b`), and AWS Bedrock version suffixes (e.g., `anthropic.claude-sonnet-5-5-v1:0`) are always preserved verbatim. `@batch` qualifiers also compose cleanly before or after a variant suffix (e.g., `gpt-6.2-sol:floor@batch`).

### Inline Thinking Suffixes `model(...)` & Cross-Provider Thinking Sanitizer (`routing/thinking.go`)

CLI and coding-agent callers can control reasoning effort or explicit thinking token budgets directly inside the `model` string—without changing SDK payload schemas:

- **Supported Inline Forms (`ParseThinkingSuffix`)**:
  - Named effort levels: `claude-sonnet-4-6(minimal)`, `claude-sonnet-4-6(low)`, `gpt-5.4-mini(medium)`, `claude-sonnet-4-6(high)`, `claude-opus-4-6(max)`, `gemini-3.7-flash(auto)`, or `claude-sonnet-4-6(none)` (disables thinking).
  - Explicit integer token budgets: `claude-sonnet-4-6(16384)` or `gemini-3.7-flash(8192)` (`0` maps to `"none"`; upper bound `1,000,000` tokens).
  - Composes cleanly with `@batch` (e.g., `gpt-5.4-mini(high)@batch`) and remains compatible with OpenRouter's `:thinking` suffix (`effort="high"`). Unrecognized parenthesized strings or Ollama tags (`qwen3.8:27b`) pass through untouched.
- **Cross-Provider Thinking Sanitizer (`SanitizeThinkingForTarget` & `SanitizeThinkingForFailover`)**:
  - When a multi-turn conversation fails over across provider families (e.g., Claude ↔ Gemini ↔ OpenAI) or across distinct deployments of the same family (e.g., Anthropic direct `claude` → Vertex AI `vertex` or AWS `bedrock`, or `studio` → `vertex`), Ogem clones the request and strips foreign thought parts, encrypted `redacted_thinking` blocks, and deployment-bound cryptographic thinking `signature` fields so upstream providers never reject mid-conversation failover with HTTP 400 signature validation errors. Original request objects are never mutated, keeping retries across multiple candidates isolated and idempotent.

### Reusable Named Presets (`@preset/<name>`)

Register reusable model + routing bundles under `presets:` in `config.yaml` (backed by a thread-safe, hot-reloadable `PresetRegistry` that fails closed on invalid or unknown slugs) and invoke them with `"model": "@preset/<slug>"` (or inside `models[]`):

```yaml
presets:
  code-review:
    model: claude-opus-5-5
    models: ["claude-opus-5-5:exacto", "gpt-6.2-astra", "gemini-4-carbon"]
    system_prompt: "Review code concisely for correctness, security, and concurrency."
    temperature: 0.2
    max_tokens: 4096
    reasoning_effort: high
    transforms: ["middle-out"]
    provider:
      zdr: true
      require_parameters: true
      sort: throughput
```

### Glob-Capable Model Aliases (`model_aliases`)

`ModelAliasResolver` transparently rewrites incoming model identifiers (ideal for remapping hardcoded Claude Code, Cursor, or Codex model names onto multi-provider or local models) with hot-reload support:

- **Deterministic Precedence**: (1) Exact case-insensitive match on the full model string → (2) Exact or `*` glob match on the base model while preserving any canonical variant suffix (`:nitro`/`:floor`/`:fast`/`:free`/`:thinking`/`:online`/`:exacto`) → (3) `*` glob match ordered by longest literal prefix before `*`, then largest total non-wildcard length, then lexicographically.
- **Single-Hop & Cycle-Safe**: Resolution performs strictly one hop, so swaps (`A → B`, `B → A`) and catch-all `*` fallback defaults never loop or hijack explicit targets.

```yaml
model_aliases:
  "claude-opus-*": "gpt-6.2-astra"
  "claude-sonnet-*": "qwen3.8:27b"
  "claude-haiku-*": "gemini-3.5-flash-lite"
  "fast": "gpt-6-luna:nitro"
```

---

## 4. Per-Request `provider` Preferences, `reasoning` & `plugins`

Every `/v1/chat/completions` (and `/v1/responses`) request accepts an OpenRouter-compatible `provider` object to filter and rank candidate endpoints dynamically, alongside unified `reasoning` and `plugins` extensions. Slugs match either `provider` (e.g., `"vertex"`) or `provider/region` (e.g., `"vertex/us-central1"`). If no candidate satisfies the hard constraints, Ogem **fails closed** (`ErrNoMatchingProvider`).

| Field | Type | Behavior |
|---|---|---|
| `order` | `[]string` | Priority-ranked provider or `provider/region` slugs tried first. |
| `only` | `[]string` | Strict allowlist; all other candidates are excluded. |
| `ignore` | `[]string` | Denylist of providers or `provider/region` pairs to skip. |
| `allow_fallbacks` | `bool` | Defaults to `true`. When `allow_fallbacks: false` is combined with a multi-provider `order` or `only` list, all matching listed providers are preserved (and unlisted providers are excluded); only when neither `order` nor `only` is set does Ogem pin strictly to the single top-ranked primary candidate. |
| `sort` | `string \| {by, partition}` | Secondary ranking within equal `order` rank. Accepts shorthand strings (`"price"`, `"latency"`, `"throughput"`) or the object form `{"by": "price"\|"latency"\|"throughput", "partition": "model"\|"none"}` (`"price"` ranks lowest combined USD/1M with unknown-pricing endpoints last; `"latency"` ranks lowest observed latency; `"throughput"` ranks highest real output `ThroughputTPS`). |
| `require_parameters` | `bool` | Excludes candidates that do not support the request's required capabilities (`tools`, `structured_output`, `vision`, `reasoning`). Automatically set to `true` by the `:exacto` variant. |
| `quantizations` | `[]string` | Hard allowlist of model quantization levels (e.g., `["fp8", "bf16", "int8"]`); candidates without matching quantization metadata are excluded. |
| `preferred_min_throughput` | `number \| {p50, p75, p90, p99}` | Soft ranking preference for minimum output throughput (tokens/sec). Candidates meeting the threshold rank ahead of slower ones without hard-failing if none qualify. Accepts a scalar number (applied to `p50`) or percentile cutoff object. |
| `preferred_max_latency` | `number \| {p50, p75, p90, p99}` | Soft ranking preference for maximum latency (seconds). Candidates within the latency target rank ahead of slower ones without hard-failing. Accepts a scalar number or percentile cutoff object. |
| `zdr` | `bool` | Requires origin-bound Zero Data Retention attestation (`ZeroDataRetention == true`). |
| `data_collection` | `string` | `"allow"` or `"deny"`. Setting `"deny"` enforces the same ZDR filter as `zdr: true`. |
| `max_price` | `{prompt, completion, image, request}` | USD ceilings (per 1M tokens for `prompt`/`completion`, per image/request for `image`/`request`). Accepts both JSON numbers and numeric strings (e.g., `"0.000005"`), distinguishes explicit `$0` free-only ceilings from omitted dimensions, and excludes candidates with unknown pricing (`!HasPricing`). |

### Unified `reasoning` & `plugins` Extensions

- **`reasoning`** (`openai.OpenRouterReasoning`): Unified per-request reasoning controls (`{"effort": "low"|"medium"|"high", "max_tokens": 4096, "exclude": false, "enabled": true}`) translated across OpenAI, Anthropic, Gemini, Groq, Cohere, and OpenRouter backends (stripped automatically before dispatching to providers that reject the extension).
- **`plugins`** (`[]openai.OpenRouterPlugin`): OpenRouter-compatible plugin directives such as web search (`{"id": "web", "max_results": 5, "engine": "native", "search_prompt": "..."}`) and PDF/document parsing (`{"id": "file-parser", "pdf": {"engine": "mistral-ocr"}}`), forwarded natively to OpenRouter and stripped safely for other upstream APIs.

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -d '{
    "model": "ogem/auto",
    "models": ["claude-opus-5-5:exacto", "gpt-6.2-astra:nitro", "@preset/code-review"],
    "provider": {
      "order": ["vertex/us-central1", "bedrock", "openai"],
      "ignore": ["novita"],
      "allow_fallbacks": false,
      "require_parameters": true,
      "quantizations": ["fp8", "bf16"],
      "sort": {"by": "throughput", "partition": "none"},
      "preferred_min_throughput": {"p50": 80},
      "preferred_max_latency": 2.5,
      "zdr": true,
      "data_collection": "deny",
      "max_price": {"prompt": 10.0, "completion": 40.0}
    },
    "reasoning": {"effort": "high", "exclude": false},
    "plugins": [{"id": "web", "max_results": 3}],
    "transforms": ["middle-out"],
    "messages": [
      {"role": "user", "content": "Perform a security audit of a distributed consensus state machine."}
    ]
  }'
```

---

## 5. Tags, Strict Data-Residency Groups, Session Affinity & Fleet Latency Sync

### Deployment & Model Tags (`routing/tags.go`)

Attach arbitrary routing tags at the region level (`providers.<provider>.regions.<region>.tags`) and/or model level (`providers.<provider>.regions.<region>.models[].tags`); Ogem merges and deduplicates both tag sets case-insensitively per endpoint:

- **Request Headers**: Callers pass comma-separated tags in **`X-Ogem-Tags`** or LiteLLM-compatible **`x-litellm-tags`** (normalized lowercase, deduplicated, drops empty or `>64`-byte entries, capped at `32` unique tags).
- **Filtering Semantics (`FilterByTags`)**:
  - **Tagged requests**: Only endpoints carrying at least one matching tag are eligible; Ogem fails closed if no candidate matches.
  - **Untagged requests**: All endpoints are eligible **except** those carrying **`exclusive`** or **`residency-only`**, isolating dedicated/compliance deployments from general traffic.

### Declarative Strict Data-Residency Groups (`residency_groups`)

Pin virtual compliance model names (e.g., `gemini-3.7-flash:us`) to strict provider, region, and tag boundaries in `config.yaml` (hot-reloadable via `SIGHUP` / `/admin/api/reload`):

```yaml
residency_groups:
  "gemini-3.7-flash:us":
    model: "gemini-3.7-flash"
    providers: ["vertex"]
    regions: ["us"]            # Exact region, '*' glob, or hyphen-bounded prefix ("us" -> "us-central1", "us-east5")
    tags: ["us-residency"]     # Explicitly allowed to match "exclusive" / "residency-only" endpoints
    allow_fallbacks: false     # Default false: fails closed with zero fallback outside compliant regions
```

- **Fail-Closed Default (`allow_fallbacks: false`)**: If no compliant endpoint is healthy, Ogem refuses to spill traffic across regions. Setting `allow_fallbacks: true` permits fallback only to non-exclusive endpoints (`FilterByTags(endpoints, nil)`).
- **Precedence**: Residency group names are matched verbatim before variant suffix parsing, so suffixes like `:us` or `:eu` are never misinterpreted as model variants.

### Session-Affinity Sticky Routing (`routing.session_affinity`)

Maximize upstream prompt/prefix cache hit rates for **Gemini `cachedContent`**, **Anthropic `cache_control`**, **OpenAI `prompt_cache_key`**, and long-running coding agents across multi-turn conversations and compaction cycles by pinning a `(model, affinity_key)` pair to the same healthy backend:

```yaml
routing:
  session_affinity:
    enabled: true
    ttl: 30m                  # Cross-pod sticky TTL in Valkey/Redis (default 30m)
    header: ""                # Optional custom highest-priority header
    fallback_to_user: false   # Optionally fall back to request "user" field
    models: ["claude-*", "gemini-*", "gpt-5.4-*"] # Optional glob allowlist (empty = all models)
    rebind_on: error          # "error" (default), "quota" (429/overload only), or "never"
    enable_prefix_hash: true  # Compaction-resilient longest-common-prefix message hashing
```

- **Affinity Key Precedence (`ExtractAffinityKey`)**:
  1. `routing.session_affinity.header` (if configured)
  2. `X-Session-ID` → `X-Ogem-Session-ID` → `X-Claude-Session-ID` → `Anthropic-Session-ID`
  3. OpenAI `prompt_cache_key` (in request body or `metadata.prompt_cache_key`, prefixed `pck:`)
  4. `metadata.session_id`
  5. Request `user` field (only when `fallback_to_user: true`)
  6. **Compaction-Resilient Message Prefix Hash (`enable_prefix_hash`)**: Computes progressively shorter leading message prefix hashes (first 4 messages → first 2 → leading `system`/`developer` block → first message). Normal turns match their longest common prefix while coding-agent compaction events still match their stable system/anchor prefix. Raw session IDs and prompt contents are SHA-256 hashed (`ogem:affinity:<sha256>`) and never logged.
- **Rebind Policy (`rebind_on`)**:
  - `error` *(default)* — rebinds to the next healthy HRW candidate on endpoint-health failures while preserving stickiness across `request_scoped`, `context_window`, and `content_policy` errors.
  - `quota` — rebinds only on rate-limit, quota exhaustion, or overload errors.
  - `never` — strictly pinned; refuses automatic rebinding.
- **Subagent Parent Pinning (`PinSubagent` / `ResolveAffinityKey`)**: Subagent sessions can be pinned to their parent coding-agent's affinity key (recursively resolved up to 8 hops, cycle-safe, synced via Valkey `ogem:affinity:subagent:*`) so spawned subagents share the parent's warm prompt cache on the same backend endpoint.
- **HRW + Valkey Failover**: Computes order-independent Highest Random Weight (Rendezvous) hashing (`sha256(sessionID + "\x00" + provider + "/" + region)`) and persists cross-pod bindings in Valkey/Redis for `ttl`. Open circuit breakers and cooled-down endpoints are filtered out first so unhealthy pinned endpoints fail over cleanly.

### Cross-Pod Shared Latency Metrics (`routing.shared_metrics`) & Cold-Leg Warmup (`routing.warmup`)

Keep multi-replica fleets converging on real-time latency without adding hot-path Redis overhead or starving idle legs:

```yaml
routing:
  strategy: latency
  shared_metrics:
    enabled: true
    sync_interval: 5s         # Background pull/publish cadence (default 5s)
    ttl: 5m                   # Valkey key TTL (default 5m)
  warmup:
    enabled: true
    stale_after: 5m           # Consider unused healthy legs stale after 5m
    exploration_rate: 0.05    # Deterministic 1/rate probe cadence (1 in 20 requests)
```

- **Zero Hot-Path Redis Blocking (`shared_metrics`)**: A background ticker periodically merges compact fixed-schema (~170-byte) endpoint snapshots (`pod_id`, `updated_at`, `ema_latency_ns`, `p50_ns`, `p95_ns`, `success_rate`, `sample_count`, capped at `256` endpoints under `ogem:routing:metrics:<provider>/<region>`) using weighted blending (capped merge weight `64`) and publishes only dirty local endpoints. All Valkey I/O occurs strictly outside router locks.
- **Cold-Leg Exploration (`warmup`)**: Whenever a healthy non-primary alternative has not been used for `stale_after` (default `5m`), Ogem deterministically routes `1 / exploration_rate` requests (e.g., 1 in 20 at `0.05`) round-robin to stale healthy legs so recovered or idle endpoints refresh their latency samples and never starve permanently.

---

## 6. Strict Context Compression (`transforms: ["middle-out"]`)

Include `"transforms": ["middle-out"]` to automatically compress over-budget conversations before upstream dispatch without mutating the caller's request:

- **Anchoring**: Preserves leading `system` / `developer` instructions, the first `user` message (original task intent), and the largest contiguous suffix of recent turns that fits within `contextWindow - reserveOutputTokens`.
- **Atomic Tool-Call Pairs**: Conversational turns are grouped into atomic turn units so an assistant `tool_calls` message and its corresponding `tool` result messages are always kept or omitted together—preventing invalid tool-call histories.
- **Fail-Closed Output Reservation (`ApplyMiddleOutTransformStrict`)**: Honors explicit `max_tokens` / `max_completion_tokens` reservations and fails closed with `ErrContextWindowExceeded` whenever the reserved output alone meets/exceeds the context window or non-droppable fixed content (tool schemas, images, framing) plus reserved output still overflows after compression.

---

## 7. Speculative Multi-Region Hedging (`routing.HedgeExecutor`)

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

## 8. 3-State Per-Endpoint Circuit Breakers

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

## 9. Batch Processing (`@batch`, `/v1/batches` & Vertex AI `/v1/messages/batches`)

- **Inline `@batch` Routing**: Append `@batch` to supported OpenAI models (e.g., `"model": "gpt-5.4@batch"`) for transparent batch queueing (up to 50% cost reduction) with payload-based deduplication via deterministic `request_id`.
- **Complete Dual-File Settlement**: Batch polling reads **both** `output_file_id` and `error_file_id`, settling every queued waiter once by matching `custom_id`—cleanly handling partial outputs, per-row errors, expired batches, and missing rows without leaking waiter maps.
- **Direct OpenAI Batch API (`/v1/batches`)**: Create, list, inspect, and cancel batch jobs natively. Completed `output_file_id` and `error_file_id` artifacts are durably staged into the caller's tenant-scoped `/v1/files` namespace.
- **Vertex AI Batch Prediction for Anthropic `/v1/messages/batches` (`vertex_batch`)**: Enable via `vertex_batch` YAML or `OGEM_VERTEX_BATCH_BUCKET` to back Anthropic Message Batches with pure-Go GCS JSONL + Vertex AI `batchPredictionJobs` (`msgbatch_vtx_` IDs):
  - Supports **both Claude-on-Vertex** (default region `us-east5`, normalizing model IDs to `@YYYYMMDD` and injecting `anthropic_version: "vertex-2023-10-16"`) and **Gemini-on-Vertex** (default `gemini_region: "global"`, translating Anthropic Messages rows to Gemini `generateContent` and back to Anthropic Messages JSONL on `/results`).
  - **Atomic Single-Billing (`ifGenerationMatch=0`)**: Writes a GCS marker `batches/{batchID}/billed` with `ifGenerationMatch=0` (412 Precondition Failed fails closed on competing pods) so multi-pod fleets bill each completed batch **at most once** into `usage_callback` at Vertex's 50% batch discount rate.

---

## 10. Declarative Payload Rules (`payload_rules`)

Apply CLIProxyAPI-compatible JSON-path transformations (`gjson`/`sjson`) to request or response bodies without writing custom middleware. Rules always execute in deterministic phase order: **`default` → `override` → `replace` → `filter`**:

```yaml
payload_rules:
  enabled: true
  default:
    - name: "set-default-temperature"
      models: ["gpt-5.4-*", "claude-sonnet-4-6"]
      protocols: ["openai", "anthropic"]
      direction: request           # "request" (default) or "response"
      when:
        - path: "stream"
          equals: true
      params:
        temperature: 0.2
  override:
    - name: "force-reasoning-effort"
      models: ["gpt-5.4-mini"]
      headers:
        X-Mode: "deep*"
      params:
        reasoning_effort: "high"
  replace:
    - name: "rewrite-system-tag"
      models: ["*"]
      path: "messages.0.content"
      pattern: "\\[LEGACY\\]"
      value: "[MODERN]"
  filter:
    - name: "strip-unsupported-fields"
      providers: ["groq"]
      paths: ["metadata", "store"]
```

- **`default`**: Sets a JSON path only if it is absent or `null`.
- **`override`**: Unconditionally sets a JSON path to the configured value.
- **`replace`**: Replaces an existing JSON path's value (or applies a compiled regex `pattern` replacement when `pattern` is set).
- **`filter`**: Deletes one or more JSON `paths` (or keys in `params`) from the payload.
- **Predicates**: Match on glob `models`, `protocols`, `providers`, request `headers`, and `when` JSON-path conditions (`exists`, `equals`, `contains`, `regex`). Inspect active rules via `GET /admin/api/payload-rules`.

---

## 11. Stream Reliability: Keepalives (`keepalive`) & HTTP-200 Overload Failover (`stream_bootstrap`)

### Configurable Keepalives (`keepalive`)

Prevent intermediate load balancers, CDNs, and coding-agent HTTP clients from terminating connections during long extended-thinking stalls:

```yaml
keepalive:
  interval: 15s                # SSE comment frames emitted when stream is idle (0 disables)
  non_stream_interval: 15s     # Leading RFC 8259 whitespace ("\n") on chunked non-stream JSON responses
  comment: ": ogem-keepalive"  # Custom SSE comment line (ignored by all standard EventSource/SDK parsers)
```

- Activity timestamps are tracked lock-free via `atomic.Int64` so active token streaming incurs zero contention, while writes/flushes are serialized under a single mutex so keepalive frames are never interleaved mid-event.

### HTTP-200 `StreamBootstrapBuffering` (`stream_bootstrap`)

Some upstream LLM providers return HTTP `200 OK` on streaming endpoints and then emit an in-stream error event (such as `overloaded_error`, `server_is_overloaded`, `insufficient_quota`, `rate_limit_exceeded`, `resource_exhausted`, or `capacity_exceeded`) before producing any tokens. Normally, once HTTP 200 headers are flushed to the client, failover is impossible.

```yaml
stream_bootstrap:
  max_frames: 48               # Max non-substantive SSE frames buffered before committing (default 48)
  max_bytes: 1048576           # Max raw bytes buffered before committing (default 1 MiB)
  overload_patterns: []        # Extra case-insensitive tokens classified as retryable overload errors
```

- Ogem buffers initial non-substantive frames (up to `max_frames` / `max_bytes`) until the first real content/tool/thinking delta arrives.
- If a retryable overload or empty-EOF condition is detected during bootstrap, Ogem discards the failed stream and **transparently fails over to the next healthy endpoint or fallback model** before committing any bytes to the client. Once substantive output arrives, all buffered frames replay seamlessly with zero token loss. Also guards WebSocket `/v1/responses` & `/backend-api/codex/responses` sessions.

---

## 12. Per-Account `provider_credentials` Pools

Beyond flat `<PROVIDER>_API_KEYS` rotation, `provider_credentials` configures rich per-account pools with independent outbound network proxies, custom headers, model prefix/exclusion routing, priority tiers, and weighted load balancing:

```yaml
credential_strategy: "fill_first" # "fill_first" (default), "weighted", or "round_robin"

provider_credentials:
  openai:
    - id: "us-tier5"
      api_key: "sk-..."
      proxy_url: "socks5://egress-us.example.com:1080" # HTTP, HTTPS, or SOCKS5 outbound proxy isolation
      base_url: ""                 # Optional per-account base URL override
      priority: 1                  # Lower value = higher priority in fill_first
      weight: 10                   # Proportional weight for smooth weighted round-robin
      prefix: ""                   # Optional model prefix required & stripped (e.g. "us/")
      excluded_models: ["gpt-image-*"]
      headers:
        X-Account-Region: "us"
      rpm_limit: 5000
      tpm_limit: 20000000
      enabled: true
    - id: "eu-backup"
      api_key: "sk-..."
      proxy_url: "http://egress-eu.example.com:8080"
      priority: 2
      weight: 5
```

- **Strategies (`credential_strategy` / `OGEM_CREDENTIAL_STRATEGY`)**:
  - `fill_first` *(default)*: Sticks to the lowest-`priority` healthy account until it enters cooldown, maximizing upstream prompt-cache hit rates.
  - `weighted`: Smooth weighted round-robin proportional to each account's `weight`.
  - `round_robin`: Even rotation across eligible accounts.
- **Isolation & Inspection**: Each account builds isolated HTTP/streaming transports (honoring HTTP/HTTPS/SOCKS5 `proxy_url`), enforces independent account- and model-scoped cooldowns, and exposes secret-free masked snapshots via `GET /admin/api/routing/credentials`.

---

## Related Guides

- [1-Click Switch & Migration](migration.md) — Zero-config start, OpenRouter/LiteLLM/CLIProxyAPI migration, and client `ogem env` setup
- [Protocols & APIs](protocols-and-apis.md) — OpenAI, `/api/v1/*`, Anthropic, Gemini, MCP, and OpenRouter attribution & credits
- [Providers & KeyPool](providers.md) — All 17 native/enterprise providers, 120 presets, `GET /v1/providers`, and universal `KeyPool` rotation
- [Security & Operations](security-and-operations.md) — Zero-trust auth, guardrails, `/readyz`, hot-reload, and observability
- [Configuration & Deployment](configuration.md) — Complete `config.yaml` and environment variable reference
- [SDKs & Development](sdks-and-development.md) — Official Go, Python, and JS/TS SDKs
