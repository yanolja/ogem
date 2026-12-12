[← Back to README](../README.md)

# Providers & Multi-Account KeyPool

Ogem ships with **137 built-in first-class providers**—**17 native & enterprise adapters** plus **120 declarative OpenAI-compatible presets** across 5 categories (surpassing LiteLLM's ~110 distinct real providers)—powered by universal multi-account `KeyPool` rotation and rich per-account `provider_credentials` pools (with HTTP/HTTPS/SOCKS5 outbound proxy isolation, custom headers, prefixes, priorities, and weights), plus optional opt-in consumer OAuth pool endpoints (`oauth-claude`, `oauth-codex`, `oauth-copilot`, `oauth-gemini`) and arbitrary custom OpenAI-compatible endpoints via `config.yaml`.

Inspect all built-in and active providers at runtime via [`GET /v1/providers`](#3-runtime-provider-discovery-get-v1providers).

---

## 1. Native & Enterprise Providers (17 Built-In)

| Provider | Config Key | Auth Env / Method | Representative December 2026 Models |
|---|---|---|---|
| **OpenAI** | `openai` | `OPENAI_API_KEY` (+ optional `OPENAI_ORG_ID`, `OPENAI_PROJECT_ID`) | `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.6`, `gpt-5.4`, `gpt-5.4-mini`, `gpt-5.4-nano`, `text-embedding-3-large`, `gpt-image-1.5`, `gpt-4o-transcribe`, `gpt-4o-mini-tts`, `omni-moderation-latest` |
| **Azure OpenAI** | `azure` | `AZURE_OPENAI_API_KEY` (or `"Bearer <entra-token>"`) + `AZURE_OPENAI_ENDPOINT` | `gpt-6.2-sol`, `gpt-5.4`, `gpt-5.4-mini`, `text-embedding-3-large`, `gpt-image-1.5` (Azure v1 `/openai/v1/...` or custom deployment map via `azure_deployments` / `AZURE_OPENAI_DEPLOYMENTS`) |
| **Anthropic** | `claude` | `CLAUDE_API_KEY` | `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-opus-4-8`, `claude-sonnet-4-6`, `claude-haiku-4-5` |
| **Google AI Studio** | `studio` | `GENAI_STUDIO_API_KEY` | `gemini-4-carbon`, `gemini-4-argon`, `gemini-4-neon`, `gemini-4-hydrogen`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`, `gemini-embedding-2`, `gemini-nano-banana-2.1`, `imagen-4.0-generate-001` |
| **Google Vertex AI** | `vertex` *(legacy alias: `vclaude`)* | `GOOGLE_CLOUD_PROJECT` + GCP ADC (+ optional `GOOGLE_CLOUD_REGION`, `VERTEX_CLAUDE_REGION` / legacy `VCLAUDE_REGION`) | Multi-region Gemini 4.x / 3.x series, Claude 5.x / 4.x on Vertex (auto-routed for `claude-*`), `gemini-embedding-2`, `imagen-4.0-generate-001`, `gemini-nano-banana-2.1`, fine-tuned endpoints (`vclaude` remains supported as a deprecated legacy alias) |
| **Vertex Model Garden** | `modelgarden` | `MODEL_GARDEN_PROJECT` + GCP ADC (+ optional `MODEL_GARDEN_REGION`, `MODELGARDEN_API_VERSION`) | `meta/llama-4-scout-17b-16e-instruct-maas`, `deepseek-ai/deepseek-v3.2-maas`, `qwen/qwen3.8-27b-maas` |
| **AWS Bedrock** | `bedrock` | AWS IAM role or `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` | Region-aware cross-region Claude 5.x / 4.x (`us.`/`eu.`/`apac.`/`global.`), Amazon Nova (`nova-pro`, `nova-lite`, `nova-micro`, `nova-canvas`), Meta Llama 4 / 3.3, Mistral, Cohere (`cohere.embed-*`), Amazon Titan (`titan-text`, `titan-embed-text-v2`), Stability SD3.5 (`stability.sd3*`) |
| **Cohere** | `cohere` | `COHERE_API_KEY` | `command-a-plus-05-2026`, `command-a-03-2025`, `command-a-reasoning-08-2025`, `embed-v4.0`, `rerank-v4.0-pro`, `rerank-v4.0-fast` |
| **Groq** | `groq` | `GROQ_API_KEY` | `openai/gpt-oss-120b`, `openai/gpt-oss-20b`, `qwen/qwen3.8-27b`, `whisper-large-v3-turbo`, `canopylabs/orpheus-v1-english` (Orpheus TTS) |
| **Mistral AI** | `mistral` | `MISTRAL_API_KEY` | `mistral-large-4-0`, `mistral-medium-3-5`, `mistral-small-2603`, `codestral-latest`, `magistral-*`, `mistral-moderation-latest`, `voxtral-mini-latest` (STT) |
| **xAI** | `xai` | `XAI_API_KEY` | `grok-4.7`, `grok-4.6`, `grok-4.20-reasoning`, `grok-4.20-non-reasoning`, `grok-code-fast`, `grok-imagine-image` (Images/Edits) |
| **OpenRouter** | `openrouter` | `OPENROUTER_API_KEY` | `openai/gpt-6.2-sol`, `anthropic/claude-sonnet-5-5`, `google/gemini-4-carbon`, `x-ai/grok-4.7` (Chat, Stream, Embeddings, Images, Audio) |
| **HuggingFace** | `huggingface` | `HUGGINGFACE_API_KEY` (+ optional `HUGGINGFACE_BASE_URL`) | Inference Providers Router (`https://router.huggingface.co/v1`): `Qwen/Qwen3.8-27B-Instruct`, `meta-llama/Llama-4-Scout-17B-16E-Instruct`, `openai/gpt-oss-120b` |
| **ElevenLabs** | `elevenlabs` | `ELEVENLABS_API_KEY` (+ optional `ELEVENLABS_BASE_URL`) | `eleven_multilingual_v2`, `eleven_flash_v2_5` (TTS), `scribe_v2` (STT) |
| **Deepgram** | `deepgram` | `DEEPGRAM_API_KEY` (+ optional `DEEPGRAM_BASE_URL`) | `nova-3` (STT), `aura-2-thalia-en` (TTS) |
| **Black Forest Labs (FLUX)** | `bfl` | `BFL_API_KEY` (+ optional `BFL_BASE_URL`) | `flux-2-pro`, `flux-2-max`, `flux-pro-1.1`, `flux-pro-1.1-ultra`, `flux-kontext-pro`, `flux-pro-1.0-fill`, `flux-dev` (Image Generation & Editing) |
| **IBM watsonx.ai** | `watsonx` | `WATSONX_API_KEY` + `WATSONX_PROJECT_ID` or `WATSONX_SPACE_ID` (+ optional `WATSONX_BASE_URL` / `WATSONX_URL`, `WATSONX_REGION`, `WATSONX_API_VERSION`, `WATSONX_IAM_URL`) | `ibm/granite-4-h-small`, `ibm/granite-3-8b-instruct` (Chat, Stream, Embeddings) |

### Native Adapter Highlights

- **OpenAI (`openai`)**:
  - Supports optional organization and project scoping via `openai_organization` (`OPENAI_ORG_ID` / `OPENAI_ORGANIZATION` → `OpenAI-Organization` header) and `openai_project` (`OPENAI_PROJECT_ID` / `OPENAI_PROJECT` → `OpenAI-Project` header).
  - Implements native `/v1/responses` passthrough (sync, SSE streaming, `/v1/responses/compact`), Realtime REST proxying (`/v1/realtime/{client_secrets,sessions,transcription_sessions,calls}`), streaming `/v1/completions`, `DELETE /v1/models/{id}`, extended fine-tuning (`/events`, `/checkpoints`, `/pause`, `/resume`), multi-image `image[]` edits (`gpt-image-1.5`), multimodal `omni-moderation-latest` moderations, and async `/v1/batches` + inline `@batch` queueing.
- **Azure OpenAI (`azure`)**:
  - Supports both the **Azure OpenAI v1 API** (`/openai/v1/...`, enabled when `azure_api_version: "v1"` or `azure_base_url` ends with `/openai/v1`, requiring no `api-version` query parameter) and legacy deployment-scoped paths (`/openai/deployments/{deployment}/...?api-version=...`).
  - Supports **Microsoft Entra ID Bearer authentication** (prefixing `AZURE_OPENAI_API_KEY` with `Bearer ` sends `Authorization: Bearer <token>` instead of `api-key`).
  - Implements full **Batch API** (`/v1/batches`), upstream file staging, legacy `/v1/completions`, multipart `/v1/images/edits` (including `image[]`), extended fine-tuning (`events`, `checkpoints`, `pause`, `resume`), audio transcriptions/translations/speech (`text`/`srt`/`vtt`/`verbose_json`), and v1 `/moderations`.
- **Anthropic Claude (`claude`) & Vertex AI Claude (`vertex`, legacy alias `vclaude`)**:
  - Forwards `anthropic-beta` and `anthropic-version` headers, supports `thinking.type: "adaptive"` (with optional `display`) alongside `"enabled"`/`"disabled"`, preserves `thinking` `signature` and `redacted_thinking` blocks across multi-turn conversations, and supports `output_config` (`effort` + structured `format`).
  - Maps root JSON Schema `properties`, `required`, and extra fields directly onto Anthropic's `ToolInputSchemaParam`, supports `document` blocks (PDF/text/URL/Files API) and `tool_result` with `is_error` + multimodal nested blocks, and supports `5m` & `1h` ephemeral prompt caching on messages, system blocks, tools, and top-level `cache_control`.
  - Accounts for uncached, `cache_read`, and `cache_creation` (`5m` & `1h`) prompt tokens across both sync and streaming responses (with provider-aware prompt-cache read/write billing using a 1.25× default cache-creation multiplier).
  - Strictly respects explicit `max_tokens` / `max_completion_tokens` caps when extended thinking or `reasoning_effort` is enabled—clamping thinking budgets rather than silently inflating caller output limits—enforces a shared per-request `image.Budget`, and implements native `POST /v1/messages/count_tokens` and `/v1/messages/batches*` (CRUD, cancel, results).
- **Google AI Studio (`studio`) & Google Vertex AI (`vertex`)**:
  - **Unified Vertex AI Architecture**: `vertex` natively routes both **Gemini / Imagen / embeddings** and **`claude-*` models** on Vertex AI under a single GCP ADC configuration. The legacy `provider/vclaude` package (`vclaude`) is retained solely as a **deprecated backwards-compatibility shim** delegating to `provider/claude`'s Vertex AI backend—new deployments should declare all Gemini and Claude models under `providers.vertex`.
  - Supports native embeddings (`gemini-embedding-2`) and image generation across both Imagen 4 (`imagen-4.0-generate-001`) and multimodal Gemini image models (`gemini-nano-banana-2.1`).
  - Uses cycle-safe recursive `$ref`/`$defs` schema expansion (bounded to max depth `32` and max `2048` nodes while preserving shared DAG definitions).
  - Forwards explicit `safetySettings` without overriding to `BLOCK_NONE`, preserves base64 `thoughtSignature` tokens across sync and streaming turns, and enforces the shared per-request `image.Budget`.
- **Vertex AI Model Garden (`modelgarden`)**:
  - Routes MaaS open-weight models (`meta/llama-4-scout-17b-16e-instruct-maas`, `deepseek-ai/deepseek-v3.2-maas`, `qwen/qwen3.8-27b-maas`) to Google's OpenAI-compatible global (`aiplatform.googleapis.com`) or regional (`<region>-aiplatform.googleapis.com`) endpoints using Application Default Credentials (`MODEL_GARDEN_PROJECT`, `MODEL_GARDEN_REGION` default `global`, and `MODELGARDEN_API_VERSION` default `v1` or `v1beta1` for preview MaaS models).
- **AWS Bedrock (`bedrock`)**:
  - Automatically applies **region-aware cross-region inference profile prefixes** (`us.` for `us-*`, `eu.` for `eu-*`, `apac.` for `ap-*`, and `global.` fallback) while preserving explicit Bedrock model IDs and ARNs.
  - Implements native synchronous and streaming invocation with **Claude tool calling & vision** (plus thinking constraints and `message_start` prompt token accounting), Amazon Nova (`nova-pro`, `nova-lite`, `nova-micro`), Meta Llama 3/4 prompt formatting, native Mistral/Cohere InvokeModel chat, **Cohere (`cohere.embed-*`) & Amazon Titan v1/v2 embeddings** (with `base64` encoding), **Amazon Nova Canvas & Stability SD3.5** (`stability.sd3*` / `stability.stable-image*`) image generation, and native **`/v1/moderations` via Bedrock `ApplyGuardrail`** (configured via `BEDROCK_GUARDRAIL_ID` / `BEDROCK_GUARDRAIL_VERSION` default `"DRAFT"`, or per-request `model: "guardrail:<id>:<version>"`).
- **Cohere (`cohere`)**:
  - Supports Cohere v2 Chat (`thinking`, `tool_choice`, `json_schema`, vision, `X-Client-Name: ogem`), `embed-v4.0` embeddings (with `base64` encoding), and `rerank-v4.0-pro` / `rerank-v4.0-fast` reranking (correctly mapping `max_tokens_per_doc` and `search_units` usage).
- **Groq (`groq`)**:
  - Decodes **`reasoning` output** in sync and streaming responses (mapping `thinking.type: "disabled"` to `reasoning_effort: "none"`), sanitizes unsupported gateway extensions, supports plain-text (`text`/`srt`/`vtt`) and `verbose_json` audio transcription/translation responses, and implements native **Orpheus TTS** (`POST /audio/speech`, default `canopylabs/orpheus-v1-english` with voice `troy`).
- **Mistral AI (`mistral`)**:
  - Decodes **Magistral reasoning array content** in both sync and streaming responses, deterministically normalizes non-compliant **`tool_call_id` values to 9-character alphanumeric IDs** (`^[a-zA-Z0-9]{9}$`), enforces strict wire sanitization to prevent `extra_forbidden` 422 errors, supports `output_dimension` on embeddings, and implements native **`/v1/moderations`** (`mistral-moderation-latest`) and **Voxtral `/v1/audio/transcriptions`** (`voxtral-mini-latest`).
- **xAI (`xai`)**:
  - Implements **Grok image generation & multi-image editing** (`/v1/images/generations` & `/v1/images/edits`, default `grok-imagine-image`) and **embeddings** (`/v1/embeddings`), while automatically stripping unsupported Grok fields (`presence_penalty`, `frequency_penalty`, `thinking`, `cache_control`, `web_search_options`, `top_k`, `safety_settings`).
- **OpenRouter (`openrouter`)**:
  - Implements Chat, SSE Streaming, **Embeddings** (`/embeddings`), **Image Generation** (`/images/generations`), **Audio Transcriptions** (`/audio/transcriptions` with `text`/`srt`/`vtt`/`verbose_json`), and **Speech** (`/audio/speech`), with per-request and default **attribution header forwarding** (`HTTP-Referer`, `X-Title`, `X-OpenRouter-Title`, and `X-OpenRouter-Categories`).
- **HuggingFace (`huggingface`)**:
  - Defaults to the **Inference Providers Router** (`https://router.huggingface.co/v1`, automatically mapping legacy `/hf-inference` URLs) for Chat, SSE Streaming, Embeddings (with `float`/`base64` encoding), Audio Transcriptions & Translations (`json`, `text`, `srt`, `vtt`), **Content Moderation (`ModerateContent` on `/v1/moderations`)**, and `GET /models` health pings, while routing binary image generation and TTS tasks to `/hf-inference/models/{model}`.
- **ElevenLabs (`elevenlabs`)**:
  - Native TTS (`POST /text-to-speech/{voice_id}` via `/v1/audio/speech`) and STT (`POST /speech-to-text` via `/v1/audio/transcriptions`) using `xi-api-key` auth (default `https://api.elevenlabs.io/v1`).
  - Maps OpenAI voice aliases (`alloy`/`rachel`, `onyx`/`adam`, `nova`/`aria`, `shimmer`/`domi`, `fable`/`bella`/`sarah`, `echo`/`antoni`, `josh`, or validated raw voice IDs), model aliases (`tts-1` → `eleven_flash_v2_5`, `tts-1-hd` → `eleven_multilingual_v2`, default STT `scribe_v2` with OpenAI Whisper/Transcribe aliases), and audio formats (`mp3`, `pcm`, `opus`, `wav` via `wav_24000`, or native ElevenLabs format strings—failing closed with HTTP 400 on unsupported `flac`/`aac` codecs or `speed` outside `[0.7, 1.2]`).
- **Deepgram (`deepgram`)**:
  - Native STT (`POST /listen` with `smart_format=true`, default `nova-3` mapping OpenAI STT aliases and forwarding sanitized `prompt` terms as Nova-3 `keyterm` query params, via `/v1/audio/transcriptions`) and TTS (`POST /speak`, default `aura-2-thalia-en`, via `/v1/audio/speech`) using `Authorization: Token <key>` auth (default `https://api.deepgram.com/v1`).
  - Infers audio content-type from filename/extension, maps OpenAI voice aliases (`alloy` → `aura-2-thalia-en`, `nova` → `aura-2-asteria-en`, `onyx` → `aura-2-orion-en`, `echo` → `aura-2-arcas-en`, `shimmer` → `aura-2-luna-en`, `fable` → `aura-2-zeus-en`, or direct `aura-*` model IDs), and maps encoding/container parameters (`mp3`, `wav`, `opus`, `flac`, `pcm`, `aac`).
- **Black Forest Labs / FLUX (`bfl`)**:
  - Native asynchronous image generation (`/v1/images/generations`) and **image editing** (`/v1/images/edits` across **FLUX.2**, **FLUX Kontext** `flux-kontext-pro`, and **FLUX Pro Fill** `flux-pro-1.0-fill` with mask support) using `x-key` auth (default `https://api.bfl.ai/v1`) and `GET /v1/credits` health pings.
  - Submits to `POST /{model}`, clamps `WxH` dimensions in multiples of `32` (`[256, 1440]` for legacy models, `[256, 2048]` for FLUX.2, and derived `aspect_ratio` for `-ultra`), validates **regional `https://*.bfl.ai/v1/get_result` polling URLs** (alongside same-origin custom base URLs), handles transient `Task not found` & `Generating`/`Failed` poll statuses, and returns `url` or `b64_json` (fetching sample assets without attaching `x-key`).
- **IBM watsonx.ai (`watsonx`)**:
  - Native IBM Cloud inference across `/ml/v1/text/chat`, `/ml/v1/text/chat_stream` (SSE with `model_id` → `model` normalization), and `/ml/v1/text/embeddings` (API version `2024-05-31`).
  - Automatically derives **regional base URLs** (`https://{region}.ml.cloud.ibm.com` for `us-south`, `eu-de`, `eu-gb`, `jp-tok`, `ca-tor`, `au-syd`), supports deployment **`space_id`** (`WATSONX_SPACE_ID` / `watsonx_space_id`) as an alternative to `project_id`, caches IBM Cloud IAM OAuth bearer tokens with a `60s` proactive refresh margin plus automatic **HTTP 401 token invalidation & single retry**, and forwards `max_completion_tokens`, `stream_options`, and `parallel_tool_calls`.

---

## 2. Declarative Built-In Presets (120 Presets via `provider/compat`)

Every preset runs on Ogem's unified OpenAI-compatible runtime (`provider/compat`) with:

- **Multi-Account `KeyPool` Rotation**: Pass a single key via the preset's `Auth Env` (default `<PROVIDER>_API_KEY`), or pass comma-separated keys via `<PROVIDER>_API_KEYS` (e.g., `DEEPSEEK_API_KEYS="sk-1,sk-2"`) or `provider_api_keys` in `config.yaml` for automatic per-key `429`/`401`/`403` cooldown failover.
- **Base URL Overrides**: Override any preset's endpoint URL via `<PROVIDER>_BASE_URL` (or the custom base-URL env var shown in parentheses below) or `provider_base_urls` in `config.yaml`.
- **`max_completion_tokens → max_tokens` Mapping**: Presets marked `` `max_tokens` compat `` automatically rewrite outbound `max_completion_tokens` to legacy `max_tokens` when `max_tokens` is unset.
- **Origin-Bound ZDR Attestation & Transport Hardening**: Presets marked `ZDR = Yes` attest Zero Data Retention bound to their canonical origin (cleared fail-closed if overridden to another origin), alongside cross-origin redirect rejection, bounded SSE scanning (4 MiB max line size), and `90s` stream idle timeout protection.

### 2.1 Enterprise & Sovereign Cloud (`category=enterprise` — 20 Presets)

| Preset | Auth Env | Default Base URL | ZDR | Capabilities & Notes |
|---|---|---|---|---|
| `cloudflare` | `CLOUDFLARE_API_KEY` | `https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1` | No | Chat, Stream, Embeddings (`@cf/meta/llama-4-scout-17b-16e-instruct`) |
| `nvidia` | `NVIDIA_API_KEY` | `https://integrate.api.nvidia.com/v1` | No | Chat, Stream, Embeddings (`meta/llama-4-scout-17b-16e-instruct`) |
| `azure_ai` | `AZURE_AI_API_KEY` | `https://{resource}.services.ai.azure.com/models` | No | Chat, Stream, Embeddings (`gpt-5.4-mini`) |
| `github` | `GITHUB_TOKEN` | `https://models.github.ai/inference` (`GITHUB_MODELS_BASE_URL`) | No | Chat, Stream, Embeddings (`openai/gpt-5.4-mini`) |
| `databricks` | `DATABRICKS_API_KEY` | `https://{workspace}.cloud.databricks.com/serving-endpoints` | Yes | Chat, Stream, Embeddings (`databricks-meta-llama-4-scout`) |
| `snowflake` | `SNOWFLAKE_API_KEY` | `https://{account_id}.snowflakecomputing.com/api/v2/cortex/v1` | Yes | Chat, Stream, Embeddings (`llama4-scout`) |
| `vercel` | `VERCEL_AI_GATEWAY_API_KEY` | `https://ai-gateway.vercel.sh/v1` (`VERCEL_AI_GATEWAY_BASE_URL`) | No | Chat, Stream, Embeddings (`openai/gpt-6-luna`) |
| `scaleway` | `SCW_SECRET_KEY` | `https://api.scaleway.ai/v1` | Yes | Chat, Stream, Embeddings (`llama-3.3-70b-instruct`) |
| `ovhcloud` | `OVHCLOUD_API_KEY` | `https://oai.endpoints.kepler.ai.cloud.ovh.net/v1` | Yes | Chat, Stream, Embeddings (`Mistral-Small-3.2-24B-Instruct`) |
| `gradient` | `GRADIENT_API_KEY` | `https://inference.do-ai.run/v1` | No | Chat, Stream (`llama3.3-instruct-70b`) |
| `heroku` | `HEROKU_INFERENCE_KEY` | `https://us.inference.heroku.com/v1` (`HEROKU_INFERENCE_URL`) | No | Chat, Stream, Embeddings, Images (`claude-4-sonnet`) |
| `amazon_nova` | `AMAZON_NOVA_API_KEY` | `https://api.nova.amazon.com/v1` | No | Chat, Stream (`nova-2-lite-v1`) |
| `bedrock_mantle` | `AWS_BEARER_TOKEN_BEDROCK` | `https://bedrock-mantle.us-east-1.api.aws/v1` | Yes | Chat, Stream (`openai.gpt-oss-20b-1:0`) |
| `datarobot` | `DATAROBOT_API_TOKEN` | `https://app.datarobot.com/api/v2/genai/llmgw` | Yes | Chat, Stream (`azure/gpt-5.4-mini`) |
| `huawei_maas` | `HUAWEI_MAAS_API_KEY` | `https://api-ap-southeast-1.modelarts-maas.com/openai/v1` | No | Chat, Stream (`deepseek-v3`) |
| `clarifai` | `CLARIFAI_API_KEY` | `https://api.clarifai.com/v2/ext/openai/v1` | No | Chat, Stream, Embeddings (`openai/chat-completion/models/gpt-5-4-mini`) |
| `predibase` | `PREDIBASE_API_KEY` | `https://serving.app.predibase.com/{tenant_id}/deployments/v2/llms/{model}/v1` | Yes | Chat, Stream (`llama-4-scout`) |
| `crusoe` | `CRUSOE_API_KEY` | `https://api.inference.crusoecloud.com/v1` | Yes | Chat, Stream (`meta-llama/Llama-4-Scout-17B-16E-Instruct`, `max_tokens` compat) |
| `gmi` | `GMI_API_KEY` | `https://api.gmi-serving.com/v1` | Yes | Chat, Stream (`deepseek-ai/DeepSeek-V3`) |
| `oci` | `OCI_API_KEY` | `https://inference.generativeai.us-chicago-1.oci.oraclecloud.com/openai/v1` | Yes | Chat, Stream, Embeddings (`meta.llama-4-scout`) |

### 2.2 Fast Inference & Frontier Labs (`category=inference` — 54 Presets)

| Preset | Auth Env | Default Base URL | ZDR | Capabilities & Notes |
|---|---|---|---|---|
| `together` | `TOGETHER_API_KEY` | `https://api.together.xyz/v1` | No | Chat, Stream, Embeddings, Rerank, Images (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `fireworks` | `FIREWORKS_API_KEY` | `https://api.fireworks.ai/inference/v1` | Yes | Chat, Stream, Embeddings, Images, Audio, Completions (`accounts/fireworks/models/deepseek-v3p1`) |
| `perplexity` | `PERPLEXITY_API_KEY` | `https://api.perplexity.ai` | Yes | Chat, Stream (`sonar`, `sonar-pro`, `sonar-reasoning-pro`, `max_tokens` compat, `web_search_options`) |
| `cerebras` | `CEREBRAS_API_KEY` | `https://api.cerebras.ai/v1` | Yes | Chat, Stream (`llama-4-scout-17b-16e-instruct`) |
| `sambanova` | `SAMBANOVA_API_KEY` | `https://api.sambanova.ai/v1` | Yes | Chat, Stream (`Meta-Llama-4-Scout-17B-16E-Instruct`) |
| `deepinfra` | `DEEPINFRA_API_KEY` | `https://api.deepinfra.com/v1/openai` | Yes | Chat, Stream, Embeddings, Images (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `nebius` | `NEBIUS_API_KEY` | `https://api.tokenfactory.nebius.com/v1` | Yes | Chat, Stream, Embeddings, Images (`Qwen/Qwen3.8-27B`) |
| `novita` | `NOVITA_API_KEY` | `https://api.novita.ai/v3/openai` | No | Chat, Stream, Completions (`deepseek/deepseek-v3`) |
| `voyage` | `VOYAGE_API_KEY` | `https://api.voyageai.com/v1` | Yes | Embeddings, Rerank (`voyage-4-lite`, `top_k` rerank field) |
| `jina` | `JINA_API_KEY` | `https://api.jina.ai/v1` | Yes | Embeddings, Rerank (`jina-embeddings-v4`) |
| `meta` | `META_API_KEY` | `https://api.meta.ai/v1` | No | Chat, Stream (`Llama-4-Scout-17B-16E-Instruct`) |
| `baseten` | `BASETEN_API_KEY` | `https://inference.baseten.co/v1` | Yes | Chat, Stream, Embeddings (`deepseek-ai/DeepSeek-V3`) |
| `friendli` | `FRIENDLI_TOKEN` | `https://api.friendli.ai/serverless/v1` | Yes | Chat, Stream (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `lambda` | `LAMBDA_API_KEY` | `https://api.lambda.ai/v1` | Yes | Chat, Stream (`llama-4-scout-17b-16e-instruct`) |
| `hyperbolic` | `HYPERBOLIC_API_KEY` | `https://api.hyperbolic.xyz/v1` | No | Chat, Stream, Images, Audio (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `featherless` | `FEATHERLESS_API_KEY` | `https://api.featherless.ai/v1` | No | Chat, Stream, Completions (`Qwen/Qwen3.8-27B-Instruct`) |
| `nscale` | `NSCALE_API_KEY` | `https://inference.api.nscale.com/v1` | Yes | Chat, Stream, Embeddings (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `inception` | `INCEPTION_API_KEY` | `https://api.inceptionlabs.ai/v1` | No | Chat, Stream, Completions (`mercury-coder-small`) |
| `ai21` | `AI21_API_KEY` | `https://api.ai21.com/studio/v1` | No | Chat, Stream (`jamba-mini`, `jamba-large`, `max_tokens` compat) |
| `wandb` | `WANDB_API_KEY` | `https://api.inference.wandb.ai/v1` | No | Chat, Stream (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `morph` | `MORPH_API_KEY` | `https://api.morphllm.com/v1` | No | Chat, Stream (`morph-v3-fast`) |
| `codestral` | `CODESTRAL_API_KEY` | `https://codestral.mistral.ai/v1` | No | Chat, Stream, Completions (`codestral-latest`, `max_tokens` compat) |
| `reka` | `REKA_API_KEY` | `https://api.reka.ai/v1` | No | Chat, Stream (`reka-flash-3`, `reka-core`) |
| `writer` | `WRITER_API_KEY` | `https://api.writer.com/v1` | Yes | Chat, Stream (`palmyra-x5`, `palmyra-x4`, custom `/chat` path) |
| `nous` | `NOUS_API_KEY` | `https://inference-api.nousresearch.com/v1` | No | Chat, Stream (`Hermes-4-70B`) |
| `arcee` | `ARCEE_API_KEY` | `https://models.arcee.ai/v1` | No | Chat, Stream (`auto`) |
| `v0` | `V0_API_KEY` | `https://api.v0.dev/v1` | No | Chat, Stream (`v0-1.5-md`) |
| `replicate` | `REPLICATE_API_TOKEN` | `https://openai-proxy.replicate.com/v1` | No | Chat, Stream (OpenAI-compatible Replicate proxy) |
| `parasail` | `PARASAIL_API_KEY` | `https://api.parasail.io/v1` | Yes | Chat, Stream (`parasail-llama-4-scout`) |
| `veniceai` | `VENICE_AI_API_KEY` | `https://api.venice.ai/api/v1` (`VENICE_AI_BASE_URL`) | Yes | Chat, Stream, Images (`llama-3.3-70b`) |
| `chutes` | `CHUTES_API_KEY` | `https://llm.chutes.ai/v1` | No | Chat, Stream (`deepseek-ai/DeepSeek-V3`, `max_tokens` compat) |
| `synthetic` | `SYNTHETIC_API_KEY` | `https://api.synthetic.new/openai/v1` | Yes | Chat, Stream (`hf:deepseek-ai/DeepSeek-V3`, `max_tokens` compat) |
| `tensormesh` | `TENSORMESH_INFERENCE_API_KEY` | `https://serverless.tensormesh.ai/v1` (`TENSORMESH_SERVERLESS_BASE_URL`) | No | Chat, Stream (`max_tokens` compat) |
| `compactifai` | `COMPACTIFAI_API_KEY` | `https://api.compactif.ai/v1` | No | Chat, Stream (`cai-llama-4-scout`) |
| `publicai` | `PUBLICAI_API_KEY` | `https://api.publicai.co/v1` | No | Chat, Stream (`swiss-ai/apertus-8b-instruct`, `max_tokens` compat) |
| `libertai` | `LIBERTAI_API_KEY` | `https://api.libertai.io/v1` | Yes | Chat, Stream (`qwen3-32b`, `max_tokens` compat) |
| `phala` | `PHALA_API_KEY` | `https://api.redpill.ai/v1` | Yes | Chat, Stream (`phala/deepseek-chat-v3`) |
| `zerogpu` | `ZEROGPU_API_KEY` | `https://api.zerogpu.ai/v1` | No | Chat, Stream |
| `openinfer` | `OPENINFER_API_KEY` | `https://api.openinfer.ai/v1` | No | Chat, Stream |
| `prism` | `PRISM_API_KEY` | `https://api.prisminference.com/v1` | No | Chat, Stream |
| `cortecs` | `CORTECS_API_KEY` | `https://api.cortecs.ai/v1` | No | Chat, Stream |
| `coralbricks` | `CORALBRICKS_API_KEY` | `https://inference.coralbricks.ai/v1` | No | Chat, Stream |
| `sail` | `SAIL_API_KEY` | `https://api.sailresearch.com/v1` | No | Chat, Stream |
| `lyceum` | `LYCEUM_API_KEY` | `https://api.lyceum.technology/openai/v1` | No | Chat, Stream, Embeddings |
| `wally` | `WALLY_API_KEY` | `https://inference.runanywhere.ai/v1` | No | Chat, Stream |
| `darkbloom` | `DARKBLOOM_API_KEY` | `https://api.darkbloom.dev/v1` | No | Chat, Stream (`max_tokens` compat) |
| `pinstripes` | `PINSTRIPES_API_KEY` | `https://pinstripes.io/v1` | No | Chat, Stream (`max_tokens` compat) |
| `scx_ai` | `SCX_API_KEY` | `https://api.scx.ai/v1` (`SCX_BASE_URL`) | No | Chat, Stream (`max_tokens` compat) |
| `resetdata` | `RESETDATA_API_KEY` | `https://api.resetdata.ai/api/v1` | No | Chat, Stream (`max_tokens` compat) |
| `empiriolabs` | `EMPIRIOLABS_API_KEY` | `https://api.empiriolabs.ai/v1` | No | Chat, Stream, Embeddings (`max_tokens` compat) |
| `llamagate` | `LLAMAGATE_API_KEY` | `https://api.llamagate.dev/v1` | No | Chat, Stream (`max_tokens` compat) |
| `abliteration` | `ABLITERATION_API_KEY` | `https://api.abliteration.ai/v1` | No | Chat, Stream |
| `refuseless` | `REFUSELESS_API_KEY` | `https://api.refuseless.com/v1` | No | Chat, Stream |
| `kyma` | `KYMA_API_KEY` | `https://kymaapi.com/v1` | No | Chat, Stream |

### 2.3 Aggregators & Gateways (`category=aggregator` — 14 Presets)

| Preset | Auth Env | Default Base URL | ZDR | Capabilities & Notes |
|---|---|---|---|---|
| `aiml` | `AIML_API_KEY` | `https://api.aimlapi.com/v1` | No | Chat, Stream, Embeddings, Images, Audio (`gpt-6-luna`) |
| `cometapi` | `COMETAPI_API_KEY` | `https://api.cometapi.com/v1` | No | Chat, Stream, Embeddings, Images (`gpt-6-luna`) |
| `helicone` | `HELICONE_API_KEY` | `https://ai-gateway.helicone.ai/v1` | No | Chat, Stream (`openai/gpt-6-luna`) |
| `aihubmix` | `AIHUBMIX_API_KEY` | `https://aihubmix.com/v1` | No | Chat, Stream, Embeddings, Images (`gpt-6-luna`) |
| `poe` | `POE_API_KEY` | `https://api.poe.com/v1` | No | Chat, Stream (`Claude-Sonnet-5.5`, `max_tokens` compat) |
| `nanogpt` | `NANOGPT_API_KEY` | `https://nano-gpt.com/api/v1` | No | Chat, Stream, Images (`chatgpt-5.4-mini`, `max_tokens` compat) |
| `apertis` | `APERTIS_API_KEY` | `https://api.apertis.ai/v1` | No | Chat, Stream (`gpt-6-luna`, `max_tokens` compat; formerly Stima) |
| `aiand` | `AIAND_API_KEY` | `https://api.aiand.com/v1` | No | Chat, Stream |
| `inferenceapis` | `INFERENCEAPIS_API_KEY` | `https://api.inferenceapis.com/v1` | No | Chat, Stream |
| `hostinger_router` | `HOSTINGER_ROUTER_API_KEY` | `https://router.hostinger.com/v1` | No | Chat, Stream, Embeddings |
| `clf_ai_gateway` | `CLF_AI_GATEWAY_API_KEY` | `https://api.clfaigateway.dev/v1` | No | Chat, Stream |
| `requesty` | `REQUESTY_API_KEY` | `https://router.requesty.ai/v1` | No | Chat, Stream (`openai/gpt-6-luna`) |
| `assemblyai` | `ASSEMBLYAI_API_KEY` | `https://llm-gateway.assemblyai.com/v1` | No | Chat, Stream (raw `Authorization` key without `Bearer` prefix) |
| `charity_engine` | `CHARITY_ENGINE_API_KEY` | `https://api.charityengine.services/remotejobs/v2/inference` | No | Chat, Stream (`max_tokens` compat) |

### 2.4 APAC & Regional Flagships (`category=regional` — 19 Presets)

| Preset | Auth Env | Default Base URL | ZDR | Capabilities & Notes |
|---|---|---|---|---|
| `deepseek` | `DEEPSEEK_API_KEY` | `https://api.deepseek.com/v1` | No | Chat, Stream, Completions (`deepseek-chat`, `deepseek-reasoner`) |
| `dashscope` | `DASHSCOPE_API_KEY` | `https://dashscope-intl.aliyuncs.com/compatible-mode/v1` | No | Chat, Stream, Embeddings (`qwen3.8-27b`) |
| `moonshot` | `MOONSHOT_API_KEY` | `https://api.moonshot.ai/v1` | No | Chat, Stream (`kimi-k2.5`) |
| `zhipu` | `ZHIPU_API_KEY` | `https://open.bigmodel.cn/api/paas/v4` | No | Chat, Stream, Embeddings (`glm-5`) |
| `upstage` | `UPSTAGE_API_KEY` | `https://api.upstage.ai/v1` | No | Chat, Stream, Embeddings (`solar-pro2`, `solar-mini`, `embedding-passage`) |
| `minimax` | `MINIMAX_API_KEY` | `https://api.minimax.io/v1` | No | Chat, Stream (`MiniMax-M1`, `minimax-text-01`) |
| `volcengine` | `ARK_API_KEY` | `https://ark.cn-beijing.volces.com/api/v3` (`ARK_BASE_URL`) | No | Chat, Stream, Embeddings (`doubao-1.5-pro-32k`) |
| `tencent` | `TENCENT_API_KEY` | `https://tokenhub-intl.tencentcloudmaas.com/v1` | No | Chat, Stream, Embeddings (`hunyuan-turbo`) |
| `zai` | `ZAI_API_KEY` | `https://api.z.ai/api/paas/v4` | No | Chat, Stream, Embeddings (`glm-5`) |
| `modelscope` | `MODELSCOPE_API_KEY` | `https://api-inference.modelscope.cn/v1` | No | Chat, Stream, Embeddings (`Qwen/Qwen3.8-27B-Instruct`) |
| `siliconflow` | `SILICONFLOW_API_KEY` | `https://api.siliconflow.com/v1` | No | Chat, Stream, Embeddings, Rerank, Images (`Qwen/Qwen3.8-27B-Instruct`) |
| `stepfun` | `STEPFUN_API_KEY` | `https://api.stepfun.com/v1` | No | Chat, Stream, Images, Audio (`step-2-mini`, `step-2-16k`) |
| `xiaomi_mimo` | `XIAOMI_MIMO_API_KEY` | `https://api.xiaomimimo.com/v1` | No | Chat, Stream (`mimo-v2-flash`, `max_tokens` compat) |
| `sarvam` | `SARVAM_API_KEY` | `https://api.sarvam.ai/v1` | No | Chat, Stream (`sarvam-m`, `max_tokens` compat) |
| `neosantara` | `NEOSANTARA_API_KEY` | `https://api.neosantara.xyz/v1` | No | Chat, Stream (`max_tokens` compat) |
| `streamlake` | `STREAMLAKE_API_KEY` | `https://vanchin.streamlake.ai/api/gateway/v1/endpoints` | No | Chat, Stream |
| `vispark` | `VISPARK_LAB_API_KEY` | `https://api.lab.vispark.in/v1` (`VISPARK_LAB_BASE_URL`) | No | Chat, Stream, Completions (`max_tokens` compat) |
| `maritalk` | `MARITALK_API_KEY` | `https://chat.maritaca.ai/api` | No | Chat, Stream (`sabia-3`) |
| `yi` | `YI_API_KEY` | `https://api.lingyiwanwu.com/v1` | No | Chat, Stream (`yi-lightning`) |

### 2.5 Self-Hosted / Local Engines (`category=local` — 13 Presets)

All 13 local/self-hosted engines default to keyless operation (`RequiresAPIKey = false`), carry `ZDR = Yes`, probe health via `GET /models`, and default to `$0.00` inference cost unless overridden via `PRICING_FILE`.

| Preset | Auth Env | Default Base URL | ZDR | Capabilities & Notes |
|---|---|---|---|---|
| `ollama` | Optional (`OLLAMA_API_KEY`) | `http://localhost:11434/v1` | Yes | Chat, Stream, Embeddings (`qwen3.8:27b`, `gpt-oss:20b`, `llama4:scout`) |
| `vllm` | Optional (`VLLM_API_KEY`) | `http://localhost:8000/v1` | Yes | Chat, Stream, Embeddings, Completions (`Qwen/Qwen3.8-27B-Instruct`) |
| `lmstudio` | Optional (`LMSTUDIO_API_KEY`) | `http://localhost:1234/v1` | Yes | Chat, Stream, Embeddings (`qwen3.8-27b`, `gpt-oss-20b`) |
| `sglang` | Optional (`SGLANG_API_KEY`) | `http://localhost:30000/v1` | Yes | Chat, Stream, Embeddings, Completions |
| `llamacpp` | Optional (`LLAMACPP_API_KEY`) | `http://localhost:8080/v1` | Yes | Chat, Stream, Embeddings, Completions |
| `llamafile` | Optional (`LLAMAFILE_API_KEY`) | `http://localhost:8080/v1` | Yes | Chat, Stream, Embeddings, Completions |
| `docker` | Optional (`DOCKER_MODEL_RUNNER_API_KEY`) | `http://model-runner.docker.internal/engines/llama.cpp/v1` (`DOCKER_MODEL_RUNNER_BASE_URL`) | Yes | Chat, Stream, Embeddings |
| `xinference` | Optional (`XINFERENCE_API_KEY`) | `http://localhost:9997/v1` | Yes | Chat, Stream, Embeddings, Rerank, Images, Audio |
| `infinity` | Optional (`INFINITY_API_KEY`) | `http://localhost:7997` | Yes | Embeddings, Rerank |
| `localai` | Optional (`LOCALAI_API_KEY`) | `http://localhost:8080/v1` | Yes | Chat, Stream, Embeddings, Images, Audio, Completions |
| `triton` | Optional (`TRITON_API_KEY`) | `http://localhost:8000/v1` | Yes | Chat, Stream, Embeddings, Completions |
| `oobabooga` | Optional (`OOBABOOGA_API_KEY`) | `http://localhost:5000/v1` | Yes | Chat, Stream, Completions |
| `lemonade` | Optional (`LEMONADE_API_KEY`) | `http://localhost:13305/api/v1` | Yes | Chat, Stream, Embeddings |

### Multi-Account `KeyPool` Rotation & Per-Account `provider_credentials`

Inspired by CLIProxyAPI, Ogem supports two tiers of multi-account credential pooling without manual router duplication:

1. **Flat Multi-Account `KeyPool` (`<PROVIDER>_API_KEYS` / `provider_api_keys`)**:
   - **Configuration**: Pass comma-separated keys via `<PROVIDER>_API_KEYS` (e.g., `DEEPSEEK_API_KEYS="sk-acct1,sk-acct2"`), a single key via the preset's `Auth Env` (default `<PROVIDER>_API_KEY`), or a YAML list under `provider_api_keys` in `config.yaml`. Blank and duplicate entries are stripped automatically.
   - **Selection**: Rotates healthy credentials round-robin with least-consecutive-errors tiebreaking.
   - **Per-Key Cooldown & Failover**: Sidelines only the rate-limited key on HTTP 429 (honoring `Retry-After` or `15s` → `5m` exponential backoff) and retries immediately on the next healthy key; sidelines 401/403 keys for `10m`; fails closed when all keys are cooling down.
   - **Sanitized Snapshots**: Masks all raw credentials (e.g., `sk-...a1b2`).
2. **Per-Account `provider_credentials` (`credential_strategy`)**:
   - Declare structured per-account credentials under `provider_credentials.<provider>[]` with independent outbound **HTTP/HTTPS/SOCKS5 `proxy_url`** transport isolation, custom upstream **`headers`**, model **`prefix`** matching/stripping, **`excluded_models`** globs, **`priority`**, **`weight`**, **`rpm_limit`**, **`tpm_limit`**, and **`enabled`** toggles.
   - Select accounts via `credential_strategy` (`OGEM_CREDENTIAL_STRATEGY`): **`fill_first`** *(default, sticks to lowest `priority` for prompt-cache locality)*, **`weighted`** *(smooth weighted round-robin)*, or **`round_robin`**. Inspect masked snapshots via `GET /admin/api/routing/credentials`. See [Routing & Reliability](routing-and-reliability.md#12-per-account-provider_credentials-pools).

### Origin-Bound ZDR Attestation

Built-in presets marked `ZDR = Yes` carry Zero Data Retention attestation bound to their canonical default origin (scheme, lowercase hostname, and effective port)—or, for tenant-templated HTTPS presets (`databricks`, `snowflake`, `predibase`), validated against their canonical HTTPS host suffix (`*.cloud.databricks.com`, `*.snowflakecomputing.com`, `serving.app.predibase.com`). If you override `<PROVIDER>_BASE_URL` or `provider_base_urls` to an unverified origin (such as a third-party relay or non-default host), Ogem **automatically clears `ZeroDataRetention` to `false` (fail-closed)** so requests requiring `provider.zdr: true` or `provider.data_collection: "deny"` are never routed to an unattested origin.

---

## 3. Runtime Provider Discovery (`GET /v1/providers`)

Query `GET /v1/providers` (authenticated via the same `Authorization: Bearer` / `x-api-key` / `x-litellm-api-key` gate as `/v1/models`) to inspect the full built-in catalog of 137 providers plus any configured custom OpenAI-compatible endpoints without exposing raw credentials:

- **Filters**:
  - `?category=<category>` — filter by provider category (`native`, `enterprise`, `inference`, `aggregator`, `regional`, `local`, `custom`).
  - `?configured=true` — return only providers that currently have active credentials or endpoints loaded in this gateway instance (`?configured=false` lists unconfigured built-in providers).
- **Returned Metadata**: Provider `name`, `category`, `default_base_url`, `env_api_key`, `env_base_url`, `zero_data_retention`, `capabilities`, and `configured` state.

```bash
# List all 137 built-in providers + any custom providers
curl http://localhost:8080/v1/providers \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# List only providers currently configured on this gateway
curl "http://localhost:8080/v1/providers?configured=true" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Filter by category (native, enterprise, inference, aggregator, regional, local, custom)
curl "http://localhost:8080/v1/providers?category=enterprise" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"
```

---

## 4. Custom OpenAI-Compatible Providers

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

## 5. Opt-In Consumer OAuth Pool Endpoints (`oauth-*`)

> **Disabled by default (`oauth_pool.enabled: false`).** Ogem never activates consumer OAuth pooling unless explicitly opted in. Ensure your usage complies with each provider's Terms of Service.

When `oauth_pool.enabled: true` is configured, Ogem registers dedicated pooled endpoints for authenticated accounts managed via `ogem login <provider>` or `/admin/api/oauth-pool/*`:

| Endpoint Name | Provider | Default OAuth Flow | Client ID Env Var |
|---|---|---|---|
| `oauth-claude` | Claude (`claude`) | PKCE S256 | `OGEM_OAUTH_CLAUDE_CLIENT_ID` |
| `oauth-codex` | OpenAI Codex (`codex`) | PKCE S256 or Device Code | `OGEM_OAUTH_CODEX_CLIENT_ID` |
| `oauth-copilot` | GitHub Copilot (`copilot`) | RFC 8628 Device Code | `OGEM_OAUTH_COPILOT_CLIENT_ID` |
| `oauth-gemini` | Google Gemini (`gemini`) | PKCE S256 | `OGEM_OAUTH_GEMINI_CLIENT_ID` |

- Supports `fill_first` (default) and `round_robin` selection, per-account HTTP/SOCKS5 `proxy_url`, model-scoped `429`/`529` cooldowns (`cooldown_default: 5m`), AES-256-GCM + HKDF encrypted `accounts.enc` token storage, crash-safe refresh journaling (`journal.json`), and min-heap proactive token refresh (`refresh_ahead: 10m`). See [Security & Operations](security-and-operations.md#opt-in-consumer-oauth-pool-oauth_pool) and [Configuration & Deployment](configuration.md#3-cli-subcommands).

---

## Related Guides

- [Protocols & APIs](protocols-and-apis.md) — OpenAI, Anthropic Messages, Gemini v1beta, MCP, and Realtime endpoints
- [Routing & Reliability](routing-and-reliability.md) — `ogem/auto`, `provider` preferences, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md) — Zero-trust auth, guardrails, SSRF defense, and observability
- [Configuration & Deployment](configuration.md) — Full `config.yaml` and environment variable reference
- [SDKs & Development](sdks-and-development.md) — Official Go, Python, and JS/TS SDKs
