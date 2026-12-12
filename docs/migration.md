[← Back to README](../README.md)

# 1-Click Switch, Migration & Deployment Guide

Switch to Ogem in under a minute, with **zero `config.yaml` required** for instant startup, zero-daemon ephemeral CLI sessions (`ogem run`), an embeddable in-process Go proxy (`github.com/yanolja/ogem/gateway`), automated 1-command migration from **OpenRouter**, **LiteLLM**, and **CLIProxyAPI**, 1-click cloud & Kubernetes deployments, and a built-in 4-tab **`/admin`** console.

---

## 1. Zero-Config Start (No `config.yaml` Needed)

### One-Line Verified Binary Install

Install the single static Go binary (~25 MB RAM, <20 ms cold start) on Linux or macOS (`x86_64` / `arm64`) with automatic SHA-256 verification against release `checksums.txt` (see [`scripts/install.sh`](../scripts/install.sh)):

```bash
curl -fsSL https://raw.githubusercontent.com/yanolja/ogem/main/scripts/install.sh | sh
```

Optional installer overrides: `OGEM_VERSION=v1.0.0`, `OGEM_INSTALL_DIR=/usr/local/bin`, `OGEM_REPO=yanolja/ogem`.

### Instant Start with Environment Variables Only

No `config.yaml` is needed. Export your gateway key and any provider key(s), and Ogem automatically scans all **17 native/enterprise providers** and **120 declarative presets** (137 total), honors multi-account `<PROVIDER>_API_KEYS` pools, and synthesizes December 2026 flagship catalogs, `auto_router` tiers, and cross-provider `fallback_models`:

```bash
OPEN_GEMINI_API_KEY="ogem_secret" \
OPENAI_API_KEY="sk-..." \
CLAUDE_API_KEY="sk-ant-..." \
ogem
```

Want to include local inference engines automatically? Pass `--detect-local` (or set `DETECT_LOCAL=true`) to probe **Ollama** (`:11434`), **LM Studio** (`:1234`), **vLLM** (`:8000`), and **SGLang** (`:30000`) concurrently within a bounded `250ms` timeout and register discovered models at `$0` cost:

```bash
OPEN_GEMINI_API_KEY="ogem_secret" ogem --detect-local
```

> **Fail-closed security by default:** Ogem refuses unauthenticated requests unless `ALLOW_UNAUTHENTICATED=true` is explicitly set for local development. Always set `OPEN_GEMINI_API_KEY` (or enable virtual keys) in shared or production environments.

### Built-In CLI Subcommands

| Command | Purpose |
|---|---|
| `ogem [--config path] [--detect-local]` | Start the gateway (falls back to zero-config auto-discovery when `config.yaml` is absent or `AUTO_DISCOVER=true`). |
| `ogem run [flags] -- <cmd> [args...]` | Launch an ephemeral in-process proxy on `127.0.0.1:0` with a fresh 256-bit session token, inject client env vars, run `<cmd>`, and shut down on exit (zero daemon, zero `eval`). |
| `ogem init` | Generate a clean, secret-free starter `config.yaml` and companion `.env` with cryptographically random `ogem_` and `ogem_master_` tokens (`chmod 600 .env`). |
| `ogem doctor` | Run self-checks on config syntax, fail-closed auth posture, detected providers, multi-account pools, and local/upstream reachability. |
| `ogem providers` | List all 137 built-in providers with category, auth env var hints, ZDR status, and active state. |
| `ogem env --target <client> [--shell sh\|fish\|powershell]` | Emit strictly shell-escaped environment exports for Claude Code, Codex, Gemini CLI, OpenRouter, Cursor, OpenAI, or `all`. |
| `ogem migrate --from <litellm\|cliproxyapi> <src>` | Translate an existing LiteLLM or CLIProxyAPI YAML into an Ogem `config.yaml` + secret-separated `.env` draft. |
| `ogem version` | Print build version and Git commit metadata. |

```bash
# Generate starter config.yaml + .env, verify health, and inspect providers
ogem init
ogem doctor
ogem providers
```

---

## 2. 1-Click Replace OpenRouter

To move an existing OpenRouter app, SDK, or coding agent onto Ogem, **change only the base host**:

```text
https://openrouter.ai/api/v1  →  http://localhost:8080/api/v1
```

Every OpenAI & OpenRouter endpoint under `/v1/*` is natively aliased at **`/api/v1/*`**, so existing clients keep working without changing paths. Or switch your shell in one command:

```bash
eval "$(ogem env --target openrouter)"
```

### Full OpenRouter Feature Parity

| OpenRouter Feature | Ogem Native Support |
|---|---|
| **Base Path & Discovery** | Both `/v1/*` and `/api/v1/*` aliases (`/api/v1/chat/completions`, `/api/v1/models` with per-token decimal string pricing + `?zdr=true` / `?output_modalities=`, `/api/v1/models/count`, `/api/v1/models/{author}/{slug}/endpoints`, `/api/v1/endpoints/zdr`, `/api/v1/embeddings/models`, `/api/v1/key`, `/api/v1/auth/key`, `/api/v1/generation`, `/api/v1/credits`). |
| **Auto & Free Meta-Routers** | `"model": "ogem/auto"` or `"openrouter/auto"` (or `"auto"`) routes across `fast`, `balanced`, and `frontier` complexity tiers; `"model": "openrouter/free"` or `"ogem/free"` routes strictly across `$0` free and local endpoints. |
| **Model Variant Suffixes** | `:nitro` (highest throughput), `:floor` (lowest USD/1M price), `:free` (`$0/$0` free/local only), `:thinking` (`reasoning_effort: "high"`), `:online` (web-search models like `sonar-pro`), `:exacto` (`require_parameters: true` for high-reliability tool/structured-output routing). Ollama tags (`qwen3.8:27b`, `llama4:scout`), Bedrock tags (`:0`), and `@batch` qualifiers are preserved verbatim. |
| **Named Presets** | `"model": "@preset/<name>"` (or inside `models[]`) resolves reusable `presets:` blocks in `config.yaml` (`model`, `models`, `system_prompt`, `temperature`, `max_tokens`, `reasoning_effort`, `provider`, `transforms`). |
| **Fallback Array, `provider` Routing, `reasoning` & `plugins`** | Per-request `models: [...]` fallback list (with per-candidate variant suffixes and `@preset/<name>` support), unified `reasoning` & `plugins` extensions, plus full `provider` preferences (`order`, `only`, `ignore`, `allow_fallbacks`, `sort` string or `{"by", "partition"}`, `require_parameters`, `quantizations`, `preferred_min_throughput`, `preferred_max_latency`, `zdr`, `data_collection`, `max_price`), failing closed when no endpoint matches. |
| **Context Compression** | `transforms: ["middle-out"]` preserves system instructions, first user turn, and recent atomic tool-call turns. |
| **Attribution, Usage Cost & Credits** | `GET /api/v1/key`, `GET /v1/generation?id=...`, `GET /v1/auth/key`, `GET /v1/credits`, `usage.cost` on responses, plus `HTTP-Referer`, `X-Title`, `X-OpenRouter-Title`, and `X-OpenRouter-Categories` attribution headers. |

```bash
# Example: OpenRouter client pointed directly at Ogem /api/v1 with variant, routing & attribution
curl http://localhost:8080/api/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY" \
  -H "HTTP-Referer: https://myapp.example.com" \
  -H "X-OpenRouter-Title: My Coding Assistant" \
  -H "X-OpenRouter-Categories: coding-agent" \
  -d '{
    "model": "claude-sonnet-5-5:exacto",
    "models": ["claude-sonnet-5-5:exacto", "gpt-6.2-sol:floor", "openrouter/free"],
    "provider": {
      "order": ["vertex/us-central1", "claude", "openai"],
      "ignore": ["novita"],
      "allow_fallbacks": true,
      "require_parameters": true,
      "sort": {"by": "throughput", "partition": "none"},
      "zdr": true,
      "data_collection": "deny",
      "max_price": {"prompt": 10.0, "completion": 40.0}
    },
    "reasoning": {"effort": "high"},
    "transforms": ["middle-out"],
    "messages": [
      {"role": "user", "content": "Review this Go mutex pattern for lock contention."}
    ]
  }'

# Inspect caller key info, generation cost, and credit balance
curl "http://localhost:8080/api/v1/key" -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
curl "http://localhost:8080/api/v1/generation?id=chatcmpl-..." -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
curl "http://localhost:8080/api/v1/credits" -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
```

Define reusable `@preset/<name>` shortcuts in `config.yaml` (hot-reloadable via `SIGHUP` or `POST /admin/api/reload`):

```yaml
presets:
  code-review:
    model: claude-opus-5-5
    models: ["claude-opus-5-5", "gpt-6.2-astra", "gemini-4-carbon"]
    system_prompt: "You are a strict Go and distributed-systems code reviewer."
    temperature: 0.2
    reasoning_effort: high
    transforms: ["middle-out"]
    provider:
      zdr: true
      sort: throughput
```

---

## 3. 1-Click Replace LiteLLM

Replace Python + Postgres + Prisma overhead with a single Go binary using the built-in LiteLLM config migrator:

```bash
ogem migrate --from litellm litellm_config.yaml --output config.yaml --env .env
chmod 600 .env
```

### What `ogem migrate --from litellm` Translates Automatically

- **`model_list` & provider prefixes**: Maps `openai/`, `anthropic/`, `gemini/`, `vertex_ai/`, `bedrock/`, `azure/`, `together_ai/`, `fireworks_ai/`, `hosted_vllm/`, `lm_studio/`, `nvidia_nim/`, `jina_ai/`, `friendliai/`, all 120 compat presets, and custom `api_base` endpoints into Ogem's `providers:` block (including `rpm`, `tpm`, Azure deployment mappings, Bedrock regions, and Vertex project/locations).
- **Aliases & fallbacks**: Converts custom `model_name` entries into `model_aliases`, and maps `router_settings.fallbacks` and `litellm_settings.fallbacks` into `fallback_models` alongside routing strategies.
- **Zero secret leakage**: Preserves `os.environ/VAR_NAME` and `os.getenv/VAR_NAME` references as environment hints without ever dereferencing process env vars. Any inline `api_key` or `general_settings.master_key` is stripped from `config.yaml` and written exclusively into `.env` (enforced by a post-generation secret-leak invariant).

### LiteLLM Proxy Drop-In Endpoints & Auth

Existing LiteLLM clients, dashboards, and Kubernetes health checks work against Ogem without rewriting URLs or headers:

- **Auth Header**: Accepts LiteLLM's **`x-litellm-api-key`** header (as a fallback when `Authorization` and `x-api-key` are absent).
- **Probes**: `GET /health/liveliness` and `GET /health/readiness`.
- **Model, Key & Utility Routes**: `GET /model/info`, `GET /v1/model/info`, `GET /key/info`, `POST /key/generate` (master-key guarded), `POST /spend/calculate`, and `POST /utils/token_counter`.
- **Root-Level Aliases**: `POST /rerank`, `POST /chat/completions`, `POST /completions`, `POST /embeddings`, `GET /models`, and `POST /responses`.

See [LiteLLM Proxy Drop-In Routes](protocols-and-apis.md#6-litellm-proxy-drop-in-routes) for the complete route and auth table.

```bash
# Review warnings, validate with doctor, and start Ogem
set -a && source .env && set +a
ogem doctor --config config.yaml
ogem --config config.yaml
```

---

## 4. 1-Click Replace CLIProxyAPI (Claude Code, Codex, Gemini CLI, Cursor)

Migrate an existing CLIProxyAPI configuration in one command:

```bash
ogem migrate --from cliproxyapi config.yaml --output ogem.yaml --env .env
chmod 600 .env
```

### What `ogem migrate --from cliproxyapi` Translates Automatically

- **Universal multi-account `KeyPool` rotation across all 137 providers**: Consolidates `claude-api-key`, `gemini-api-key`, `codex-api-key`, `openai-api-key`, and `openai-compatibility` keys into comma-separated `<PROVIDER>_API_KEYS` entries in `.env` (with automatic round-robin scheduling and per-key `429`/`401`/`403` exponential cooldown failover).
- **Alias rules**: Converts `oauth-model-alias` and per-model `alias` fields into Ogem's glob-capable `model_aliases`.
- **Gateway auth separation**: Moves CLIProxyAPI `api-keys` out of YAML and into `OPEN_GEMINI_API_KEY` in `.env`.

### Connect Any Coding Agent in 1 Command

`ogem env` emits strictly single-quoted, injection-safe shell exports for POSIX `sh`/`bash`/`zsh` (default), `--shell fish`, or `--shell powershell`:

```bash
# Claude Code (sets ANTHROPIC_BASE_URL, ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN)
eval "$(ogem env --target claude-code)"

# OpenAI Codex CLI (sets OPENAI_BASE_URL -> /v1, OPENAI_API_KEY)
eval "$(ogem env --target codex)"

# Google Gemini CLI (sets GOOGLE_GEMINI_BASE_URL, GEMINI_API_KEY)
eval "$(ogem env --target gemini-cli)"

# OpenRouter SDK / CLI (sets OPENROUTER_BASE_URL -> /api/v1, OPENROUTER_API_KEY)
eval "$(ogem env --target openrouter)"

# Also supported: --target cursor, --target openai, --target all
# Customize target URL/key or shell:
ogem env --target all --url https://ai.example.com --shell fish
```

### Remap Hardcoded Agent Model Names (`model_aliases`)

Claude Code, Cursor, and Codex often send fixed model IDs. Use `model_aliases` (exact case-insensitive or `*` glob wildcards, single-hop cycle-safe, preserving `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto` suffixes) to route them transparently to any cloud or local model:

```yaml
model_aliases:
  # Route Claude Code tiers across multi-provider or local backends
  "claude-opus-*": "gpt-6.2-astra"
  "claude-sonnet-*": "qwen3.8:27b"       # e.g., local Ollama/vLLM via --detect-local
  "claude-haiku-*": "gemini-3.5-flash-lite"

  # Point Cursor / Codex shortcuts to Ogem auto-routing or presets
  "gpt-5.4": "ogem/auto"
  "fast": "gpt-6-luna:nitro"
```

### Honest Authentication & Compliance Note

Ogem **does not** import or scrape consumer subscription OAuth tokens/cookies (such as CLIProxyAPI `auth-dir` sessions) that violate provider Terms of Service. Instead, Ogem provides first-class, compliant production credentials:

- **Official provider API keys** & universal multi-account **`KeyPool` (`<PROVIDER>_API_KEYS`)** across all 137 providers
- **Google Cloud Application Default Credentials (ADC)** for unified Vertex AI (Gemini & Claude on Vertex; legacy alias `vclaude`) and Vertex Model Garden
- **AWS IAM Roles / SSO / STS** for AWS Bedrock
- **Enterprise OAuth2 / IBM Cloud IAM / RSA PEM JWT** for gateway & enterprise backends

When migrating a CLIProxyAPI config that references `oauth-model-alias` or `auth-dir`, `ogem migrate` preserves all your model alias mappings and emits a clear warning to configure official API keys, `<PROVIDER>_API_KEYS`, or GCP ADC.

---

## 5. In-Process Proxy: Ephemeral CLI (`ogem run`) & Embeddable Go SDK (`gateway`)

Need Ogem without managing a long-running background daemon, either around a single coding agent session or embedded directly inside your own Go binary? Ogem ships both a one-shot CLI wrapper (`ogem run`) and a first-class embeddable Go package (`github.com/yanolja/ogem/gateway`).

### One-Shot Ephemeral CLI Proxy (`ogem run`)

Wrap Claude Code, Codex, Gemini CLI, or any other tool in a single command with **zero background daemon, zero `eval`, and zero port conflicts**:

```bash
# Run Claude Code through an ephemeral per-session Ogem proxy
OPENAI_API_KEY="sk-..." CLAUDE_API_KEY="sk-ant-..." ogem run -- claude

# Auto-probe local Ollama/LM Studio/vLLM/SGLang and launch Codex CLI
ogem run --detect-local -- codex

# Target Gemini CLI explicitly
ogem run --target gemini-cli -- gemini
```

| Flag | Default | Purpose |
|---|---|---|
| `--config <path>` | `config.yaml` | YAML config path (automatically falls back to zero-config auto-discovery when absent). |
| `--auto` | `false` | Force zero-config environment auto-discovery even if `config.yaml` exists. |
| `--detect-local` | `false` | Probe local inference servers (Ollama, LM Studio, vLLM, SGLang) during auto-discovery. |
| `--target <name>` | `all` | Client environment preset to inject: `all`, `claude-code`, `codex`, `gemini-cli`, `openai`, `openrouter`, or `cursor`. |
| `--listen <addr>` | `127.0.0.1:0` | Loopback bind address for the ephemeral session proxy (`:0` selects a free OS port). |

**Why `ogem run` beats managing a background daemon for local coding agents:**

- **Zero background daemon & zero port conflicts**: Binds `127.0.0.1:0` for the exact lifetime of `<cmd>` and shuts down cleanly on exit, so you can run unlimited concurrent agent terminals side-by-side.
- **Automatic 256-bit ephemeral per-session token & key isolation**: Generates a random 256-bit session token and injects `OGEM_BASE_URL`, `OGEM_API_KEY`, and target client env vars (`ANTHROPIC_*`, `OPENAI_*`, `GOOGLE_GEMINI_*`, `OPENROUTER_*`) into the child process, keeping your real upstream provider API keys isolated inside `ogem` and never exposed to the child CLI.
- **TUI-safe quiet output**: Suppresses noisy gateway logs on stdout/stderr so interactive terminal UIs (Claude Code, Codex, Gemini CLI) render cleanly.
- **Clean signal forwarding & exit-code propagation**: Forwards OS signals cleanly to the child process and exits with the child's exact status code.

### Embeddable In-Process Go Proxy (`github.com/yanolja/ogem/gateway`)

Construct an embeddable `*gateway.Service` with the immutable fluent `gateway.NewBuilder()` API:

- **Config & discovery**: `WithConfig(cfg)`, `WithConfigPath(path)`, `WithAutoDiscover(bool)`, `WithDetectLocal(bool)`
- **Networking & runtime**: `WithListenAddr(addr)`, `WithPort(port)`, `WithLogger(logger)`, `WithStateManager(sm)`
- **Extensibility & lifecycle**: `WithEndpoint(ep, models...)`, `WithMiddleware(mw)`, `WithDisablePingLoop(bool)`, `WithDisableTracing(bool)`, `.Build(ctx)`

Once built, `*gateway.Service` supports **3 in-process modes**, plus atomic `svc.Reload(ctx)` and idempotent `svc.Close(ctx)` (safe to call across all 3 modes):

#### Mode A: Zero-Socket Direct Go Calls (0 TCP sockets, 0 JSON framing)

Call `svc.ChatCompletion(ctx, req)` or `svc.ChatCompletionStream(ctx, req)` directly through the full routing, alias/preset, failover, circuit-breaker, hedging, guardrails, and caching pipeline. Register custom in-process `provider.AiEndpoint` implementations via `WithEndpoint` or dynamically via `svc.RegisterEndpoint(ep, models...)` (preserved across `Reload(ctx)`):

```go
svc, err := gateway.NewBuilder().
	WithConfig(&config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       tmpDir,
	}).
	WithEndpoint(ep, "demo-model").
	Build(context.Background())
if err != nil {
	panic(err)
}
defer func() { _ = svc.Close(context.Background()) }()

prompt := "Hello from Go"
resp, err := svc.ChatCompletion(context.Background(), &openai.ChatCompletionRequest{
	Model: "demo-model",
	Messages: []openai.Message{
		{Role: "user", Content: &openai.MessageContent{String: &prompt}},
	},
})
if err != nil {
	panic(err)
}
fmt.Println(*resp.Choices[0].Message.Content.String)

// Streaming directly over typed Go channels (no HTTP/SSE framing):
chunkCh, errCh := svc.ChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
	Model:    "demo-model",
	Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &prompt}}},
})
for chunk := range chunkCh {
	_ = chunk // handle typed *openai.ChatCompletionStreamResponse
}
if err := <-errCh; err != nil {
	panic(err)
}
```

#### Mode B: Zero-Socket In-Process HTTP (0 TCP sockets, full SSE streaming)

Access the full OpenAI (`/v1/*`), OpenRouter (`/api/v1/*`), Anthropic (`/v1/messages`), Gemini (`/v1beta/*`), MCP (`/v1/mcp`), and control-plane HTTP surface in memory with **zero TCP ports**:

- **`svc.Handler()`**: Mount the canonical `http.Handler` inside any Go `http.Server`, Chi, Gin, or Echo router.
- **`svc.RoundTripper()` & `svc.HTTPClient()`**: Streaming-safe `io.Pipe` transport (`gateway.NewInProcessRoundTripper`) that plugs straight into official OpenAI, Anthropic, Gemini, or Ogem Go SDKs via their custom `*http.Client` option:

```go
svc, err := gateway.NewBuilder().
	WithConfig(&config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       tmpDir,
	}).
	WithEndpoint(ep, "demo-model").
	Build(context.Background())
if err != nil {
	panic(err)
}
defer func() { _ = svc.Close(context.Background()) }()

// Zero TCP sockets: requests execute directly in memory via svc.HTTPClient().
req, err := http.NewRequestWithContext(
	context.Background(),
	http.MethodPost,
	"http://ogem.local/api/v1/chat/completions",
	strings.NewReader(`{"model":"demo-model","messages":[{"role":"user","content":"hi"}]}`),
)
if err != nil {
	panic(err)
}
req.Header.Set("Content-Type", "application/json")

resp, err := svc.HTTPClient().Do(req)
if err != nil {
	panic(err)
}
defer func() { _ = resp.Body.Close() }()

var parsed openai.ChatCompletionResponse
if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
	panic(err)
}
fmt.Println(resp.StatusCode, *parsed.Choices[0].Message.Content.String)
```

#### Mode C: Embedded Loopback / Network Server (`Start` & `Run`)

Bind a hardened `net/http.Server` on an ephemeral loopback port (`127.0.0.1:0`) or explicit network address, either non-blocking with `svc.Start(ctx)` (returns `baseURL`, also readable via `svc.URL()` / `svc.Addr()`) or blocking CLIProxyAPI-style with `svc.Run(ctx)`:

```go
svc, err := gateway.NewBuilder().
	WithConfig(&config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       tmpDir,
	}).
	WithListenAddr("127.0.0.1:0").
	Build(context.Background())
if err != nil {
	panic(err)
}
defer func() { _ = svc.Close(context.Background()) }()

baseURL, err := svc.Start(context.Background()) // or blocking: err = svc.Run(ctx)
if err != nil {
	panic(err)
}

req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/healthz", nil)
if err != nil {
	panic(err)
}
resp, err := (&http.Client{}).Do(req)
if err != nil {
	panic(err)
}
_, _ = io.ReadAll(resp.Body)
_ = resp.Body.Close()
fmt.Println(resp.StatusCode)
```

### Ogem `gateway` vs. CLIProxyAPI `sdk/cliproxy`

| Capability | **Ogem (`github.com/yanolja/ogem/gateway`)** | CLIProxyAPI (`sdk/cliproxy`) |
|---|---|---|
| **Builder & Blocking Server** | Immutable `gateway.NewBuilder()...Build(ctx)` + `Start(ctx)` (`127.0.0.1:0` → `URL()`) & blocking `Run(ctx)` + `Reload(ctx)` / idempotent `Close(ctx)` | `cliproxy.NewBuilder()...Build()` + blocking `Run(ctx)` |
| **Zero-Socket Direct Go Calls** | **Native**: `ChatCompletion` & `ChatCompletionStream` (0 TCP sockets, 0 JSON framing) | Not available (requires TCP listener) |
| **Zero-Socket In-Process HTTP** | **Native**: `Handler()`, `RoundTripper()`, & `HTTPClient()` with live SSE streaming for Go SDK injection & router mounting | Not available (requires TCP listener) |
| **Custom In-Process Providers & Middleware** | `WithEndpoint(ep, models...)` / `RegisterEndpoint` (preserved across `Reload`) + `WithMiddleware` | Custom translator / server hooks |
| **One-Shot Ephemeral CLI Proxy** | **`ogem run -- <cmd>`** (`127.0.0.1:0`, isolated 256-bit session token, TUI-safe quiet logs, exit-code propagation) | Background server + manual env setup |
| **Protocols & Enterprise Controls** | 137 providers + 3-way OpenAI (`/api/v1/*`) / Anthropic / Gemini v1beta + MCP + guardrails + Valkey HA | Consumer CLI / OAuth pools + OpenAI / Claude / Gemini CLI |

---

## 6. 1-Click Cloud & Kubernetes Deploy

Every deployment artifact ships ready to run with `AUTO_DISCOVER=true`, `/healthz` health checks, and non-root container execution (UID `10001`).

### Render (1-Click Blueprint)

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/yanolja/ogem)

Defined in [`render.yaml`](../render.yaml): builds from `Dockerfile`, mounts a 1 GB persistent disk at `/app/data` (`KEY_STORE_PATH` & `FILE_STORAGE_DIR`), enables `AUTO_DISCOVER=true` and `/metrics`, auto-generates `OPEN_GEMINI_API_KEY` and `MASTER_API_KEY`, and prompts you for your provider keys (`OPENAI_API_KEY`, `CLAUDE_API_KEY`, `GENAI_STUDIO_API_KEY`, `DEEPSEEK_API_KEY`, or any of the 137 providers).

### Railway

[![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/new/github?repo=https://github.com/yanolja/ogem)

Defined in [`railway.toml`](../railway.toml): builds the `Dockerfile`, configures `/healthz` healthchecks with automatic restart on failure. Set `OPEN_GEMINI_API_KEY`, `AUTO_DISCOVER=true`, and at least one provider API key in Railway service variables.

### Fly.io

Defined in [`fly.toml`](../fly.toml) (512 MB shared VM, persistent `ogem_data` volume at `/app/data`, `AUTO_DISCOVER=true`, forced HTTPS, `/healthz` checks):

```bash
fly launch --no-deploy
fly secrets set \
  OPEN_GEMINI_API_KEY="$(openssl rand -hex 24)" \
  MASTER_API_KEY="$(openssl rand -hex 24)" \
  OPENAI_API_KEY="sk-..." \
  CLAUDE_API_KEY="sk-ant-..."
fly deploy
```

### Kubernetes Helm Chart

Defined in [`deploy/helm/ogem/`](../deploy/helm/ogem/) ([`Chart.yaml`](../deploy/helm/ogem/Chart.yaml), [`values.yaml`](../deploy/helm/ogem/values.yaml)) with read-only root filesystem, non-root `UID 10001`, `/healthz` liveness + `/readyz` readiness probes, Prometheus scrape annotations, and optional PVC/ConfigMap:

```bash
# Quick install with inline secrets (or use --set existingSecret=ogem-secrets in GitOps)
helm install ogem ./deploy/helm/ogem \
  --set secrets.OPEN_GEMINI_API_KEY="ogem_secret" \
  --set secrets.MASTER_API_KEY="ogem_master_secret" \
  --set secrets.OPENAI_API_KEY="sk-..." \
  --set secrets.CLAUDE_API_KEY="sk-ant-..." \
  --set persistence.enabled=true
```

### Docker Compose (Ogem + Valkey 8 AOF + Prometheus)

Defined in [`docker-compose.yml`](../docker-compose.yml):

```bash
cp .env.template .env
# Edit .env: set OPEN_GEMINI_API_KEY and at least one provider key
docker compose up -d
curl -fsS http://localhost:8080/healthz
```

---

## 7. Built-In 4-Tab Admin Console (`/admin`)

Open **`http://localhost:8080/admin`** directly from the single Ogem binary, with zero external Node/React frontend or database required. The UI enforces strict CSP headers and keeps your Master Key **strictly in browser memory** (never in URLs, cookies, or `localStorage`).

| Tab | Capabilities & Backing Endpoints |
|---|---|
| **1. Overview** | Real-time KPI cards (requests, active requests, tokens, USD cost, active keys, endpoints, uptime, memory, goroutines), 1-click **Reload Config** (`POST /admin/api/reload`), optional 10s auto-refresh, and **Account Pool Health** (`GET /admin/api/accounts` showing healthy vs. cooling keys per provider/region). |
| **2. Virtual Keys & Quick Connect** | Issue and revoke scoped virtual keys (`GET /admin/api/keys`, `POST /admin/api/keys/create`, `DELETE /admin/api/keys/delete`) with USD budgets, request caps, and model allowlists, plus 1-click copy-paste **Quick Connect** snippets for **Claude Code**, **Codex / OpenAI / Cursor**, **Gemini CLI**, **OpenRouter Drop-In** (`/api/v1`), and **MCP Client** (`/v1/mcp`). |
| **3. 137 Providers Explorer** | Searchable, filterable catalog (`GET /admin/api/providers`) across all 137 built-in providers with **Configured / Available** status toggle, category filter, **ZDR Only** filter, and live multi-account counts. |
| **4. API Playground** | Send live prompts across **OpenAI** (`/v1/chat/completions`), **Anthropic** (`/v1/messages`), and **Gemini** (`/v1beta/models/{model}:generateContent`) and inspect `X-Ogem-Provider`, `X-Ogem-Model`, `X-Ogem-Latency-Ms`, `X-Ogem-Cost-USD`, `X-Ogem-Cache`, and `X-Ogem-Hedged` headers alongside raw JSON responses. |

---

## Related Guides

- [Protocols & APIs](protocols-and-apis.md): OpenAI, `/api/v1/*` OpenRouter aliases, Anthropic `/v1/messages`, Gemini `/v1beta/*`, MCP Gateway, and `/v1/credits`
- [Providers & KeyPool](providers.md): All 17 native/enterprise providers, 120 declarative presets, `GET /v1/providers`, and `KeyPool` rotation
- [Routing & Reliability](routing-and-reliability.md): `ogem/auto`, `openrouter/free`, `:nitro`/`:floor`/`:free`/`:thinking`/`:online`/`:exacto` variants, `@preset/<name>`, `model_aliases`, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md): Fail-closed `auth.Gate`, guardrails, streaming PII redaction, caching, and observability
- [Configuration & Deployment](configuration.md): Complete `config.yaml`, environment variables, and deployment reference
- [SDKs & Development](sdks-and-development.md): Official Go, Python, and JS/TS SDKs and local build/test workflows
