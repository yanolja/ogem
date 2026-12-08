package compat

import (
	"maps"
	"sort"
	"strings"
)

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
	Name              string            `json:"name"`
	DefaultBaseURL    string            `json:"default_base_url"`
	EnvAPIKey         string            `json:"env_api_key"`
	EnvBaseURL        string            `json:"env_base_url"`
	PingModel         string            `json:"ping_model"`
	RequiresAPIKey    bool              `json:"requires_api_key"`
	ZeroDataRetention bool              `json:"zero_data_retention"`
	DefaultHeaders    map[string]string `json:"default_headers,omitempty"`
	Capabilities      Capabilities      `json:"capabilities"`
}

func newPreset(
	name string,
	defaultBaseURL string,
	pingModel string,
	requiresAPIKey bool,
	zeroDataRetention bool,
	caps Capabilities,
) Preset {
	envPrefix := strings.ToUpper(name)
	return Preset{
		Name:              name,
		DefaultBaseURL:    defaultBaseURL,
		EnvAPIKey:         envPrefix + "_API_KEY",
		EnvBaseURL:        envPrefix + "_BASE_URL",
		PingModel:         pingModel,
		RequiresAPIKey:    requiresAPIKey,
		ZeroDataRetention: zeroDataRetention,
		Capabilities:      caps,
	}
}

var builtinPresets = map[string]Preset{
	"deepseek": newPreset(
		"deepseek",
		"https://api.deepseek.com/v1",
		"deepseek-chat",
		true,
		false,
		Capabilities{Chat: true, Stream: true, TextCompletions: true},
	),
	"together": newPreset(
		"together",
		"https://api.together.xyz/v1",
		"meta-llama/Llama-4-Scout-17B-16E-Instruct",
		true,
		false,
		Capabilities{Chat: true, Stream: true, Embeddings: true, Rerank: true, Images: true},
	),
	"fireworks": newPreset(
		"fireworks",
		"https://api.fireworks.ai/inference/v1",
		"accounts/fireworks/models/deepseek-v3p1",
		true,
		true,
		Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true, TextCompletions: true},
	),
	"perplexity": newPreset(
		"perplexity",
		"https://api.perplexity.ai",
		"sonar",
		true,
		true,
		Capabilities{Chat: true, Stream: true},
	),
	"cerebras": newPreset(
		"cerebras",
		"https://api.cerebras.ai/v1",
		"llama-4-scout-17b-16e-instruct",
		true,
		true,
		Capabilities{Chat: true, Stream: true},
	),
	"sambanova": newPreset(
		"sambanova",
		"https://api.sambanova.ai/v1",
		"Meta-Llama-4-Scout-17B-16E-Instruct",
		true,
		true,
		Capabilities{Chat: true, Stream: true},
	),
	"deepinfra": newPreset(
		"deepinfra",
		"https://api.deepinfra.com/v1/openai",
		"meta-llama/Llama-4-Scout-17B-16E-Instruct",
		true,
		true,
		Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true},
	),
	"nebius": newPreset(
		"nebius",
		"https://api.studio.nebius.com/v1",
		"Qwen/Qwen3.8-27B",
		true,
		true,
		Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true},
	),
	"novita": newPreset(
		"novita",
		"https://api.novita.ai/v3/openai",
		"deepseek/deepseek-v3",
		true,
		false,
		Capabilities{Chat: true, Stream: true, TextCompletions: true},
	),
	"nvidia": newPreset(
		"nvidia",
		"https://integrate.api.nvidia.com/v1",
		"meta/llama-4-scout-17b-16e-instruct",
		true,
		false,
		Capabilities{Chat: true, Stream: true, Embeddings: true},
	),
	"cloudflare": newPreset(
		"cloudflare",
		"https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1",
		"@cf/meta/llama-4-scout-17b-16e-instruct",
		true,
		false,
		Capabilities{Chat: true, Stream: true, Embeddings: true},
	),
	"dashscope": newPreset(
		"dashscope",
		"https://dashscope-intl.aliyuncs.com/compatible-mode/v1",
		"qwen3.8-27b",
		true,
		false,
		Capabilities{Chat: true, Stream: true, Embeddings: true},
	),
	"moonshot": newPreset(
		"moonshot",
		"https://api.moonshot.ai/v1",
		"kimi-k2.5",
		true,
		false,
		Capabilities{Chat: true, Stream: true},
	),
	"zhipu": newPreset(
		"zhipu",
		"https://open.bigmodel.cn/api/paas/v4",
		"glm-5",
		true,
		false,
		Capabilities{Chat: true, Stream: true, Embeddings: true},
	),
	"ollama": newPreset(
		"ollama",
		"http://localhost:11434/v1",
		"qwen3.8:27b",
		false,
		true,
		Capabilities{Chat: true, Stream: true, Embeddings: true},
	),
	"vllm": newPreset(
		"vllm",
		"http://localhost:8000/v1",
		"default",
		false,
		true,
		Capabilities{Chat: true, Stream: true, Embeddings: true, TextCompletions: true},
	),
	"lmstudio": newPreset(
		"lmstudio",
		"http://localhost:1234/v1",
		"default",
		false,
		true,
		Capabilities{Chat: true, Stream: true, Embeddings: true},
	),
	"voyage": newPreset(
		"voyage",
		"https://api.voyageai.com/v1",
		"voyage-4-lite",
		true,
		true,
		Capabilities{Embeddings: true, Rerank: true},
	),
	"jina": newPreset(
		"jina",
		"https://api.jina.ai/v1",
		"jina-embeddings-v4",
		true,
		true,
		Capabilities{Embeddings: true, Rerank: true},
	),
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

func clonePreset(p Preset) Preset {
	if len(p.DefaultHeaders) > 0 {
		p.DefaultHeaders = maps.Clone(p.DefaultHeaders)
	}
	return p
}
