[← Back to README](../README.md)

# Providers & Multi-Account KeyPool

Ogem ships with **33+ built-in first-class providers**—**14 native & enterprise adapters** plus **19 declarative OpenAI-compatible presets** powered by a multi-account `KeyPool`—and supports arbitrary custom OpenAI-compatible endpoints via `config.yaml`.

---

## 1. Native & Enterprise Providers (14 Built-In)

| Provider | Config Key | Auth Env / Method | Representative December 2026 Models |
|---|---|---|---|
| **OpenAI** | `openai` | `OPENAI_API_KEY` | `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.6`, `gpt-5.4`, `gpt-5.4-mini`, `gpt-5.4-nano`, `text-embedding-3-large`, `gpt-image-1.5`, `gpt-4o-transcribe`, `gpt-4o-mini-tts` |
| **Azure OpenAI** | `azure` | `AZURE_OPENAI_API_KEY` + `AZURE_OPENAI_ENDPOINT` | `gpt-6.2-sol`, `gpt-5.4`, `gpt-5.4-mini`, `text-embedding-3-large` (custom deployment map via `azure_deployments` / `AZURE_OPENAI_DEPLOYMENTS`) |
| **Anthropic** | `claude` | `CLAUDE_API_KEY` | `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-opus-4-8`, `claude-sonnet-4-6`, `claude-haiku-4-5` |
| **Vertex Claude** | `vclaude` | `GOOGLE_CLOUD_PROJECT` + GCP ADC | Multi-region Vertex-hosted Claude 5.x & 4.x |
| **Google AI Studio** | `studio` | `GENAI_STUDIO_API_KEY` | `gemini-4-carbon`, `gemini-4-argon`, `gemini-4-neon`, `gemini-4-hydrogen`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`, `gemini-embedding-2`, `gemini-3.8-flash-tts`, `gemini-nano-banana-2.1`, `imagen-4.0-generate-001` |
| **Google Vertex AI** | `vertex` | `GOOGLE_CLOUD_PROJECT` + GCP ADC | Multi-region Gemini 4 / 3.8 / 3.5 series, `gemini-embedding-2`, `imagen-4.0-generate-001`, `gemini-nano-banana-2.1`, fine-tuned endpoints |
| **Vertex Model Garden** | `modelgarden` | `MODEL_GARDEN_PROJECT` + GCP ADC | `meta/llama-4-scout-17b-16e-instruct-maas`, `deepseek-ai/deepseek-v3.2-maas`, `qwen/qwen3.8-27b-maas` |
| **AWS Bedrock** | `bedrock` | AWS IAM role or `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` | Cross-region Claude 5.x / 4.x, Amazon Nova (`nova-pro`, `nova-lite`, `nova-micro`, `nova-canvas`), Meta Llama, Amazon Titan (`titan-text`, `titan-embed-text-v2`) |
| **Cohere** | `cohere` | `COHERE_API_KEY` | `command-a-plus-05-2026`, `command-a-03-2025`, `command-a-reasoning-08-2025`, `embed-v4.0`, `rerank-v4.0-pro`, `rerank-v4.0-fast` |
| **Groq** | `groq` | `GROQ_API_KEY` | `openai/gpt-oss-120b`, `openai/gpt-oss-20b`, `qwen/qwen3.8-27b`, `whisper-large-v3-turbo` |
| **Mistral AI** | `mistral` | `MISTRAL_API_KEY` | `mistral-large-4-0`, `mistral-medium-3-5`, `mistral-small-2603`, `codestral-latest` |
| **xAI** | `xai` | `XAI_API_KEY` | `grok-4.7`, `grok-4.6`, `grok-4.20-reasoning`, `grok-4.20-non-reasoning`, `grok-code-fast` |
| **OpenRouter** | `openrouter` | `OPENROUTER_API_KEY` | `openai/gpt-6.2-sol`, `anthropic/claude-sonnet-5-5`, `google/gemini-4-carbon`, `x-ai/grok-4.7` |
| **HuggingFace** | `huggingface` | `HUGGINGFACE_API_KEY` | `Qwen/Qwen3.8-27B-Instruct`, `meta-llama/Llama-4-Scout-17B-16E-Instruct`, `openai/gpt-oss-120b` |

### Native Adapter Highlights

- **Anthropic Claude (`claude`) & Vertex Claude (`vclaude`)**:
  - Maps root JSON Schema `properties`, `required`, and extra fields directly onto Anthropic's `ToolInputSchemaParam` (eliminating double-nested `input_schema` issues).
  - Accounts for uncached, `cache_read`, and `cache_creation` prompt tokens across both sync and streaming responses (with provider-aware prompt-cache read/write billing using a 1.25× default cache-creation multiplier).
  - Strictly respects explicit `max_tokens` / `max_completion_tokens` caps when extended thinking or `reasoning_effort` is enabled—clamping thinking budgets rather than silently inflating caller output limits.
  - Enforces a shared per-request `image.Budget` across all multimodal image inputs.
- **Google AI Studio (`studio`) & Google Vertex AI (`vertex`)**:
  - Supports native embeddings (`gemini-embedding-2`) and image generation across both Imagen 4 (`imagen-4.0-generate-001`) and multimodal Gemini image models (`gemini-nano-banana-2.1`).
  - Uses cycle-safe recursive `$ref`/`$defs` schema expansion (bounded to max depth `32` and max `2048` nodes while preserving shared DAG definitions).
  - Forwards explicit `safetySettings` without overriding to `BLOCK_NONE`, preserves base64 `thoughtSignature` tokens across sync and streaming turns, and enforces the shared per-request `image.Budget`.
- **Vertex AI Model Garden (`modelgarden`)**:
  - Routes MaaS open-weight models (`meta/llama-4-scout-17b-16e-instruct-maas`, `deepseek-ai/deepseek-v3.2-maas`, `qwen/qwen3.8-27b-maas`) to Google's OpenAI-compatible global (`aiplatform.googleapis.com`) or regional (`<region>-aiplatform.googleapis.com`) endpoints using Application Default Credentials (`MODEL_GARDEN_PROJECT`, `MODEL_GARDEN_REGION`, default `global`).
- **AWS Bedrock (`bedrock`)**:
  - Implements native synchronous and streaming invocation across Anthropic Claude 5.x/4.x, Amazon Nova (`nova-pro`, `nova-lite`, `nova-micro`), Meta Llama, and Amazon Titan text models, plus Titan embeddings (`amazon.titan-embed-text-v2:0`) and Nova Canvas image generation (`amazon.nova-canvas-v1:0`).

---

## 2. Declarative Built-In Presets (19 Presets via `provider/compat`)

Every preset runs on Ogem's unified OpenAI-compatible runtime with automatic multi-account `KeyPool` rotation, cross-origin redirect rejection, bounded SSE scanning (4 MiB max line size), and `90s` stream idle timeout protection.

| Preset | Auth Env (Single / Multi-Key) | Default Base URL | ZDR | Capabilities & Representative Models |
|---|---|---|---|---|
| `deepseek` | `DEEPSEEK_API_KEY` / `DEEPSEEK_API_KEYS` | `https://api.deepseek.com/v1` | No | Chat, Stream, Completions (`deepseek-chat`, `deepseek-reasoner`) |
| `together` | `TOGETHER_API_KEY` / `TOGETHER_API_KEYS` | `https://api.together.xyz/v1` | No | Chat, Stream, Embeddings, Rerank, Images (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `fireworks` | `FIREWORKS_API_KEY` / `FIREWORKS_API_KEYS` | `https://api.fireworks.ai/inference/v1` | Yes | Chat, Stream, Embeddings, Images, Audio, Completions (`accounts/fireworks/models/deepseek-v3p1`) |
| `perplexity` | `PERPLEXITY_API_KEY` / `PERPLEXITY_API_KEYS` | `https://api.perplexity.ai` | Yes | Chat, Stream (`sonar-pro`, `sonar-reasoning-pro`, `sonar`) |
| `cerebras` | `CEREBRAS_API_KEY` / `CEREBRAS_API_KEYS` | `https://api.cerebras.ai/v1` | Yes | Chat, Stream (`llama-4-scout-17b-16e-instruct`) |
| `sambanova` | `SAMBANOVA_API_KEY` / `SAMBANOVA_API_KEYS` | `https://api.sambanova.ai/v1` | Yes | Chat, Stream (`Meta-Llama-4-Scout-17B-16E-Instruct`) |
| `deepinfra` | `DEEPINFRA_API_KEY` / `DEEPINFRA_API_KEYS` | `https://api.deepinfra.com/v1/openai` | Yes | Chat, Stream, Embeddings, Images (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `nebius` | `NEBIUS_API_KEY` / `NEBIUS_API_KEYS` | `https://api.studio.nebius.com/v1` | Yes | Chat, Stream, Embeddings, Images (`Qwen/Qwen3.8-27B`) |
| `novita` | `NOVITA_API_KEY` / `NOVITA_API_KEYS` | `https://api.novita.ai/v3/openai` | No | Chat, Stream, Completions (`deepseek/deepseek-v3`) |
| `nvidia` | `NVIDIA_API_KEY` / `NVIDIA_API_KEYS` | `https://integrate.api.nvidia.com/v1` | No | Chat, Stream, Embeddings (`meta/llama-4-scout-17b-16e-instruct`) |
| `cloudflare` | `CLOUDFLARE_API_KEY` / `CLOUDFLARE_API_KEYS` | `https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1` | No | Chat, Stream, Embeddings (`@cf/meta/llama-4-scout-17b-16e-instruct`) |
| `dashscope` | `DASHSCOPE_API_KEY` / `DASHSCOPE_API_KEYS` | `https://dashscope-intl.aliyuncs.com/compatible-mode/v1` | No | Chat, Stream, Embeddings (`qwen3.8-27b`) |
| `moonshot` | `MOONSHOT_API_KEY` / `MOONSHOT_API_KEYS` | `https://api.moonshot.ai/v1` | No | Chat, Stream (`kimi-k2.5`) |
| `zhipu` | `ZHIPU_API_KEY` / `ZHIPU_API_KEYS` | `https://open.bigmodel.cn/api/paas/v4` | No | Chat, Stream, Embeddings (`glm-5`) |
| `ollama` | Optional (`OLLAMA_API_KEY` / `OLLAMA_API_KEYS`) | `http://localhost:11434/v1` | Yes | Chat, Stream, Embeddings (`qwen3.8:27b`, `gpt-oss:20b`, `llama4:scout`) |
| `vllm` | Optional (`VLLM_API_KEY` / `VLLM_API_KEYS`) | `http://localhost:8000/v1` | Yes | Chat, Stream, Embeddings, Completions (`Qwen/Qwen3.8-27B-Instruct`) |
| `lmstudio` | Optional (`LMSTUDIO_API_KEY` / `LMSTUDIO_API_KEYS`) | `http://localhost:1234/v1` | Yes | Chat, Stream, Embeddings (`qwen3.8-27b`, `gpt-oss-20b`) |
| `voyage` | `VOYAGE_API_KEY` / `VOYAGE_API_KEYS` | `https://api.voyageai.com/v1` | Yes | Embeddings, Rerank (`voyage-4-lite`) |
| `jina` | `JINA_API_KEY` / `JINA_API_KEYS` | `https://api.jina.ai/v1` | Yes | Embeddings, Rerank (`jina-embeddings-v4`) |

Override any preset's endpoint URL via `<PROVIDER>_BASE_URL` or `provider_base_urls` in `config.yaml`.

### Multi-Account `KeyPool` Rotation

Inspired by CLIProxyAPI, Ogem's `compat.KeyPool` pools multiple upstream accounts per provider without manual router duplication:

- **Configuration**: Pass comma-separated keys via `<PROVIDER>_API_KEYS` (e.g., `DEEPSEEK_API_KEYS="sk-acct1,sk-acct2"`), a single key via `<PROVIDER>_API_KEY`, or a YAML list under `provider_api_keys` in `config.yaml`. Blank and duplicate entries are stripped automatically.
- **Selection**: Rotates healthy credentials round-robin with least-consecutive-errors tiebreaking.
- **Per-Key Cooldown & Failover**:
  - **HTTP 429 (Rate Limit)**: Sidelines only the rate-limited key—honoring upstream `Retry-After` headers (capped at `30m` in compat requests / `24h` in the pool) or exponential backoff (`15s` base doubling up to `5m`)—and retries immediately on the next healthy key (up to 3 attempts).
  - **HTTP 401/403 (Auth Failure)**: Sidelines only the failing/revoked key for `10m` while healthy keys continue serving traffic.
  - **All Keys Cooling Down**: Fails closed immediately and reports the earliest cooldown expiry instead of hammering upstream.
  - **Sanitized Snapshots**: Status inspection (`KeyPoolSnapshot`) masks all raw credentials (e.g., `sk-...a1b2`).

### Origin-Bound ZDR Attestation

Built-in presets marked `ZDR = Yes` carry Zero Data Retention attestation bound to their canonical default origin (scheme, lowercase hostname, and effective port). If you override `<PROVIDER>_BASE_URL` or `provider_base_urls` to a different origin (such as a third-party relay or non-default host), Ogem **automatically clears `ZeroDataRetention` to `false` (fail-closed)** so requests requiring `provider.zdr: true` or `provider.data_collection: "deny"` are never routed to an unattested origin.

---

## 3. Custom OpenAI-Compatible Providers

Declare any private vLLM, SGLang, TGI, LiteLLM, or internal inference gateway directly in `config.yaml`. Always reference credentials via `api_key_env` instead of hardcoding secrets in YAML (for custom OpenAI-protocol providers, the concrete region key must match the provider name):

```yaml
providers:
  internal-vllm:
    base_url: "https://llm.internal.example.com/v1"
    protocol: "openai"
    api_key_env: "INTERNAL_LLM_API_KEY"
    regions:
      internal-vllm:
        models:
          - name: "Qwen/Qwen3.8-27B-Instruct"
            rate_key: "internal-qwen3.8-27b"
            rpm: 5_000
            tpm: 20_000_000
```

---

## Related Guides

- [Protocols & APIs](protocols-and-apis.md) — OpenAI, Anthropic Messages, Gemini v1beta, MCP, and Realtime endpoints
- [Routing & Reliability](routing-and-reliability.md) — `ogem/auto`, `provider` preferences, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md) — Zero-trust auth, guardrails, SSRF defense, and observability
- [Configuration & Deployment](configuration.md) — Full `config.yaml` and environment variable reference
- [SDKs & Development](sdks-and-development.md) — Official Go, Python, and JS/TS SDKs
