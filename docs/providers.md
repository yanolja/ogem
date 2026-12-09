[← Back to README](../README.md)

# Providers & Multi-Account KeyPool

Ogem ships with **138 built-in first-class providers**—**18 native & enterprise adapters** plus **120 declarative OpenAI-compatible presets** across 5 categories (surpassing LiteLLM's ~110 distinct real providers)—powered by multi-account `KeyPool` rotation, and also supports arbitrary custom OpenAI-compatible endpoints via `config.yaml`.

Inspect all built-in and active providers at runtime via [`GET /v1/providers`](#3-runtime-provider-discovery-get-v1providers).

---

## 1. Native & Enterprise Providers (18 Built-In)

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
| **HuggingFace** | `huggingface` | `HUGGINGFACE_API_KEY` (+ optional `HUGGINGFACE_BASE_URL`) | `Qwen/Qwen3.8-27B-Instruct`, `meta-llama/Llama-4-Scout-17B-16E-Instruct`, `openai/gpt-oss-120b` |
| **ElevenLabs** | `elevenlabs` | `ELEVENLABS_API_KEY` (+ optional `ELEVENLABS_BASE_URL`) | `eleven_multilingual_v2`, `eleven_flash_v2_5` (TTS), `scribe_v1` (STT) |
| **Deepgram** | `deepgram` | `DEEPGRAM_API_KEY` (+ optional `DEEPGRAM_BASE_URL`) | `nova-3` (STT), `aura-2-thalia-en` (TTS) |
| **Black Forest Labs (FLUX)** | `bfl` | `BFL_API_KEY` (+ optional `BFL_BASE_URL`) | `flux-pro-1.1`, `flux-pro-1.1-ultra`, `flux-kontext-pro`, `flux-dev` (Images) |
| **IBM watsonx.ai** | `watsonx` | `WATSONX_API_KEY` + `WATSONX_PROJECT_ID` (+ optional `WATSONX_BASE_URL` / `WATSONX_URL`, `WATSONX_REGION`, `WATSONX_API_VERSION`, `WATSONX_IAM_URL`) | `ibm/granite-4-h-small`, `ibm/granite-3-8b-instruct` (Chat, Stream, Embeddings) |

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
- **ElevenLabs (`elevenlabs`)**:
  - Native TTS (`POST /text-to-speech/{voice_id}` via `/v1/audio/speech`) and STT (`POST /speech-to-text` via `/v1/audio/transcriptions`) using `xi-api-key` auth (default `https://api.elevenlabs.io/v1`).
  - Maps OpenAI voice aliases (`alloy`/`rachel`, `onyx`/`adam`, `nova`/`aria`, `shimmer`/`domi`, `fable`/`bella`/`sarah`, `echo`/`antoni`, `josh`, or validated raw voice IDs), model aliases (`tts-1` → `eleven_flash_v2_5`, `tts-1-hd` → `eleven_multilingual_v2`, default STT `scribe_v1`), and audio formats (`mp3`, `pcm`, `opus`, `wav`, `flac`, `aac`, or native ElevenLabs format strings).
- **Deepgram (`deepgram`)**:
  - Native STT (`POST /listen` with `smart_format=true`, default `nova-3`, via `/v1/audio/transcriptions`) and TTS (`POST /speak`, default `aura-2-thalia-en`, via `/v1/audio/speech`) using `Authorization: Token <key>` auth (default `https://api.deepgram.com/v1`).
  - Infers audio content-type from filename/extension, maps OpenAI voice aliases (`alloy` → `aura-2-thalia-en`, `nova` → `aura-2-asteria-en`, `onyx` → `aura-2-orion-en`, `echo` → `aura-2-arcas-en`, `shimmer` → `aura-2-luna-en`, `fable` → `aura-2-zeus-en`, or direct `aura-*` model IDs), and maps encoding/container parameters (`mp3`, `wav`, `opus`, `flac`, `pcm`, `aac`).
- **Black Forest Labs / FLUX (`bfl`)**:
  - Native asynchronous image generation (`/v1/images/generations`) using `x-key` auth (default `https://api.bfl.ai/v1`) across `flux-pro-1.1`, `flux-pro-1.1-ultra`, `flux-kontext-pro`, and `flux-dev`.
  - Submits to `POST /{model}`, clamps `WxH` dimensions to `[256, 2048]` in multiples of `32`, verifies `polling_url` against the configured base origin (`provider.SameOrigin`) or polls `GET /get_result?id=...`, and returns `url` or `b64_json` (fetching sample assets without attaching `x-key`).
- **IBM watsonx.ai (`watsonx`)**:
  - Native IBM Cloud inference across `/ml/v1/text/chat`, `/ml/v1/text/chat_stream` (SSE), and `/ml/v1/text/embeddings` (default region `us-south`, base URL `https://us-south.ml.cloud.ibm.com`, API version `2024-05-31`).
  - Automatically exchanges `WATSONX_API_KEY` for IBM Cloud IAM OAuth bearer tokens (`https://iam.cloud.ibm.com/identity/token`) with thread-safe caching and a `60s` proactive refresh margin, and translates `max_completion_tokens → max_tokens`.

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
| `azure_ai` | `AZURE_AI_API_KEY` | `https://models.inference.ai.azure.com` | No | Chat, Stream, Embeddings (`gpt-5.4-mini`) |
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
| `predibase` | `PREDIBASE_API_KEY` | `https://serving.app.predibase.com/v1` | Yes | Chat, Stream (`llama-4-scout`) |
| `crusoe` | `CRUSOE_API_KEY` | `https://api.inference.crusoecloud.com/v1` | Yes | Chat, Stream (`meta-llama/Llama-4-Scout-17B-16E-Instruct`, `max_tokens` compat) |
| `gmi` | `GMI_API_KEY` | `https://api.gmi-serving.com/v1` | Yes | Chat, Stream (`deepseek-ai/DeepSeek-V3`) |
| `oci` | `OCI_API_KEY` | `https://inference.generativeai.us-chicago-1.oci.oraclecloud.com/openai/v1` | Yes | Chat, Stream, Embeddings (`meta.llama-4-scout`) |

### 2.2 Fast Inference & Frontier Labs (`category=inference` — 54 Presets)

| Preset | Auth Env | Default Base URL | ZDR | Capabilities & Notes |
|---|---|---|---|---|
| `together` | `TOGETHER_API_KEY` | `https://api.together.xyz/v1` | No | Chat, Stream, Embeddings, Rerank, Images (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `fireworks` | `FIREWORKS_API_KEY` | `https://api.fireworks.ai/inference/v1` | Yes | Chat, Stream, Embeddings, Images, Audio, Completions (`accounts/fireworks/models/deepseek-v3p1`) |
| `perplexity` | `PERPLEXITY_API_KEY` | `https://api.perplexity.ai` | Yes | Chat, Stream (`sonar`, `sonar-pro`, `sonar-reasoning-pro`) |
| `cerebras` | `CEREBRAS_API_KEY` | `https://api.cerebras.ai/v1` | Yes | Chat, Stream (`llama-4-scout-17b-16e-instruct`) |
| `sambanova` | `SAMBANOVA_API_KEY` | `https://api.sambanova.ai/v1` | Yes | Chat, Stream (`Meta-Llama-4-Scout-17B-16E-Instruct`) |
| `deepinfra` | `DEEPINFRA_API_KEY` | `https://api.deepinfra.com/v1/openai` | Yes | Chat, Stream, Embeddings, Images (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `nebius` | `NEBIUS_API_KEY` | `https://api.studio.nebius.com/v1` | Yes | Chat, Stream, Embeddings, Images (`Qwen/Qwen3.8-27B`) |
| `novita` | `NOVITA_API_KEY` | `https://api.novita.ai/v3/openai` | No | Chat, Stream, Completions (`deepseek/deepseek-v3`) |
| `voyage` | `VOYAGE_API_KEY` | `https://api.voyageai.com/v1` | Yes | Embeddings, Rerank (`voyage-4-lite`) |
| `jina` | `JINA_API_KEY` | `https://api.jina.ai/v1` | Yes | Embeddings, Rerank (`jina-embeddings-v4`) |
| `meta` | `META_API_KEY` | `https://api.meta.ai/v1` | No | Chat, Stream (`Llama-4-Scout-17B-16E-Instruct`) |
| `baseten` | `BASETEN_API_KEY` | `https://inference.baseten.co/v1` | Yes | Chat, Stream, Embeddings (`deepseek-ai/DeepSeek-V3`) |
| `friendli` | `FRIENDLI_TOKEN` | `https://api.friendli.ai/serverless/v1` | Yes | Chat, Stream (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `lambda` | `LAMBDA_API_KEY` | `https://api.lambda.ai/v1` | Yes | Chat, Stream (`llama-4-scout-17b-16e-instruct`) |
| `hyperbolic` | `HYPERBOLIC_API_KEY` | `https://api.hyperbolic.xyz/v1` | No | Chat, Stream, Images, Audio (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `featherless` | `FEATHERLESS_API_KEY` | `https://api.featherless.ai/v1` | No | Chat, Stream, Completions (`Qwen/Qwen3.8-27B-Instruct`) |
| `nscale` | `NSCALE_API_KEY` | `https://inference.api.nscale.com/v1` | Yes | Chat, Stream, Embeddings (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `inception` | `INCEPTION_API_KEY` | `https://api.inceptionlabs.ai/v1` | No | Chat, Stream, Completions (`mercury-coder-small`) |
| `ai21` | `AI21_API_KEY` | `https://api.ai21.com/studio/v1` | No | Chat, Stream (`jamba-mini`, `jamba-large`) |
| `wandb` | `WANDB_API_KEY` | `https://api.inference.wandb.ai/v1` | No | Chat, Stream (`meta-llama/Llama-4-Scout-17B-16E-Instruct`) |
| `morph` | `MORPH_API_KEY` | `https://api.morphllm.com/v1` | No | Chat, Stream (`morph-v3-fast`) |
| `codestral` | `CODESTRAL_API_KEY` | `https://codestral.mistral.ai/v1` | No | Chat, Stream, Completions (`codestral-latest`) |
| `reka` | `REKA_API_KEY` | `https://api.reka.ai/v1` | No | Chat, Stream (`reka-flash-3`, `reka-core`) |
| `writer` | `WRITER_API_KEY` | `https://api.writer.com/v1` | Yes | Chat, Stream (`palmyra-x5`, `palmyra-x4`) |
| `nous` | `NOUS_API_KEY` | `https://inference-api.nousresearch.com/v1` | No | Chat, Stream (`Hermes-4-70B`) |
| `arcee` | `ARCEE_API_KEY` | `https://conductor.arcee.ai/v1` | No | Chat, Stream (`auto`) |
| `v0` | `V0_API_KEY` | `https://api.v0.dev/v1` | No | Chat, Stream (`v0-1.5-md`) |
| `cognition` | `COGNITION_API_KEY` | `https://api.cognition.ai/v1` | No | Chat, Stream (`cognition-default`) |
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
| `apertis` | `STIMA_API_KEY` | `https://api.stima.tech/v1` | No | Chat, Stream (`gpt-6-luna`, `max_tokens` compat) |
| `aiand` | `AIAND_API_KEY` | `https://api.aiand.com/v1` | No | Chat, Stream |
| `inferenceapis` | `INFERENCEAPIS_API_KEY` | `https://api.inferenceapis.com/v1` | No | Chat, Stream |
| `hostinger_router` | `HOSTINGER_ROUTER_API_KEY` | `https://router.hostinger.com/v1` | No | Chat, Stream, Embeddings |
| `clf_ai_gateway` | `CLF_AI_GATEWAY_API_KEY` | `https://api.clfaigateway.dev/v1` | No | Chat, Stream |
| `requesty` | `REQUESTY_API_KEY` | `https://router.requesty.ai/v1` | No | Chat, Stream (`openai/gpt-6-luna`) |
| `assemblyai` | `ASSEMBLYAI_API_KEY` | `https://llm-gateway.assemblyai.com/v1` | No | Chat, Stream |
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
| `llamacpp` | Optional (`LLAMACPP_API_KEY`) | `http://localhost:8081/v1` | Yes | Chat, Stream, Embeddings, Completions |
| `llamafile` | Optional (`LLAMAFILE_API_KEY`) | `http://localhost:8080/v1` | Yes | Chat, Stream, Embeddings, Completions |
| `docker` | Optional (`DOCKER_MODEL_RUNNER_API_KEY`) | `http://model-runner.docker.internal/engines/llama.cpp/v1` (`DOCKER_MODEL_RUNNER_BASE_URL`) | Yes | Chat, Stream, Embeddings |
| `xinference` | Optional (`XINFERENCE_API_KEY`) | `http://localhost:9997/v1` | Yes | Chat, Stream, Embeddings, Rerank, Images, Audio |
| `infinity` | Optional (`INFINITY_API_KEY`) | `http://localhost:7997` | Yes | Embeddings, Rerank |
| `localai` | Optional (`LOCALAI_API_KEY`) | `http://localhost:8080/v1` | Yes | Chat, Stream, Embeddings, Images, Audio, Completions |
| `triton` | Optional (`TRITON_API_KEY`) | `http://localhost:8000/v1` | Yes | Chat, Stream, Embeddings, Completions |
| `oobabooga` | Optional (`OOBABOOGA_API_KEY`) | `http://localhost:5000/v1` | Yes | Chat, Stream, Completions |
| `lemonade` | Optional (`LEMONADE_API_KEY`) | `http://localhost:8000/api/v1` | Yes | Chat, Stream, Embeddings |

### Multi-Account `KeyPool` Rotation

Inspired by CLIProxyAPI, Ogem's `compat.KeyPool` pools multiple upstream accounts per provider without manual router duplication:

- **Configuration**: Pass comma-separated keys via `<PROVIDER>_API_KEYS` (e.g., `DEEPSEEK_API_KEYS="sk-acct1,sk-acct2"`), a single key via the preset's `Auth Env` (default `<PROVIDER>_API_KEY`), or a YAML list under `provider_api_keys` in `config.yaml`. Blank and duplicate entries are stripped automatically.
- **Selection**: Rotates healthy credentials round-robin with least-consecutive-errors tiebreaking.
- **Per-Key Cooldown & Failover**:
  - **HTTP 429 (Rate Limit)**: Sidelines only the rate-limited key—honoring upstream `Retry-After` headers (capped at `30m` in compat requests / `24h` in the pool) or exponential backoff (`15s` base doubling up to `5m`)—and retries immediately on the next healthy key (up to 3 attempts).
  - **HTTP 401/403 (Auth Failure)**: Sidelines only the failing/revoked key for `10m` while healthy keys continue serving traffic.
  - **All Keys Cooling Down**: Fails closed immediately and reports the earliest cooldown expiry instead of hammering upstream.
  - **Sanitized Snapshots**: Status inspection (`KeyPoolSnapshot`) masks all raw credentials (e.g., `sk-...a1b2`).

### Origin-Bound ZDR Attestation

Built-in presets marked `ZDR = Yes` carry Zero Data Retention attestation bound to their canonical default origin (scheme, lowercase hostname, and effective port). If you override `<PROVIDER>_BASE_URL` or `provider_base_urls` to a different origin (such as a third-party relay or non-default host), Ogem **automatically clears `ZeroDataRetention` to `false` (fail-closed)** so requests requiring `provider.zdr: true` or `provider.data_collection: "deny"` are never routed to an unattested origin.

---

## 3. Runtime Provider Discovery (`GET /v1/providers`)

Query `GET /v1/providers` (authenticated via the same `Authorization: Bearer` / `x-api-key` gate as `/v1/models`) to inspect the full built-in catalog of 138 providers plus any configured custom OpenAI-compatible endpoints without exposing raw credentials:

- **Filters**:
  - `?category=<category>` — filter by provider category (`native`, `enterprise`, `inference`, `aggregator`, `regional`, `local`, `custom`).
  - `?configured=true` — return only providers that currently have active credentials or endpoints loaded in this gateway instance (`?configured=false` lists unconfigured built-in providers).
- **Returned Metadata**: Provider `name`, `category`, `default_base_url`, `env_api_key`, `env_base_url`, `zero_data_retention`, `capabilities`, and `configured` state.

```bash
# List all 138 built-in providers + any custom providers
curl http://localhost:8080/v1/providers \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# List only providers currently configured on this gateway
curl "http://localhost:8080/v1/providers?configured=true" \
  -H "Authorization: Bearer $OPEN_GEMINI_API_KEY"

# Filter by category (enterprise, inference, aggregator, regional, local, native)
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

## Related Guides

- [Protocols & APIs](protocols-and-apis.md) — OpenAI, Anthropic Messages, Gemini v1beta, MCP, and Realtime endpoints
- [Routing & Reliability](routing-and-reliability.md) — `ogem/auto`, `provider` preferences, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md) — Zero-trust auth, guardrails, SSRF defense, and observability
- [Configuration & Deployment](configuration.md) — Full `config.yaml` and environment variable reference
- [SDKs & Development](sdks-and-development.md) — Official Go, Python, and JS/TS SDKs
