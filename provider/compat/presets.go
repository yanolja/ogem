package compat

import (
	"fmt"
	"maps"
	"sort"
	"strings"

	json "github.com/goccy/go-json"
)

// Category is a closed enum classifying built-in OpenAI-compatible provider presets.
type Category uint8

const (
	// CategoryEnterprise covers enterprise, hyperscaler, and sovereign cloud inference endpoints.
	CategoryEnterprise Category = iota + 1
	// CategoryInference covers fast inference, serverless GPU, and frontier lab endpoints.
	CategoryInference
	// CategoryAggregator covers multi-provider gateways, routers, and specialized APIs.
	CategoryAggregator
	// CategoryRegional covers APAC, global, and regional frontier model providers.
	CategoryRegional
	// CategoryLocal covers self-hosted and local inference engines.
	CategoryLocal
)

// String returns the canonical lowercase identifier for Category.
func (c Category) String() string {
	switch c {
	case CategoryEnterprise:
		return "enterprise"
	case CategoryInference:
		return "inference"
	case CategoryAggregator:
		return "aggregator"
	case CategoryRegional:
		return "regional"
	case CategoryLocal:
		return "local"
	default:
		return "unknown"
	}
}

// Valid reports whether c is one of the defined Category values.
func (c Category) Valid() bool {
	return c >= CategoryEnterprise && c <= CategoryLocal
}

// MarshalJSON encodes Category as its canonical JSON string identifier.
func (c Category) MarshalJSON() ([]byte, error) {
	return json.Marshal(c.String())
}

// Capabilities declares which OpenAI-compatible surfaces a provider preset natively supports.
type Capabilities struct {
	Chat            bool `json:"chat"`
	Stream          bool `json:"stream"`
	Embeddings      bool `json:"embeddings"`
	Rerank          bool `json:"rerank"`
	Images          bool `json:"images"`
	Audio           bool `json:"audio"`
	TextCompletions bool `json:"text_completions"`
}

// Preset describes a built-in OpenAI-compatible inference provider definition.
type Preset struct {
	Name                           string            `json:"name"`
	Category                       Category          `json:"category"`
	DefaultBaseURL                 string            `json:"default_base_url"`
	EnvAPIKey                      string            `json:"env_api_key"`
	EnvBaseURL                     string            `json:"env_base_url"`
	PingModel                      string            `json:"ping_model"`
	RequiresAPIKey                 bool              `json:"requires_api_key"`
	ZeroDataRetention              bool              `json:"zero_data_retention"`
	MaxCompletionTokensAsMaxTokens bool              `json:"max_completion_tokens_as_max_tokens,omitempty"`
	AuthHeader                     string            `json:"auth_header,omitempty"`
	AuthPrefix                     string            `json:"auth_prefix,omitempty"`
	NoAuthPrefix                   bool              `json:"no_auth_prefix,omitempty"`
	ChatPath                       string            `json:"chat_path,omitempty"`
	RerankTopKField                bool              `json:"rerank_top_k_field,omitempty"`
	SupportsWebSearchOptions       bool              `json:"supports_web_search_options,omitempty"`
	DefaultHeaders                 map[string]string `json:"default_headers,omitempty"`
	Capabilities                   Capabilities      `json:"capabilities"`
}

type presetOption func(*Preset)

func withZDR() presetOption {
	return func(p *Preset) { p.ZeroDataRetention = true }
}

func withMaxTokensCompat() presetOption {
	return func(p *Preset) { p.MaxCompletionTokensAsMaxTokens = true }
}

func withChatPath(path string) presetOption {
	return func(p *Preset) { p.ChatPath = path }
}

func withRawAuthHeader() presetOption {
	return func(p *Preset) { p.NoAuthPrefix = true }
}

func withRerankTopK() presetOption {
	return func(p *Preset) { p.RerankTopKField = true }
}

func withWebSearchOptions() presetOption {
	return func(p *Preset) { p.SupportsWebSearchOptions = true }
}

func withHeader(k, v string) presetOption {
	return func(p *Preset) {
		if p.DefaultHeaders == nil {
			p.DefaultHeaders = make(map[string]string)
		}
		p.DefaultHeaders[k] = v
	}
}

func withEnvKey(envAPIKey string) presetOption {
	return func(p *Preset) { p.EnvAPIKey = envAPIKey }
}

func withEnv(envAPIKey, envBaseURL string) presetOption {
	return func(p *Preset) {
		p.EnvAPIKey = envAPIKey
		p.EnvBaseURL = envBaseURL
	}
}

func cloudPreset(
	name string,
	category Category,
	defaultBaseURL string,
	pingModel string,
	caps Capabilities,
	opts ...presetOption,
) Preset {
	envPrefix := strings.ToUpper(name)
	p := Preset{
		Name:           name,
		Category:       category,
		DefaultBaseURL: defaultBaseURL,
		EnvAPIKey:      envPrefix + "_API_KEY",
		EnvBaseURL:     envPrefix + "_BASE_URL",
		PingModel:      pingModel,
		RequiresAPIKey: true,
		Capabilities:   caps,
	}
	for _, opt := range opts {
		opt(&p)
	}
	return p
}

func localPreset(
	name string,
	defaultBaseURL string,
	pingModel string,
	caps Capabilities,
	opts ...presetOption,
) Preset {
	envPrefix := strings.ToUpper(name)
	p := Preset{
		Name:              name,
		Category:          CategoryLocal,
		DefaultBaseURL:    defaultBaseURL,
		EnvAPIKey:         envPrefix + "_API_KEY",
		EnvBaseURL:        envPrefix + "_BASE_URL",
		PingModel:         pingModel,
		RequiresAPIKey:    false,
		ZeroDataRetention: true,
		Capabilities:      caps,
	}
	for _, opt := range opts {
		opt(&p)
	}
	return p
}

var (
	capsChat              = Capabilities{Chat: true, Stream: true}
	capsChatEmbed         = Capabilities{Chat: true, Stream: true, Embeddings: true}
	capsChatComplete      = Capabilities{Chat: true, Stream: true, TextCompletions: true}
	capsChatEmbedComplete = Capabilities{Chat: true, Stream: true, Embeddings: true, TextCompletions: true}
	capsChatImages        = Capabilities{Chat: true, Stream: true, Images: true}
	capsChatEmbedImages   = Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true}
	capsEmbedRerank       = Capabilities{Embeddings: true, Rerank: true}
)

var builtinPresets = indexPresets([]Preset{
	// --- Enterprise & Sovereign Cloud (20) ---
	cloudPreset("cloudflare", CategoryEnterprise, "https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1", "@cf/meta/llama-4-scout-17b-16e-instruct", capsChatEmbed),
	cloudPreset("nvidia", CategoryEnterprise, "https://integrate.api.nvidia.com/v1", "meta/llama-4-scout-17b-16e-instruct", capsChatEmbed),
	cloudPreset("azure_ai", CategoryEnterprise, "https://{resource}.services.ai.azure.com/models", "gpt-5.4-mini", capsChatEmbed),
	cloudPreset("github", CategoryEnterprise, "https://models.github.ai/inference", "openai/gpt-5.4-mini", capsChatEmbed, withEnv("GITHUB_TOKEN", "GITHUB_MODELS_BASE_URL")),
	cloudPreset("databricks", CategoryEnterprise, "https://{workspace}.cloud.databricks.com/serving-endpoints", "databricks-meta-llama-4-scout", capsChatEmbed, withZDR()),
	cloudPreset("snowflake", CategoryEnterprise, "https://{account_id}.snowflakecomputing.com/api/v2/cortex/v1", "llama4-scout", capsChatEmbed, withZDR()),
	cloudPreset("vercel", CategoryEnterprise, "https://ai-gateway.vercel.sh/v1", "openai/gpt-6-luna", capsChatEmbed, withEnv("VERCEL_AI_GATEWAY_API_KEY", "VERCEL_AI_GATEWAY_BASE_URL")),
	cloudPreset("scaleway", CategoryEnterprise, "https://api.scaleway.ai/v1", "llama-3.3-70b-instruct", capsChatEmbed, withZDR(), withEnvKey("SCW_SECRET_KEY")),
	cloudPreset("ovhcloud", CategoryEnterprise, "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1", "Mistral-Small-3.2-24B-Instruct", capsChatEmbed, withZDR()),
	cloudPreset("gradient", CategoryEnterprise, "https://inference.do-ai.run/v1", "llama3.3-instruct-70b", capsChat),
	cloudPreset("heroku", CategoryEnterprise, "https://us.inference.heroku.com/v1", "claude-4-sonnet", capsChatEmbedImages, withEnv("HEROKU_INFERENCE_KEY", "HEROKU_INFERENCE_URL")),
	cloudPreset("amazon_nova", CategoryEnterprise, "https://api.nova.amazon.com/v1", "nova-2-lite-v1", capsChat),
	cloudPreset("bedrock_mantle", CategoryEnterprise, "https://bedrock-mantle.us-east-1.api.aws/v1", "openai.gpt-oss-20b-1:0", capsChat, withZDR(), withEnvKey("AWS_BEARER_TOKEN_BEDROCK")),
	cloudPreset("datarobot", CategoryEnterprise, "https://app.datarobot.com/api/v2/genai/llmgw", "azure/gpt-5.4-mini", capsChat, withZDR(), withEnvKey("DATAROBOT_API_TOKEN")),
	cloudPreset("huawei_maas", CategoryEnterprise, "https://api-ap-southeast-1.modelarts-maas.com/openai/v1", "deepseek-v3", capsChat),
	cloudPreset("clarifai", CategoryEnterprise, "https://api.clarifai.com/v2/ext/openai/v1", "openai/chat-completion/models/gpt-5-4-mini", capsChatEmbed),
	cloudPreset("predibase", CategoryEnterprise, "https://serving.app.predibase.com/{tenant_id}/deployments/v2/llms/{model}/v1", "llama-4-scout", capsChat, withZDR()),
	cloudPreset("crusoe", CategoryEnterprise, "https://api.inference.crusoecloud.com/v1", "meta-llama/Llama-4-Scout-17B-16E-Instruct", capsChat, withZDR(), withMaxTokensCompat()),
	cloudPreset("gmi", CategoryEnterprise, "https://api.gmi-serving.com/v1", "deepseek-ai/DeepSeek-V3", capsChat, withZDR()),
	cloudPreset("oci", CategoryEnterprise, "https://inference.generativeai.us-chicago-1.oci.oraclecloud.com/openai/v1", "meta.llama-4-scout", capsChatEmbed, withZDR()),

	// --- Fast Inference, Serverless GPU & Frontier Labs (54) ---
	cloudPreset("together", CategoryInference, "https://api.together.xyz/v1", "meta-llama/Llama-4-Scout-17B-16E-Instruct", Capabilities{Chat: true, Stream: true, Embeddings: true, Rerank: true, Images: true}),
	cloudPreset("fireworks", CategoryInference, "https://api.fireworks.ai/inference/v1", "accounts/fireworks/models/deepseek-v3p1", Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true, TextCompletions: true}, withZDR()),
	cloudPreset("perplexity", CategoryInference, "https://api.perplexity.ai", "sonar", capsChat, withZDR(), withMaxTokensCompat(), withWebSearchOptions()),
	cloudPreset("cerebras", CategoryInference, "https://api.cerebras.ai/v1", "llama-4-scout-17b-16e-instruct", capsChat, withZDR()),
	cloudPreset("sambanova", CategoryInference, "https://api.sambanova.ai/v1", "Meta-Llama-4-Scout-17B-16E-Instruct", capsChat, withZDR()),
	cloudPreset("deepinfra", CategoryInference, "https://api.deepinfra.com/v1/openai", "meta-llama/Llama-4-Scout-17B-16E-Instruct", capsChatEmbedImages, withZDR()),
	cloudPreset("nebius", CategoryInference, "https://api.tokenfactory.nebius.com/v1", "Qwen/Qwen3.8-27B", capsChatEmbedImages, withZDR()),
	cloudPreset("novita", CategoryInference, "https://api.novita.ai/v3/openai", "deepseek/deepseek-v3", capsChatComplete),
	cloudPreset("voyage", CategoryInference, "https://api.voyageai.com/v1", "voyage-4-lite", capsEmbedRerank, withZDR(), withRerankTopK()),
	cloudPreset("jina", CategoryInference, "https://api.jina.ai/v1", "jina-embeddings-v4", capsEmbedRerank, withZDR()),
	cloudPreset("meta", CategoryInference, "https://api.meta.ai/v1", "Llama-4-Scout-17B-16E-Instruct", capsChat),
	cloudPreset("baseten", CategoryInference, "https://inference.baseten.co/v1", "deepseek-ai/DeepSeek-V3", capsChatEmbed, withZDR()),
	cloudPreset("friendli", CategoryInference, "https://api.friendli.ai/serverless/v1", "meta-llama/Llama-4-Scout-17B-16E-Instruct", capsChat, withZDR(), withEnvKey("FRIENDLI_TOKEN")),
	cloudPreset("lambda", CategoryInference, "https://api.lambda.ai/v1", "llama-4-scout-17b-16e-instruct", capsChat, withZDR()),
	cloudPreset("hyperbolic", CategoryInference, "https://api.hyperbolic.xyz/v1", "meta-llama/Llama-4-Scout-17B-16E-Instruct", Capabilities{Chat: true, Stream: true, Images: true, Audio: true}),
	cloudPreset("featherless", CategoryInference, "https://api.featherless.ai/v1", "Qwen/Qwen3.8-27B-Instruct", capsChatComplete),
	cloudPreset("nscale", CategoryInference, "https://inference.api.nscale.com/v1", "meta-llama/Llama-4-Scout-17B-16E-Instruct", capsChatEmbed, withZDR()),
	cloudPreset("inception", CategoryInference, "https://api.inceptionlabs.ai/v1", "mercury-coder-small", capsChatComplete),
	cloudPreset("ai21", CategoryInference, "https://api.ai21.com/studio/v1", "jamba-mini", capsChat, withMaxTokensCompat()),
	cloudPreset("wandb", CategoryInference, "https://api.inference.wandb.ai/v1", "meta-llama/Llama-4-Scout-17B-16E-Instruct", capsChat),
	cloudPreset("morph", CategoryInference, "https://api.morphllm.com/v1", "morph-v3-fast", capsChat),
	cloudPreset("codestral", CategoryInference, "https://codestral.mistral.ai/v1", "codestral-latest", capsChatComplete, withMaxTokensCompat()),
	cloudPreset("reka", CategoryInference, "https://api.reka.ai/v1", "reka-flash-3", capsChat),
	cloudPreset("writer", CategoryInference, "https://api.writer.com/v1", "palmyra-x5", capsChat, withZDR(), withChatPath("/chat")),
	cloudPreset("nous", CategoryInference, "https://inference-api.nousresearch.com/v1", "Hermes-4-70B", capsChat),
	cloudPreset("arcee", CategoryInference, "https://models.arcee.ai/v1", "auto", capsChat),
	cloudPreset("v0", CategoryInference, "https://api.v0.dev/v1", "v0-1.5-md", capsChat),
	cloudPreset("replicate", CategoryInference, "https://openai-proxy.replicate.com/v1", "default", capsChat, withEnvKey("REPLICATE_API_TOKEN")),
	cloudPreset("parasail", CategoryInference, "https://api.parasail.io/v1", "parasail-llama-4-scout", capsChat, withZDR()),
	cloudPreset("veniceai", CategoryInference, "https://api.venice.ai/api/v1", "llama-3.3-70b", capsChatImages, withZDR(), withEnv("VENICE_AI_API_KEY", "VENICE_AI_BASE_URL")),
	cloudPreset("chutes", CategoryInference, "https://llm.chutes.ai/v1", "deepseek-ai/DeepSeek-V3", capsChat, withMaxTokensCompat()),
	cloudPreset("synthetic", CategoryInference, "https://api.synthetic.new/openai/v1", "hf:deepseek-ai/DeepSeek-V3", capsChat, withZDR(), withMaxTokensCompat()),
	cloudPreset("tensormesh", CategoryInference, "https://serverless.tensormesh.ai/v1", "default", capsChat, withMaxTokensCompat(), withEnv("TENSORMESH_INFERENCE_API_KEY", "TENSORMESH_SERVERLESS_BASE_URL")),
	cloudPreset("compactifai", CategoryInference, "https://api.compactif.ai/v1", "cai-llama-4-scout", capsChat),
	cloudPreset("publicai", CategoryInference, "https://api.publicai.co/v1", "swiss-ai/apertus-8b-instruct", capsChat, withMaxTokensCompat()),
	cloudPreset("libertai", CategoryInference, "https://api.libertai.io/v1", "qwen3-32b", capsChat, withZDR(), withMaxTokensCompat()),
	cloudPreset("phala", CategoryInference, "https://api.redpill.ai/v1", "phala/deepseek-chat-v3", capsChat, withZDR()),
	cloudPreset("zerogpu", CategoryInference, "https://api.zerogpu.ai/v1", "default", capsChat),
	cloudPreset("openinfer", CategoryInference, "https://api.openinfer.ai/v1", "default", capsChat),
	cloudPreset("prism", CategoryInference, "https://api.prisminference.com/v1", "default", capsChat),
	cloudPreset("cortecs", CategoryInference, "https://api.cortecs.ai/v1", "default", capsChat),
	cloudPreset("coralbricks", CategoryInference, "https://inference.coralbricks.ai/v1", "default", capsChat),
	cloudPreset("sail", CategoryInference, "https://api.sailresearch.com/v1", "default", capsChat),
	cloudPreset("lyceum", CategoryInference, "https://api.lyceum.technology/openai/v1", "default", capsChatEmbed),
	cloudPreset("wally", CategoryInference, "https://inference.runanywhere.ai/v1", "default", capsChat),
	cloudPreset("darkbloom", CategoryInference, "https://api.darkbloom.dev/v1", "default", capsChat, withMaxTokensCompat()),
	cloudPreset("pinstripes", CategoryInference, "https://pinstripes.io/v1", "default", capsChat, withMaxTokensCompat()),
	cloudPreset("scx_ai", CategoryInference, "https://api.scx.ai/v1", "default", capsChat, withMaxTokensCompat(), withEnv("SCX_API_KEY", "SCX_BASE_URL")),
	cloudPreset("resetdata", CategoryInference, "https://api.resetdata.ai/api/v1", "default", capsChat, withMaxTokensCompat()),
	cloudPreset("empiriolabs", CategoryInference, "https://api.empiriolabs.ai/v1", "default", capsChatEmbed, withMaxTokensCompat()),
	cloudPreset("llamagate", CategoryInference, "https://api.llamagate.dev/v1", "default", capsChat, withMaxTokensCompat()),
	cloudPreset("abliteration", CategoryInference, "https://api.abliteration.ai/v1", "default", capsChat),
	cloudPreset("refuseless", CategoryInference, "https://api.refuseless.com/v1", "default", capsChat),
	cloudPreset("kyma", CategoryInference, "https://kymaapi.com/v1", "default", capsChat),

	// --- Aggregators, Gateways & Specialized APIs (14) ---
	cloudPreset("aiml", CategoryAggregator, "https://api.aimlapi.com/v1", "gpt-6-luna", Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true}),
	cloudPreset("cometapi", CategoryAggregator, "https://api.cometapi.com/v1", "gpt-6-luna", capsChatEmbedImages),
	cloudPreset("helicone", CategoryAggregator, "https://ai-gateway.helicone.ai/v1", "openai/gpt-6-luna", capsChat),
	cloudPreset("aihubmix", CategoryAggregator, "https://aihubmix.com/v1", "gpt-6-luna", capsChatEmbedImages),
	cloudPreset("poe", CategoryAggregator, "https://api.poe.com/v1", "Claude-Sonnet-5.5", capsChat, withMaxTokensCompat()),
	cloudPreset("nanogpt", CategoryAggregator, "https://nano-gpt.com/api/v1", "chatgpt-5.4-mini", capsChatImages, withMaxTokensCompat()),
	// Apertis (formerly Stima; STIMA_API_KEY was the legacy env name).
	cloudPreset("apertis", CategoryAggregator, "https://api.apertis.ai/v1", "gpt-6-luna", capsChat, withMaxTokensCompat()),
	cloudPreset("aiand", CategoryAggregator, "https://api.aiand.com/v1", "default", capsChat),
	cloudPreset("inferenceapis", CategoryAggregator, "https://api.inferenceapis.com/v1", "default", capsChat),
	cloudPreset("hostinger_router", CategoryAggregator, "https://router.hostinger.com/v1", "default", capsChatEmbed),
	cloudPreset("clf_ai_gateway", CategoryAggregator, "https://api.clfaigateway.dev/v1", "default", capsChat),
	cloudPreset("requesty", CategoryAggregator, "https://router.requesty.ai/v1", "openai/gpt-6-luna", capsChat),
	cloudPreset("assemblyai", CategoryAggregator, "https://llm-gateway.assemblyai.com/v1", "default", capsChat, withRawAuthHeader()),
	cloudPreset("charity_engine", CategoryAggregator, "https://api.charityengine.services/remotejobs/v2/inference", "default", capsChat, withMaxTokensCompat()),

	// --- APAC, Global & Regional Frontier Labs (19) ---
	cloudPreset("deepseek", CategoryRegional, "https://api.deepseek.com/v1", "deepseek-chat", capsChatComplete),
	cloudPreset("dashscope", CategoryRegional, "https://dashscope-intl.aliyuncs.com/compatible-mode/v1", "qwen3.8-27b", capsChatEmbed),
	cloudPreset("moonshot", CategoryRegional, "https://api.moonshot.ai/v1", "kimi-k2.5", capsChat),
	cloudPreset("zhipu", CategoryRegional, "https://open.bigmodel.cn/api/paas/v4", "glm-5", capsChatEmbed),
	cloudPreset("upstage", CategoryRegional, "https://api.upstage.ai/v1", "solar-pro2", capsChatEmbed),
	cloudPreset("minimax", CategoryRegional, "https://api.minimax.io/v1", "MiniMax-M1", capsChat),
	cloudPreset("volcengine", CategoryRegional, "https://ark.cn-beijing.volces.com/api/v3", "doubao-1.5-pro-32k", capsChatEmbed, withEnv("ARK_API_KEY", "ARK_BASE_URL")),
	cloudPreset("tencent", CategoryRegional, "https://tokenhub-intl.tencentcloudmaas.com/v1", "hunyuan-turbo", capsChatEmbed),
	cloudPreset("zai", CategoryRegional, "https://api.z.ai/api/paas/v4", "glm-5", capsChatEmbed),
	cloudPreset("modelscope", CategoryRegional, "https://api-inference.modelscope.cn/v1", "Qwen/Qwen3.8-27B-Instruct", capsChatEmbed),
	cloudPreset("siliconflow", CategoryRegional, "https://api.siliconflow.com/v1", "Qwen/Qwen3.8-27B-Instruct", Capabilities{Chat: true, Stream: true, Embeddings: true, Rerank: true, Images: true}),
	cloudPreset("stepfun", CategoryRegional, "https://api.stepfun.com/v1", "step-2-mini", Capabilities{Chat: true, Stream: true, Images: true, Audio: true}),
	cloudPreset("xiaomi_mimo", CategoryRegional, "https://api.xiaomimimo.com/v1", "mimo-v2-flash", capsChat, withMaxTokensCompat()),
	cloudPreset("sarvam", CategoryRegional, "https://api.sarvam.ai/v1", "sarvam-m", capsChat, withMaxTokensCompat()),
	cloudPreset("neosantara", CategoryRegional, "https://api.neosantara.xyz/v1", "default", capsChat, withMaxTokensCompat()),
	cloudPreset("streamlake", CategoryRegional, "https://vanchin.streamlake.ai/api/gateway/v1/endpoints", "default", capsChat),
	cloudPreset("vispark", CategoryRegional, "https://api.lab.vispark.in/v1", "default", capsChatComplete, withMaxTokensCompat(), withEnv("VISPARK_LAB_API_KEY", "VISPARK_LAB_BASE_URL")),
	cloudPreset("maritalk", CategoryRegional, "https://chat.maritaca.ai/api", "sabia-3", capsChat),
	cloudPreset("yi", CategoryRegional, "https://api.lingyiwanwu.com/v1", "yi-lightning", capsChat),

	// --- Self-Hosted & Local Engines (13) ---
	localPreset("ollama", "http://localhost:11434/v1", "qwen3.8:27b", capsChatEmbed),
	localPreset("vllm", "http://localhost:8000/v1", "default", capsChatEmbedComplete),
	localPreset("lmstudio", "http://localhost:1234/v1", "default", capsChatEmbed),
	localPreset("sglang", "http://localhost:30000/v1", "default", capsChatEmbedComplete),
	// Classic llama-server default port 8080 (newer builds may also listen on 9931).
	localPreset("llamacpp", "http://localhost:8080/v1", "default", capsChatEmbedComplete),
	localPreset("llamafile", "http://localhost:8080/v1", "default", capsChatEmbedComplete),
	localPreset("docker", "http://model-runner.docker.internal/engines/llama.cpp/v1", "default", capsChatEmbed, withEnv("DOCKER_MODEL_RUNNER_API_KEY", "DOCKER_MODEL_RUNNER_BASE_URL")),
	localPreset("xinference", "http://localhost:9997/v1", "default", Capabilities{Chat: true, Stream: true, Embeddings: true, Rerank: true, Images: true, Audio: true}),
	localPreset("infinity", "http://localhost:7997", "default", capsEmbedRerank),
	localPreset("localai", "http://localhost:8080/v1", "default", Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true, TextCompletions: true}),
	localPreset("triton", "http://localhost:8000/v1", "default", capsChatEmbedComplete),
	localPreset("oobabooga", "http://localhost:5000/v1", "default", capsChatComplete),
	localPreset("lemonade", "http://localhost:13305/api/v1", "default", capsChatEmbed),
})

func indexPresets(presets []Preset) map[string]Preset {
	out := make(map[string]Preset, len(presets))
	for _, p := range presets {
		if _, dup := out[p.Name]; dup {
			panic(fmt.Sprintf("compat: duplicate built-in preset %q", p.Name))
		}
		out[p.Name] = p
	}
	return out
}

// PresetCount returns the total number of built-in OpenAI-compatible presets.
func PresetCount() int {
	return len(builtinPresets)
}

// LookupPreset returns a defensive copy of the built-in Preset registered under name.
func LookupPreset(name string) (Preset, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	p, ok := builtinPresets[key]
	if !ok {
		return Preset{}, false
	}
	return clonePreset(p), true
}

// AllPresets returns a defensively copied, name-sorted slice of all built-in presets.
func AllPresets() []Preset {
	out := make([]Preset, 0, len(builtinPresets))
	for _, p := range builtinPresets {
		out = append(out, clonePreset(p))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// PresetsByCategory returns a defensively copied, name-sorted slice of built-in presets
// belonging to cat. An invalid category fails closed and returns an empty slice.
func PresetsByCategory(cat Category) []Preset {
	if !cat.Valid() {
		return []Preset{}
	}
	out := make([]Preset, 0)
	for _, p := range builtinPresets {
		if p.Category == cat {
			out = append(out, clonePreset(p))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func clonePreset(p Preset) Preset {
	if len(p.DefaultHeaders) > 0 {
		p.DefaultHeaders = maps.Clone(p.DefaultHeaders)
	}
	return p
}
