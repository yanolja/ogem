package migrate

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/routing"
)

func parseGeneratedConfig(t *testing.T, yamlText string) config.Config {
	t.Helper()
	var cfg config.Config
	err := yaml.Unmarshal([]byte(yamlText), &cfg)
	require.NoError(t, err, "generated config.yaml must unmarshal cleanly into config.Config:\n%s", yamlText)
	return cfg
}

func assertSecretsNeverLeaked(t *testing.T, res *MigrationResult, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		assert.NotContains(t, res.ConfigYAML, secret, "raw secret must NEVER appear in ConfigYAML")
		assert.NotContains(t, res.Summary, secret, "raw secret must NEVER appear in Summary")
		for _, w := range res.Warnings {
			assert.NotContains(t, w, secret, "raw secret must NEVER appear in Warnings")
		}
	}
}

func TestFromLiteLLM_RealWorldMultiProvider(t *testing.T) {
	// Ensure process environment values are NEVER dereferenced into output.
	liveOpenAIVal := "sk-live-process-env-openai-999999999"
	liveAnthropicVal := "sk-ant-live-process-env-888888888"
	t.Setenv("OPENAI_API_KEY", liveOpenAIVal)
	t.Setenv("ANTHROPIC_API_KEY", liveAnthropicVal)

	literalGeminiKey := "AIzaSyLiteralGeminiKeySecret123456"
	literalDeepSeekKey1 := "sk-deepseek-literal-acct-one-111"
	literalDeepSeekKey2 := "sk-deepseek-literal-acct-two-222"
	literalMasterKey := "sk-litellm-master-secret-987654"
	literalRedisVal := "redis-test-fixture-value-777"

	input := `
model_list:
  - model_name: smart-gpt
    litellm_params:
      model: openai/gpt-5.4
      api_key: os.environ/OPENAI_API_KEY
      rpm: 5000
      tpm: 25000000
    model_info:
      max_tokens: 128000

  - model_name: claude-prod
    litellm_params:
      model: anthropic/claude-sonnet-4-6
      api_key: os.environ/ANTHROPIC_API_KEY
      rpm: 2000
      tpm: 1000000

  - model_name: gemini-fast
    litellm_params:
      model: gemini/gemini-3.8-flash
      api_key: ` + literalGeminiKey + `
      rpm: 3000

  - model_name: vertex-pro
    litellm_params:
      model: vertex_ai/gemini-4-carbon
      vertex_project: my-gcp-prod
      vertex_location: europe-west4

  - model_name: bedrock-claude
    litellm_params:
      model: bedrock/us.anthropic.claude-sonnet-5-5-v1:0
      aws_region_name: us-west-2

  - model_name: azure-gpt
    litellm_params:
      model: azure/gpt54-prod-deployment
      api_key: os.environ/AZURE_API_KEY
      api_base: https://acme-openai.openai.azure.com/
      api_version: "2025-04-01-preview"

  - model_name: together-llama
    litellm_params:
      model: together_ai/meta-llama/Llama-4-Scout-17B-16E-Instruct
      api_key: os.environ/TOGETHER_API_KEY

  - model_name: fireworks-ds
    litellm_params:
      model: fireworks_ai/accounts/fireworks/models/deepseek-v3p1
      api_key: os.environ/FIREWORKS_API_KEY

  - model_name: xai-grok
    litellm_params:
      model: xai/grok-4.7
      api_key: os.environ/XAI_API_KEY

  - model_name: ds-chat-1
    litellm_params:
      model: deepseek/deepseek-chat
      api_key: ` + literalDeepSeekKey1 + `

  - model_name: ds-chat-2
    litellm_params:
      model: deepseek/deepseek-reasoner
      api_key: ` + literalDeepSeekKey2 + `

  - model_name: or-claude
    litellm_params:
      model: openrouter/anthropic/claude-sonnet-4-6
      api_key: os.environ/OPENROUTER_API_KEY

  - model_name: groq-oss
    litellm_params:
      model: groq/openai/gpt-oss-120b
      api_key: os.environ/GROQ_API_KEY

  - model_name: mistral-large
    litellm_params:
      model: mistral/mistral-large-4-0
      api_key: os.environ/MISTRAL_API_KEY

  - model_name: cohere-cmd
    litellm_params:
      model: cohere/command-a-plus-05-2026
      api_key: os.environ/COHERE_API_KEY

  - model_name: local-qwen
    litellm_params:
      model: ollama/qwen3.8:27b
      api_base: http://127.0.0.1:11434/v1

  - model_name: fast-cerebras
    litellm_params:
      model: cerebras/llama-4-scout-17b-16e-instruct
      api_key: os.environ/CEREBRAS_API_KEY

  - model_name: corp-llm
    litellm_params:
      model: acme_internal/llama-corp-70b
      api_base: https://llm.acme.internal/v1
      api_key: os.environ/ACME_LLM_TOKEN

router_settings:
  routing_strategy: latency-based-routing
  num_retries: 3
  timeout: 90
  fallbacks:
    - smart-gpt:
        - claude-prod
        - gemini-fast
    - claude-prod:
        - smart-gpt

general_settings:
  master_key: ` + literalMasterKey + `
  proxy_batch_write_at: 60

litellm_settings:
  cache: true
  cache_params:
    type: redis
    host: redis://default:` + literalRedisVal + `@valkey.internal:6379
    ttl: 600
  drop_params: true
  set_verbose: true
`

	res, err := FromLiteLLM([]byte(input))
	require.NoError(t, err)
	require.NotNil(t, res)

	// Security invariant: neither hardcoded nor live process env secrets leak anywhere.
	assertSecretsNeverLeaked(t, res,
		literalGeminiKey,
		literalDeepSeekKey1,
		literalDeepSeekKey2,
		literalMasterKey,
		literalRedisVal,
		liveOpenAIVal,
		liveAnthropicVal,
	)
	// Process env values must never even appear in EnvDraft/EnvVars.
	assert.NotContains(t, res.EnvDraft, liveOpenAIVal)
	assert.NotContains(t, res.EnvDraft, liveAnthropicVal)
	assert.Contains(t, res.EnvDraft, "chmod 600 .env")

	// Verify exact provider mapping.
	expectedProviders := []string{
		"acme_internal", "azure", "bedrock", "cerebras", "claude", "cohere",
		"deepseek", "fireworks", "groq", "mistral", "ollama", "openai",
		"openrouter", "studio", "together", "vertex", "xai",
	}
	assert.Equal(t, expectedProviders, res.Providers)
	assert.Equal(t, 18, res.MigratedModels)

	// Verify env var preservation & multi-key grouping.
	assert.Equal(t, "", res.EnvVars["OPENAI_API_KEY"])
	assert.Equal(t, "${ANTHROPIC_API_KEY}", res.EnvVars["CLAUDE_API_KEY"])
	assert.Equal(t, literalGeminiKey, res.EnvVars["GENAI_STUDIO_API_KEY"])
	assert.Equal(t, literalDeepSeekKey1+","+literalDeepSeekKey2, res.EnvVars["DEEPSEEK_API_KEYS"])
	assert.Equal(t, "${AZURE_API_KEY}", res.EnvVars["AZURE_OPENAI_API_KEY"])
	assert.Equal(t, literalMasterKey, res.EnvVars["MASTER_API_KEY"])
	assert.Equal(t, "", res.EnvVars["ACME_LLM_TOKEN"])
	assert.Equal(t, "us-west-2", res.EnvVars["AWS_REGION"])
	assert.NotEmpty(t, res.EnvLines)

	// Verify model aliases.
	assert.Equal(t, "gpt-5.4", res.ModelAliases["smart-gpt"])
	assert.Equal(t, "claude-sonnet-4-6", res.ModelAliases["claude-prod"])
	assert.Equal(t, "gemini-3.8-flash", res.ModelAliases["gemini-fast"])
	assert.Equal(t, "anthropic/claude-sonnet-4-6", res.ModelAliases["or-claude"])
	assert.Equal(t, "meta-llama/Llama-4-Scout-17B-16E-Instruct", res.ModelAliases["together-llama"])
	assert.Equal(t, "gpt54-prod-deployment", res.ModelAliases["azure-gpt"])

	// Verify generated YAML unmarshals cleanly into config.Config.
	cfg := parseGeneratedConfig(t, res.ConfigYAML)
	assert.Equal(t, 8080, cfg.Port)
	assert.False(t, cfg.AllowUnauthenticated)
	assert.True(t, cfg.EnableVirtualKeys)
	assert.True(t, cfg.EnableCache)
	assert.Equal(t, "600s", cfg.CacheTTL)
	assert.Equal(t, "valkey.internal:6379", cfg.ValkeyEndpoint)
	assert.Equal(t, "90s", cfg.RequestTimeout)
	assert.Equal(t, "my-gcp-prod", cfg.GoogleCloudProject)
	assert.Equal(t, "us-west-2", cfg.BedrockRegion)
	assert.Equal(t, "https://acme-openai.openai.azure.com", cfg.AzureBaseUrl)
	assert.Equal(t, "2025-04-01-preview", cfg.AzureApiVersion)
	assert.Equal(t, "gpt54-prod-deployment", cfg.AzureDeployments["azure-gpt"])
	assert.Equal(t, "http://127.0.0.1:11434/v1", cfg.ProviderBaseURLs["ollama"])
	require.NotNil(t, cfg.Routing)
	assert.Equal(t, routing.StrategyLatency, cfg.Routing.Strategy)
	assert.Equal(t, []string{"claude-prod", "gemini-fast"}, cfg.FallbackModels["smart-gpt"])
	assert.Equal(t, []string{"smart-gpt"}, cfg.FallbackModels["claude-prod"])

	// Custom provider wiring in config.yaml.
	acme := cfg.Providers["acme_internal"]
	require.NotNil(t, acme)
	assert.Equal(t, "https://llm.acme.internal/v1", acme.BaseUrl)
	assert.Equal(t, "openai", acme.Protocol)
	assert.Equal(t, "ACME_LLM_TOKEN", acme.ApiKeyEnv)

	// OpenAI RPM/TPM propagation.
	oaiModels := cfg.Providers["openai"].Regions["openai"].Models
	require.Len(t, oaiModels, 1)
	assert.Equal(t, "gpt-5.4", oaiModels[0].Name)
	assert.Equal(t, 5000, oaiModels[0].MaxRequestsPerMinute)
	assert.Equal(t, 25000000, oaiModels[0].MaxTokensPerMinute)

	// Vertex custom location & Bedrock custom region.
	assert.Contains(t, cfg.Providers["vertex"].Regions, "europe-west4")
	assert.Contains(t, cfg.Providers["bedrock"].Regions, "us-west-2")

	// model_aliases present in raw YAML.
	assert.Contains(t, res.ConfigYAML, "model_aliases:")
	assert.Contains(t, res.Summary, "Migrated LiteLLM config")
}

func TestFromLiteLLM_InferredModelsStrategiesAndEdgeCases(t *testing.T) {
	input := `
model_list:
  - model_name: gpt-4o
    litellm_params:
      model: gpt-4o
      api_key: os.getenv/OPENAI_API_KEY
      timeout: "45s"
  - model_name: claude-alias
    litellm_params:
      model: claude-sonnet-4-6
      api_base: https://relay.example.com/v1
  - model_name: gemini-alias
    litellm_params:
      model: gemini-2.5-pro
  - model_name: grok-alias
    litellm_params:
      model: grok-4.7
  - model_name: mistral-alias
    litellm_params:
      model: mistral-large-latest
  - model_name: cohere-alias
    litellm_params:
      model: command-a-03-2025
  - model_name: ds-alias
    litellm_params:
      model: deepseek-chat
  - model_name: custom-unprefixed
    litellm_params:
      model: my-finetune-v1
      api_base: https://inference.internal.corp/v1
  - model_name: unknown-unprefixed
    litellm_params:
      model: mystery-model-9000
  - model_name: custom-prefix-no-base
    litellm_params:
      model: unknown_vendor/v1-model
  - model_name: compat-ai-suffix
    litellm_params:
      model: perplexity_ai/sonar-pro
  - model_name: hf-model
    litellm_params:
      model: huggingface/meta-llama/Llama-4-Scout
      api_base: https://router.huggingface.co/v1
  - model_name: el-model
    litellm_params:
      model: elevenlabs/eleven_multilingual_v2
      api_base: https://api.elevenlabs.io/v1
  - model_name: dg-model
    litellm_params:
      model: deepgram/nova-3
      api_base: https://api.deepgram.com/v1
  - model_name: bfl-model
    litellm_params:
      model: bfl/flux-pro-1.1
      api_base: https://api.bfl.ai/v1
  - model_name: wx-model
    litellm_params:
      model: watsonx/ibm/granite-3-3-8b-instruct
      api_base: https://us-south.ml.cloud.ibm.com
  - model_name: oai-custom-base
    litellm_params:
      model: openai/custom-oai-model
      api_base: https://oai-proxy.corp.local/v1
  - model_name: dup-alias
    litellm_params:
      model: openai/gpt-4o
      rpm: 100
      tpm: 1000
  - model_name: dup-alias
    litellm_params:
      model: openai/gpt-4o-mini
      rpm: 200
      tpm: 2000
  - model_name: skipped-empty
    litellm_params:
      model: ""
  - model_name: vertex-env
    litellm_params:
      model: vertex_ai/gemini-3.8-flash
      vertex_project: os.environ/MY_GCP_PROJECT
      vertex_location: os.environ/MY_GCP_LOC
  - model_name: azure-env
    litellm_params:
      model: azure/dep1
      api_base: os.environ/MY_AZURE_ENDPOINT
      api_version: os.environ/MY_AZURE_VER
  - model_name: bedrock-env
    litellm_params:
      model: bedrock/claude-3-sonnet
      aws_region_name: os.environ/AWS_REGION
  - model_name: bad-refs
    litellm_params:
      model: openai/gpt-5.4-mini
      api_key: os.environ/BAD;KEY
      api_base: os.environ/BAD;BASE

router_settings:
  routing_strategy: unknown-custom-strategy
  timeout: 30.5

general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY

litellm_settings:
  cache: true
  cache_params:
    host: cache.internal
    port: 6380
    password: ignored-password-in-yaml
    ttl: "10m"
  fallbacks:
    - openai/gpt-4o:
        - claude-alias
`

	res, err := FromLiteLLM([]byte(input))
	require.NoError(t, err)

	cfg := parseGeneratedConfig(t, res.ConfigYAML)
	assert.Equal(t, routing.StrategyLatency, cfg.Routing.Strategy)
	assert.Equal(t, "30.5s", cfg.RequestTimeout)
	assert.Equal(t, "cache.internal:6380", cfg.ValkeyEndpoint)
	assert.Equal(t, "10m0s", cfg.CacheTTL)
	assert.Equal(t, "https://router.huggingface.co/v1", cfg.HuggingFaceBaseUrl)
	assert.Equal(t, "https://api.elevenlabs.io/v1", cfg.ElevenLabsBaseUrl)
	assert.Equal(t, "https://api.deepgram.com/v1", cfg.DeepgramBaseUrl)
	assert.Equal(t, "https://api.bfl.ai/v1", cfg.BflBaseUrl)
	assert.Equal(t, "https://us-south.ml.cloud.ibm.com", cfg.WatsonxBaseUrl)
	assert.Equal(t, "${LITELLM_MASTER_KEY}", res.EnvVars["MASTER_API_KEY"])
	assert.Equal(t, "${MY_GCP_PROJECT}", res.EnvVars["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "${MY_GCP_LOC}", res.EnvVars["GOOGLE_CLOUD_LOCATION"])
	assert.Equal(t, "${MY_AZURE_ENDPOINT}", res.EnvVars["AZURE_OPENAI_ENDPOINT"])
	assert.Equal(t, "${MY_AZURE_VER}", res.EnvVars["AZURE_OPENAI_API_VERSION"])
	assert.Equal(t, []string{"claude-alias"}, cfg.FallbackModels["gpt-4o"])
	// Self-alias gpt-4o -> gpt-4o must not be emitted.
	assert.NotContains(t, res.ModelAliases, "gpt-4o")
	// Duplicate alias keeps first target and emits a warning.
	assert.Equal(t, "gpt-4o", res.ModelAliases["dup-alias"])
	// Perplexity matched via _ai suffix stripping.
	assert.Contains(t, res.Providers, "perplexity")
	// Unprefixed custom model derived provider name from URL host.
	assert.Contains(t, res.Providers, "inference_internal_corp")
	// Password never appears in ConfigYAML.
	assert.NotContains(t, res.ConfigYAML, "ignored-password-in-yaml")
}

func TestFromLiteLLM_RoutingStrategies(t *testing.T) {
	cases := []struct {
		in   string
		want routing.RoutingStrategy
	}{
		{"latency-based-routing", routing.StrategyLatency},
		{"cost-based-routing", routing.StrategyCost},
		{"simple-shuffle", routing.StrategyRoundRobin},
		{"least-busy", routing.StrategyLeastConnections},
		{"usage-based-routing-v2", routing.StrategyAdaptive},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			in := "model_list:\n  - model_name: m1\n    litellm_params:\n      model: openai/gpt-5.4\nrouter_settings:\n  routing_strategy: " + tc.in + "\n"
			res, err := FromLiteLLM([]byte(in))
			require.NoError(t, err)
			cfg := parseGeneratedConfig(t, res.ConfigYAML)
			require.NotNil(t, cfg.Routing)
			assert.Equal(t, tc.want, cfg.Routing.Strategy)
		})
	}
}

func TestFromLiteLLM_FailClosedErrors(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		_, err := FromLiteLLM([]byte("   \n\t "))
		require.Error(t, err)
	})

	t.Run("oversized", func(t *testing.T) {
		big := bytes.Repeat([]byte("a"), maxImportConfigBytes+1)
		_, err := FromLiteLLM(big)
		require.Error(t, err)
	})

	t.Run("invalid YAML", func(t *testing.T) {
		_, err := FromLiteLLM([]byte("model_list: [unclosed"))
		require.Error(t, err)
	})

	t.Run("no model_list", func(t *testing.T) {
		_, err := FromLiteLLM([]byte("general_settings:\n  master_key: sk-123\n"))
		require.Error(t, err)
	})

	t.Run("all empty models", func(t *testing.T) {
		_, err := FromLiteLLM([]byte("model_list:\n  - model_name: empty\n    litellm_params:\n      model: \"\"\n"))
		require.Error(t, err)
	})

	t.Run("control char injection in api_key", func(t *testing.T) {
		in := "model_list:\n  - model_name: m1\n    litellm_params:\n      model: openai/gpt-5.4\n      api_key: \"sk-123\\nLD_PRELOAD=/evil.so\"\n"
		_, err := FromLiteLLM([]byte(in))
		require.Error(t, err)
	})

	t.Run("control char injection in master_key", func(t *testing.T) {
		in := "model_list:\n  - model_name: m1\n    litellm_params:\n      model: openai/gpt-5.4\ngeneral_settings:\n  master_key: \"sk-master\\nEVIL=1\"\n"
		_, err := FromLiteLLM([]byte(in))
		require.Error(t, err)
	})

	t.Run("invalid api_base scheme", func(t *testing.T) {
		in := "model_list:\n  - model_name: m1\n    litellm_params:\n      model: openai/gpt-5.4\n      api_base: ftp://bad.example.com/v1\n"
		_, err := FromLiteLLM([]byte(in))
		require.Error(t, err)
	})

	t.Run("embedded credentials in api_base", func(t *testing.T) {
		badURL := strings.Join([]string{"https://", "u", ":", "p", "@proxy.example.com/v1"}, "")
		in := "model_list:\n  - model_name: m1\n    litellm_params:\n      model: custom/m1\n      api_base: " + badURL + "\n"
		_, err := FromLiteLLM([]byte(in))
		require.Error(t, err)
	})

	t.Run("malformed master_key os.environ ref and exact MASTER_API_KEY", func(t *testing.T) {
		in := `
model_list:
  - model_name: m1
    litellm_params:
      model: openai/gpt-5.4
general_settings:
  master_key: os.environ/MASTER_API_KEY
litellm_settings:
  cache: true
  cache_params:
    host: os.environ/REDIS_HOST
`
		res, err := FromLiteLLM([]byte(in))
		require.NoError(t, err)
		assert.Equal(t, "", res.EnvVars["MASTER_API_KEY"])

		in2 := `
model_list:
  - model_name: m1
    litellm_params:
      model: openai/gpt-5.4
general_settings:
  master_key: os.environ/BAD;REF
`
		res2, err := FromLiteLLM([]byte(in2))
		require.NoError(t, err)
		assert.Equal(t, "", res2.EnvVars["MASTER_API_KEY"])
		assert.NotEmpty(t, res2.Warnings)
	})
}

func TestFromCLIProxyAPI_RealWorldMultiAccountAndOAuth(t *testing.T) {
	gwKey1 := "ogem-client-gateway-secret-111"
	gwKey2 := "ogem-client-gateway-secret-222"
	claudeKey1 := "sk-ant-api03-secret-acct-one-111"
	claudeKey2 := "sk-ant-api03-secret-acct-two-222"
	geminiKey1 := "AIzaSyGeminiAccountOneSecret111"
	geminiKey2 := "AIzaSyGeminiAccountTwoSecret222"
	codexKey := "sk-proj-codex-account-secret-111"
	openaiKey := "sk-proj-openai-account-secret-222"
	customKey1 := "sk-custom-gw-secret-key-one-111"
	customKey2 := "sk-custom-gw-secret-key-two-222"

	input := `
host: 127.0.0.1
port: 8317
auth-dir: ~/.cli-proxy-api
api-keys:
  - ` + gwKey1 + `
  - ` + gwKey2 + `

claude-api-key:
  - api-key: ` + claudeKey1 + `
    prefix: team-a
    models:
      - name: claude-sonnet-4-6
        alias: sonnet
      - name: claude-opus-4-8
        alias: opus
  - api-key: ` + claudeKey2 + `
    models:
      - name: claude-sonnet-4-6
        alias: sonnet
      - name: claude-haiku-4-5
        alias: haiku

gemini-api-key:
  - api-key: ` + geminiKey1 + `
    models:
      - name: gemini-3.8-flash
        alias: flash
  - api-key: ` + geminiKey2 + `

codex-api-key:
  - api-key: ` + codexKey + `
    models:
      - name: gpt-5.4
        alias: codex-pro

openai-api-key:
  - api-key: ` + openaiKey + `
    models:
      - name: gpt-5.4-mini

openai-compatibility:
  - name: My-Corp-Gateway
    base-url: https://llm.corp.example.com/v1
    prefix: corp
    api-key-entries:
      - api-key: ` + customKey1 + `
      - api-key: ` + customKey2 + `
    models:
      - name: qwen3-coder-480b
        alias: corp-coder
  - name: local-ollama
    base-url: http://localhost:11434/v1
    models:
      - name: qwen3.8:27b

oauth-model-alias:
  antigravity:
    - name: claude-sonnet-5-5
      alias: ag-sonnet
      fork: true
  codex:
    - name: gpt-6.2-sol
      alias: codex-latest
`

	res, err := FromCLIProxyAPI([]byte(input))
	require.NoError(t, err)
	require.NotNil(t, res)

	// Security invariant: ZERO raw secrets in ConfigYAML, Warnings, or Summary.
	assertSecretsNeverLeaked(t, res,
		gwKey1, gwKey2,
		claudeKey1, claudeKey2,
		geminiKey1, geminiKey2,
		codexKey, openaiKey,
		customKey1, customKey2,
	)
	assert.Contains(t, res.EnvDraft, "chmod 600 .env")

	// Multi-account KeyPool grouping in EnvVars/EnvDraft.
	assert.Equal(t, gwKey1, res.EnvVars["OPEN_GEMINI_API_KEY"])
	assert.Equal(t, claudeKey1+","+claudeKey2, res.EnvVars["CLAUDE_API_KEYS"])
	assert.Equal(t, geminiKey1+","+geminiKey2, res.EnvVars["GENAI_STUDIO_API_KEYS"])
	assert.Equal(t, codexKey+","+openaiKey, res.EnvVars["OPENAI_API_KEYS"])
	assert.Equal(t, customKey1+","+customKey2, res.EnvVars["MY_CORP_GATEWAY_API_KEYS"])

	// Providers sorted and complete.
	assert.Equal(t, []string{"claude", "local_ollama", "my_corp_gateway", "openai", "studio"}, res.Providers)
	assert.Equal(t, 8, res.MigratedModels)

	// Model aliases including prefix aliases & oauth-model-alias.
	assert.Equal(t, "claude-sonnet-4-6", res.ModelAliases["sonnet"])
	assert.Equal(t, "claude-sonnet-4-6", res.ModelAliases["team-a/sonnet"])
	assert.Equal(t, "claude-sonnet-4-6", res.ModelAliases["team-a/claude-sonnet-4-6"])
	assert.Equal(t, "claude-opus-4-8", res.ModelAliases["opus"])
	assert.Equal(t, "claude-haiku-4-5", res.ModelAliases["haiku"])
	assert.Equal(t, "gemini-3.8-flash", res.ModelAliases["flash"])
	assert.Equal(t, "gpt-5.4", res.ModelAliases["codex-pro"])
	assert.Equal(t, "qwen3-coder-480b", res.ModelAliases["corp-coder"])
	assert.Equal(t, "qwen3-coder-480b", res.ModelAliases["corp/corp-coder"])
	assert.Equal(t, "claude-sonnet-5-5", res.ModelAliases["ag-sonnet"])
	assert.Equal(t, "gpt-6.2-sol", res.ModelAliases["codex-latest"])

	// OAuth consumer subscription warning emitted.
	joinedWarnings := strings.Join(res.Warnings, "\n")
	assert.Contains(t, joinedWarnings, "Consumer OAuth subscription credentials")
	assert.Contains(t, joinedWarnings, "KeyPool")
	assert.Contains(t, joinedWarnings, "ADC")

	// Verify generated YAML unmarshals cleanly into config.Config.
	cfg := parseGeneratedConfig(t, res.ConfigYAML)
	assert.Equal(t, 8317, cfg.Port)
	assert.False(t, cfg.AllowUnauthenticated)
	assert.True(t, cfg.EnableVirtualKeys)

	// Custom openai-compatibility provider preserved with base_url + protocol + api_key_env.
	corp := cfg.Providers["my_corp_gateway"]
	require.NotNil(t, corp)
	assert.Equal(t, "https://llm.corp.example.com/v1", corp.BaseUrl)
	assert.Equal(t, "openai", corp.Protocol)
	assert.Equal(t, "MY_CORP_GATEWAY_API_KEYS", corp.ApiKeyEnv)

	// Keyless local openai-compatibility provider has no api_key_env.
	ollama := cfg.Providers["local_ollama"]
	require.NotNil(t, ollama)
	assert.Equal(t, "http://localhost:11434/v1", ollama.BaseUrl)
	assert.Equal(t, "openai", ollama.Protocol)
	assert.Equal(t, "", ollama.ApiKeyEnv)
}

func TestFromCLIProxyAPI_DefaultsCustomURLsAndEdgeCases(t *testing.T) {
	singleClaudeKey := "sk-ant-single-key-12345678"
	singleOpenAIKey := "sk-openai-single-key-12345678"
	singleGWKey := "ogem-single-gw-key-12345678"

	input := `
api-keys:
  - ` + singleGWKey + `
auth-dir: /var/lib/cliproxy/auth
claude-api-key:
  - api-key: ` + singleClaudeKey + `
    base-url: https://claude-relay.internal/v1
  - api-key: ` + singleClaudeKey + `
    base-url: https://other-relay.internal/v1
openai-api-key:
  - api-key: ` + singleOpenAIKey + `
    base-url: https://oai-relay.internal/v1
openai-compatibility:
  - name: deepseek
    api-key-entries:
      - api-key: os.environ/DEEPSEEK_API_KEY
  - name: ""
    base-url: https://anon.internal.net/v1
    models:
      - name: m1
        alias: shared-alias
      - name: m2
        alias: shared-alias
  - name: missing-url-provider
  - name: ""
`
	res, err := FromCLIProxyAPI([]byte(input))
	require.NoError(t, err)
	assertSecretsNeverLeaked(t, res, singleClaudeKey, singleOpenAIKey, singleGWKey)

	cfg := parseGeneratedConfig(t, res.ConfigYAML)
	assert.Equal(t, 8080, cfg.Port)
	assert.Equal(t, singleClaudeKey, res.EnvVars["CLAUDE_API_KEY"])
	assert.Equal(t, singleOpenAIKey, res.EnvVars["OPENAI_API_KEY"])
	assert.Equal(t, singleGWKey, res.EnvVars["OPEN_GEMINI_API_KEY"])
	assert.Equal(t, "", res.EnvVars["DEEPSEEK_API_KEY"])
	// Starter models populated for claude and openai when omitted.
	assert.NotEmpty(t, cfg.Providers["claude"].Regions["claude"].Models)
	assert.NotEmpty(t, cfg.Providers["openai"].Regions["openai"].Models)
	assert.Equal(t, "https://oai-relay.internal/v1", cfg.Providers["openai"].BaseUrl)
	assert.Equal(t, "openai", cfg.Providers["openai"].Protocol)
	// DeepSeek inherited compat preset default URL.
	assert.Equal(t, "https://api.deepseek.com/v1", cfg.Providers["deepseek"].BaseUrl)
	// Conflicting alias keeps first.
	assert.Equal(t, "m1", res.ModelAliases["shared-alias"])
	// auth-dir triggers OAuth warning even without oauth-model-alias.
	assert.Contains(t, strings.Join(res.Warnings, "\n"), "Consumer OAuth subscription credentials")
}

func TestFromCLIProxyAPI_FailClosedErrors(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		_, err := FromCLIProxyAPI([]byte(""))
		require.Error(t, err)
	})

	t.Run("oversized", func(t *testing.T) {
		_, err := FromCLIProxyAPI(bytes.Repeat([]byte("x"), maxImportConfigBytes+1))
		require.Error(t, err)
	})

	t.Run("invalid YAML", func(t *testing.T) {
		_, err := FromCLIProxyAPI([]byte("port: [broken"))
		require.Error(t, err)
	})

	t.Run("invalid port", func(t *testing.T) {
		_, err := FromCLIProxyAPI([]byte("port: 70000\napi-keys: [k1]\n"))
		require.Error(t, err)
		_, err = FromCLIProxyAPI([]byte("port: -1\napi-keys: [k1]\n"))
		require.Error(t, err)
	})

	t.Run("no recognizable sections", func(t *testing.T) {
		_, err := FromCLIProxyAPI([]byte("port: 8080\n"))
		require.Error(t, err)
	})

	t.Run("control char in api-key", func(t *testing.T) {
		_, err := FromCLIProxyAPI([]byte("claude-api-key:\n  - api-key: \"sk-ant\\nEVIL=1\"\n"))
		require.Error(t, err)
	})

	t.Run("invalid base-url", func(t *testing.T) {
		_, err := FromCLIProxyAPI([]byte("openai-compatibility:\n  - name: bad\n    base-url: javascript:alert(1)\n"))
		require.Error(t, err)
	})

	t.Run("oauth-only config with env gateway key", func(t *testing.T) {
		in := `
api-keys:
  - os.environ/MY_GW_TOKEN
oauth-model-alias:
  claude:
    - name: claude-sonnet-5-5
      alias: default-claude
    - name: claude-opus-5-5
      alias: default-claude
`
		res, err := FromCLIProxyAPI([]byte(in))
		require.NoError(t, err)
		assert.Equal(t, "${MY_GW_TOKEN}", res.EnvVars["OPEN_GEMINI_API_KEY"])
		assert.Equal(t, "claude-sonnet-5-5", res.ModelAliases["default-claude"])
		assert.Empty(t, res.Providers)
	})
}

func TestParseClientTargetAndEnum(t *testing.T) {
	cases := []struct {
		input string
		want  ClientTarget
		str   string
	}{
		{"", TargetAll, "all"},
		{"all", TargetAll, "all"},
		{"claude-code", TargetClaudeCode, "claude-code"},
		{"CLAUDE", TargetClaudeCode, "claude-code"},
		{"anthropic", TargetClaudeCode, "claude-code"},
		{"codex", TargetCodex, "codex"},
		{"gemini-cli", TargetGeminiCLI, "gemini-cli"},
		{"gemini", TargetGeminiCLI, "gemini-cli"},
		{"openai", TargetOpenAI, "openai"},
		{"oai", TargetOpenAI, "openai"},
		{"openrouter", TargetOpenRouter, "openrouter"},
		{"or", TargetOpenRouter, "openrouter"},
		{"cursor", TargetCursor, "cursor"},
	}

	for _, tc := range cases {
		got, err := ParseClientTarget(tc.input)
		require.NoError(t, err, "input=%q", tc.input)
		assert.Equal(t, tc.want, got)
		assert.Equal(t, tc.str, got.String())
		assert.True(t, got.Valid())
	}

	_, err := ParseClientTarget("windsurf-invalid")
	require.Error(t, err)

	invalid := ClientTarget(99)
	assert.False(t, invalid.Valid())
	assert.Equal(t, "unknown", invalid.String())
}

func TestGenerateClientEnv_AllTargetsAndShells(t *testing.T) {
	allTargets := []struct {
		target   ClientTarget
		wantVars []string
	}{
		{
			TargetAll,
			[]string{
				"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
				"OPENAI_BASE_URL", "OPENAI_API_KEY",
				"GOOGLE_GEMINI_BASE_URL", "GEMINI_API_KEY",
				"OPENROUTER_BASE_URL", "OPENROUTER_API_KEY",
			},
		},
		{TargetClaudeCode, []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}},
		{TargetCodex, []string{"OPENAI_BASE_URL", "OPENAI_API_KEY"}},
		{TargetGeminiCLI, []string{"GOOGLE_GEMINI_BASE_URL", "GEMINI_API_KEY"}},
		{TargetOpenAI, []string{"OPENAI_BASE_URL", "OPENAI_API_KEY"}},
		{TargetOpenRouter, []string{"OPENROUTER_BASE_URL", "OPENROUTER_API_KEY"}},
		{TargetCursor, []string{"OPENAI_BASE_URL", "OPENAI_API_KEY", "Settings -> Models -> Override OpenAI Base URL"}},
	}

	shells := []struct {
		shell           string
		wantPrefix      string
		wantPlaceholder string
	}{
		{"", "export ", `"${OPEN_GEMINI_API_KEY}"`},
		{"sh", "export ", `"${OPEN_GEMINI_API_KEY}"`},
		{"fish", "set -gx ", `"$OPEN_GEMINI_API_KEY"`},
		{"powershell", "$env:", `"${env:OPEN_GEMINI_API_KEY}"`},
	}

	for _, sc := range shells {
		for _, tc := range allTargets {
			t.Run(tc.target.String()+"_"+sc.shell, func(t *testing.T) {
				out, err := GenerateClientEnv(ClientEnvOptions{
					BaseURL: "http://localhost:8080/v1", // also tests /v1 normalization
					Target:  tc.target,
					Shell:   sc.shell,
				})
				require.NoError(t, err)
				assert.Contains(t, out, sc.wantPrefix)
				assert.Contains(t, out, sc.wantPlaceholder)
				for _, want := range tc.wantVars {
					assert.Contains(t, out, want)
				}
				if tc.target == TargetOpenRouter || tc.target == TargetAll {
					assert.Contains(t, out, "http://localhost:8080/api/v1")
					assert.NotContains(t, out, "/v1/api/v1")
				}
				if tc.target == TargetClaudeCode || tc.target == TargetGeminiCLI || tc.target == TargetAll {
					assert.NotContains(t, out, "/v1/v1")
				}
			})
		}
	}
}

func TestGenerateClientEnv_ShellInjectionSafety(t *testing.T) {
	payload := `sk-evil'; rm -rf /; $(whoami) ` + "`id`" + ` "$HOME" \n`
	psSmartQuotePayload := "sk-evil\u2019; Start-Process calc; 'quoted'"

	// POSIX sh: strictly single-quoted with '\'' escape.
	outSH, err := GenerateClientEnv(ClientEnvOptions{
		BaseURL: "https://proxy.example.com/gw",
		APIKey:  payload,
		Target:  TargetOpenAI,
		Shell:   "sh",
	})
	require.NoError(t, err)
	assert.Contains(t, outSH, `export OPENAI_API_KEY='sk-evil'\''; rm -rf /; $(whoami) `+"`id`"+` "$HOME" \n'`)
	assert.Contains(t, outSH, `export OPENAI_BASE_URL='https://proxy.example.com/gw/v1'`)

	// Fish: backslashes and single quotes escaped inside single quotes.
	outFish, err := GenerateClientEnv(ClientEnvOptions{
		BaseURL: "https://proxy.example.com",
		APIKey:  payload,
		Target:  TargetClaudeCode,
		Shell:   "fish",
	})
	require.NoError(t, err)
	assert.Contains(t, outFish, `set -gx ANTHROPIC_API_KEY 'sk-evil\'; rm -rf /; $(whoami) `+"`id`"+` "$HOME" \\n'`)

	// PowerShell: ASCII single quotes AND Unicode smart quotes doubled.
	outPS, err := GenerateClientEnv(ClientEnvOptions{
		BaseURL: "https://proxy.example.com",
		APIKey:  psSmartQuotePayload,
		Target:  TargetGeminiCLI,
		Shell:   "powershell",
	})
	require.NoError(t, err)
	assert.Contains(t, outPS, "$env:GEMINI_API_KEY = 'sk-evil\u2019\u2019; Start-Process calc; ''quoted'''")

	// Control characters & invalid inputs fail closed.
	newlineInput := "sk-good\nrm -rf /"
	_, err = GenerateClientEnv(ClientEnvOptions{APIKey: newlineInput, Target: TargetOpenAI})
	require.Error(t, err)
	_, err = GenerateClientEnv(ClientEnvOptions{BaseURL: "http://localhost:8080\nrm -rf /", Target: TargetOpenAI})
	require.Error(t, err)
	_, err = GenerateClientEnv(ClientEnvOptions{BaseURL: "javascript:alert(1)", Target: TargetOpenAI})
	require.Error(t, err)
	_, err = GenerateClientEnv(ClientEnvOptions{Target: ClientTarget(42)})
	require.Error(t, err)
	_, err = GenerateClientEnv(ClientEnvOptions{Target: TargetAll, Shell: "cmd"})
	require.Error(t, err)
}

func TestClientEnvVars_AllTargetsKeysAndValidation(t *testing.T) {
	toMap := func(t *testing.T, vars []EnvVar) map[string]string {
		t.Helper()
		m := make(map[string]string, len(vars))
		for _, v := range vars {
			_, dup := m[v.Name]
			assert.False(t, dup, "duplicate env var %q", v.Name)
			m[v.Name] = v.Value
		}
		return m
	}

	rawKey := `sk-raw'; $(whoami) "quoted"`

	cases := []struct {
		target   ClientTarget
		wantURLs map[string]string
		wantKeys []string
	}{
		{
			target: TargetAll,
			wantURLs: map[string]string{
				"OGEM_BASE_URL":          "https://proxy.example.com/gw",
				"ANTHROPIC_BASE_URL":     "https://proxy.example.com/gw",
				"OPENAI_BASE_URL":        "https://proxy.example.com/gw/v1",
				"GOOGLE_GEMINI_BASE_URL": "https://proxy.example.com/gw",
				"OPENROUTER_BASE_URL":    "https://proxy.example.com/gw/api/v1",
			},
			wantKeys: []string{
				"OGEM_API_KEY",
				"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
				"OPENAI_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY",
			},
		},
		{
			target: TargetClaudeCode,
			wantURLs: map[string]string{
				"OGEM_BASE_URL":      "https://proxy.example.com/gw",
				"ANTHROPIC_BASE_URL": "https://proxy.example.com/gw",
			},
			wantKeys: []string{"OGEM_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"},
		},
		{
			target: TargetCodex,
			wantURLs: map[string]string{
				"OGEM_BASE_URL":   "https://proxy.example.com/gw",
				"OPENAI_BASE_URL": "https://proxy.example.com/gw/v1",
			},
			wantKeys: []string{"OGEM_API_KEY", "OPENAI_API_KEY"},
		},
		{
			target: TargetGeminiCLI,
			wantURLs: map[string]string{
				"OGEM_BASE_URL":          "https://proxy.example.com/gw",
				"GOOGLE_GEMINI_BASE_URL": "https://proxy.example.com/gw",
			},
			wantKeys: []string{"OGEM_API_KEY", "GEMINI_API_KEY"},
		},
		{
			target: TargetOpenAI,
			wantURLs: map[string]string{
				"OGEM_BASE_URL":   "https://proxy.example.com/gw",
				"OPENAI_BASE_URL": "https://proxy.example.com/gw/v1",
			},
			wantKeys: []string{"OGEM_API_KEY", "OPENAI_API_KEY"},
		},
		{
			target: TargetOpenRouter,
			wantURLs: map[string]string{
				"OGEM_BASE_URL":       "https://proxy.example.com/gw",
				"OPENROUTER_BASE_URL": "https://proxy.example.com/gw/api/v1",
			},
			wantKeys: []string{"OGEM_API_KEY", "OPENROUTER_API_KEY"},
		},
		{
			target: TargetCursor,
			wantURLs: map[string]string{
				"OGEM_BASE_URL":   "https://proxy.example.com/gw",
				"OPENAI_BASE_URL": "https://proxy.example.com/gw/v1",
			},
			wantKeys: []string{"OGEM_API_KEY", "OPENAI_API_KEY"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.target.String()+"_with_key", func(t *testing.T) {
			vars, err := ClientEnvVars(ClientEnvOptions{
				BaseURL: "https://proxy.example.com/gw/v1/",
				APIKey:  rawKey,
				Target:  tc.target,
			})
			require.NoError(t, err)

			got := toMap(t, vars)
			assert.Len(t, got, len(tc.wantURLs)+len(tc.wantKeys))
			for k, wantVal := range tc.wantURLs {
				assert.Equal(t, wantVal, got[k], "url var %s", k)
			}
			for _, k := range tc.wantKeys {
				assert.Equal(t, rawKey, got[k], "key var %s must carry raw unquoted key", k)
			}
		})

		t.Run(tc.target.String()+"_empty_key_omits_keys", func(t *testing.T) {
			vars, err := ClientEnvVars(ClientEnvOptions{
				BaseURL: "https://proxy.example.com/gw/api/v1",
				APIKey:  "",
				Target:  tc.target,
			})
			require.NoError(t, err)

			got := toMap(t, vars)
			assert.Len(t, got, len(tc.wantURLs))
			for k, wantVal := range tc.wantURLs {
				assert.Equal(t, wantVal, got[k], "url var %s", k)
			}
			for _, k := range tc.wantKeys {
				_, exists := got[k]
				assert.False(t, exists, "key var %s must be omitted when APIKey is empty", k)
			}
			for _, v := range vars {
				assert.NotContains(t, v.Value, "OPEN_GEMINI_API_KEY", "must never inject literal placeholder into Cmd.Env")
			}
		})
	}

	t.Run("default base URL and fail-closed validation", func(t *testing.T) {
		testVal := "unit-test-token-value"
		vars, err := ClientEnvVars(ClientEnvOptions{
			APIKey: testVal,
			Target: TargetOpenAI,
		})
		require.NoError(t, err)
		got := toMap(t, vars)
		assert.Equal(t, "http://localhost:8080", got["OGEM_BASE_URL"])
		assert.Equal(t, "http://localhost:8080/v1", got["OPENAI_BASE_URL"])
		assert.Equal(t, testVal, got["OGEM_API_KEY"])
		assert.Equal(t, testVal, got["OPENAI_API_KEY"])

		_, err = ClientEnvVars(ClientEnvOptions{Target: ClientTarget(99)})
		require.Error(t, err)

		_, err = ClientEnvVars(ClientEnvOptions{BaseURL: "javascript:alert(1)", Target: TargetOpenAI})
		require.Error(t, err)

		urlWithUserinfo := "http://" + "alice" + ":" + "bob" + "@localhost:8080"
		_, err = ClientEnvVars(ClientEnvOptions{BaseURL: urlWithUserinfo, Target: TargetOpenAI})
		require.Error(t, err)

		_, err = ClientEnvVars(ClientEnvOptions{BaseURL: "http://localhost:8080\nEVIL=1", Target: TargetOpenAI})
		require.Error(t, err)

		badLF := testVal + "\nEVIL=1"
		_, err = ClientEnvVars(ClientEnvOptions{APIKey: badLF, Target: TargetOpenAI})
		require.Error(t, err)

		badCR := testVal + "\rEVIL=1"
		_, err = ClientEnvVars(ClientEnvOptions{APIKey: badCR, Target: TargetOpenAI})
		require.Error(t, err)

		badNUL := testVal + "\x00EVIL=1"
		_, err = ClientEnvVars(ClientEnvOptions{APIKey: badNUL, Target: TargetOpenAI})
		require.Error(t, err)
	})
}

func TestGenerateSecretToken(t *testing.T) {
	tokDefault, err := GenerateSecretToken("")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(tokDefault, "ogem_"))
	hexPart := strings.TrimPrefix(tokDefault, "ogem_")
	assert.Len(t, hexPart, 64)
	_, err = hex.DecodeString(hexPart)
	require.NoError(t, err)

	tokAutoUnderscore, err := GenerateSecretToken("ogem")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(tokAutoUnderscore, "ogem_"))
	assert.Len(t, tokAutoUnderscore, len("ogem_")+64)
	assert.NotEqual(t, tokDefault, tokAutoUnderscore)

	tokHyphen, err := GenerateSecretToken("sk-ogem-")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(tokHyphen, "sk-ogem-"))
	assert.Len(t, tokHyphen, len("sk-ogem-")+64)

	_, err = GenerateSecretToken("bad prefix!")
	require.Error(t, err)
}

func TestGenerateStarterFiles(t *testing.T) {
	t.Run("default providers and auto-generated secrets", func(t *testing.T) {
		cfgYAML, envFile, err := GenerateStarterFiles(nil, 0, "", "")
		require.NoError(t, err)

		cfg := parseGeneratedConfig(t, cfgYAML)
		assert.Equal(t, 8080, cfg.Port)
		assert.False(t, cfg.AllowUnauthenticated)
		assert.True(t, cfg.EnableVirtualKeys)
		assert.True(t, cfg.EnableMetrics)
		assert.Contains(t, cfg.Providers, "openai")
		assert.Contains(t, cfg.Providers, "claude")
		assert.Contains(t, cfg.Providers, "studio")
		assert.NotEmpty(t, cfg.FallbackModels)

		assert.Contains(t, envFile, "chmod 600 .env")
		assert.Contains(t, envFile, "OPEN_GEMINI_API_KEY=ogem_")
		assert.Contains(t, envFile, "MASTER_API_KEY=ogem_master_")
		assert.Contains(t, envFile, "OPENAI_API_KEY=")
		assert.Contains(t, envFile, "CLAUDE_API_KEY=")
		assert.Contains(t, envFile, "GENAI_STUDIO_API_KEY=")
		assert.NotContains(t, cfgYAML, "ogem_master_")
	})

	t.Run("explicit providers, aliases, presets, and secret isolation", func(t *testing.T) {
		clientKey := "ogem_explicit_client_secret_987654"
		masterKey := "ogem_explicit_master_secret_654321"
		providers := []string{
			"anthropic", "gemini", "vertex", "vclaude", "modelgarden",
			"bedrock", "azure", "watsonx", "mistral", "xai", "groq",
			"cohere", "openrouter", "huggingface", "elevenlabs",
			"deepgram", "bfl", "deepseek", "ollama",
		}
		cfgYAML, envFile, err := GenerateStarterFiles(providers, 9090, clientKey, masterKey)
		require.NoError(t, err)

		assert.NotContains(t, cfgYAML, clientKey)
		assert.NotContains(t, cfgYAML, masterKey)
		assert.Contains(t, envFile, "PORT=9090")
		assert.Contains(t, envFile, "OPEN_GEMINI_API_KEY="+clientKey)
		assert.Contains(t, envFile, "MASTER_API_KEY="+masterKey)
		assert.Contains(t, envFile, "DEEPSEEK_API_KEY=")
		assert.Contains(t, envFile, "OLLAMA_BASE_URL=http://localhost:11434/v1")
		assert.Contains(t, envFile, "GOOGLE_CLOUD_PROJECT=")
		assert.Contains(t, envFile, "AWS_REGION=us-east-1")
		assert.Contains(t, envFile, "AZURE_OPENAI_ENDPOINT=")
		assert.Contains(t, envFile, "WATSONX_PROJECT_ID=")

		cfg := parseGeneratedConfig(t, cfgYAML)
		assert.Equal(t, 9090, cfg.Port)
		assert.Equal(t, "us-east-1", cfg.BedrockRegion)
		assert.Equal(t, "global", cfg.ModelGardenRegion)
		assert.Equal(t, defaultAzureAPIVersion, cfg.AzureApiVersion)
		// "vclaude" aliases cleanly into unified "vertex", deduplicating alongside "vertex".
		assert.Len(t, cfg.Providers, len(providers)-1)
		assert.Contains(t, cfg.Providers, "vertex")
		assert.NotContains(t, cfg.Providers, "vclaude")

		// Legacy "vclaude" alone is still accepted and canonicalizes cleanly to "vertex" with Gemini + Claude models.
		vclaudeYAML, vclaudeEnv, err := GenerateStarterFiles([]string{"vclaude"}, 8080, clientKey, masterKey)
		require.NoError(t, err)
		assert.Contains(t, vclaudeEnv, "GOOGLE_CLOUD_PROJECT=")
		vclaudeCfg := parseGeneratedConfig(t, vclaudeYAML)
		assert.Contains(t, vclaudeCfg.Providers, "vertex")
		assert.NotContains(t, vclaudeCfg.Providers, "vclaude")
		assert.True(t, isKnownProvider("vclaude"))
		assert.Equal(t, lookupProviderEnvSpec("vertex"), lookupProviderEnvSpec("vclaude"))

		// LiteLLM vclaude/<model> entries also migrate cleanly to unified vertex.
		ltRes, err := FromLiteLLM([]byte("model_list:\n  - model_name: vc-sonnet\n    litellm_params:\n      model: vclaude/claude-sonnet-5-5\n      vertex_project: my-gcp-proj\n      vertex_location: us-east5\n"))
		require.NoError(t, err)
		ltCfg := parseGeneratedConfig(t, ltRes.ConfigYAML)
		assert.Contains(t, ltCfg.Providers, "vertex")
		assert.NotContains(t, ltCfg.Providers, "vclaude")
		assert.Contains(t, ltCfg.Providers["vertex"].Regions, "us-east5")
	})

	t.Run("fail-closed validation", func(t *testing.T) {
		_, _, err := GenerateStarterFiles([]string{"openai"}, -1, "", "")
		require.Error(t, err)
		_, _, err = GenerateStarterFiles([]string{"openai"}, 65536, "", "")
		require.Error(t, err)
		_, _, err = GenerateStarterFiles([]string{"totally_nonexistent_provider"}, 8080, "", "")
		require.Error(t, err)
		_, _, err = GenerateStarterFiles([]string{"openai"}, 8080, "bad\nkey", "")
		require.Error(t, err)
		_, _, err = GenerateStarterFiles([]string{"openai"}, 8080, "", "bad\rkey")
		require.Error(t, err)
	})
}

func TestHelpersAndLeakGuard(t *testing.T) {
	assert.Equal(t, "P_123_AI", sanitizeEnvPrefix("123-ai"))
	assert.Equal(t, "", sanitizeEnvPrefix("!!!"))
	assert.Equal(t, "CUSTOM_PROVIDER_API_KEY", lookupProviderEnvSpec("!!!").SingleEnv)
	assert.False(t, isValidEnvVarName(""))
	assert.False(t, isValidEnvVarName("1LEADING_DIGIT"))
	assert.False(t, isValidEnvVarName("BAD-NAME"))
	assert.True(t, isValidEnvVarName("GOOD_NAME_1"))

	assert.Equal(t, "KEY='val with # and $var'", formatEnvLine("KEY", "val with # and $var"))
	assert.Equal(t, "KEY=${OTHER_VAR}", formatEnvLine("KEY", "${OTHER_VAR}"))
	assert.Equal(t, "KEY=", formatEnvLine("KEY", ""))
	assert.Empty(t, cloneStringMap(nil))
	assert.Nil(t, starterModelsForProvider("nonexistent"))

	// parseDurationSeconds across types.
	d, ok := parseDurationSeconds(int64(30))
	assert.True(t, ok)
	assert.Equal(t, "30s", d)
	d, ok = parseDurationSeconds("15")
	assert.True(t, ok)
	assert.Equal(t, "15s", d)
	_, ok = parseDurationSeconds("")
	assert.False(t, ok)
	_, ok = parseDurationSeconds("not-a-duration")
	assert.False(t, ok)
	_, ok = parseDurationSeconds(-5)
	assert.False(t, ok)

	// Model deduplication & OtherNames merge.
	reg := newProviderModelRegistry()
	assert.True(t, reg.addModel("openai", "openai", &generatedModel{Name: "gpt-5.4", RPM: 100, TPM: 1000}))
	assert.False(t, reg.addModel("openai", "openai", &generatedModel{Name: "gpt-5.4", RPM: 500, TPM: 5000, OtherNames: []string{"gpt-5.4-alias", "gpt-5.4"}}))
	m := reg.providers["openai"].Regions["openai"].Models[0]
	assert.Equal(t, 500, m.RPM)
	assert.Equal(t, 5000, m.TPM)
	assert.Equal(t, []string{"gpt-5.4-alias"}, m.OtherNames)

	// URL helper fallbacks.
	assert.Equal(t, "custom_openai", deriveProviderNameFromURL("://bad-url"))
	_, err := validateHTTPURL("://bad-url")
	require.Error(t, err)

	// normalizeStarterProviders with whitespace-only slice defaults cleanly.
	defaults, err := normalizeStarterProviders([]string{" ", ""})
	require.NoError(t, err)
	assert.Equal(t, []string{"claude", "openai", "studio"}, defaults)

	secret := "sk-super-secret-leak-check-123"
	require.Error(t, verifyNoSecretLeak(&MigrationResult{ConfigYAML: "x: " + secret}, []string{secret}))
	require.Error(t, verifyNoSecretLeak(&MigrationResult{Summary: "leaked " + secret}, []string{secret}))
	require.Error(t, verifyNoSecretLeak(&MigrationResult{Warnings: []string{"warn " + secret}}, []string{secret}))
	require.NoError(t, verifyNoSecretLeak(&MigrationResult{ConfigYAML: "clean"}, []string{secret, "short"}))
}

func TestEdgeCaseValidationBranches(t *testing.T) {
	// LiteLLM control char rejections & subtle env/cache branches.
	_, err := FromLiteLLM([]byte("model_list:\n  - model_name: \"bad\\nname\"\n    litellm_params:\n      model: openai/gpt-5.4\n"))
	require.Error(t, err)
	_, err = FromLiteLLM([]byte("model_list:\n  - model_name: ok\n    litellm_params:\n      model: \"openai/gpt\\n5.4\"\n"))
	require.Error(t, err)
	_, err = FromLiteLLM([]byte("model_list:\n  - model_name: ok\n    litellm_params:\n      model: bedrock/claude\n      aws_region_name: \"us-east-1\\nEVIL=1\"\n"))
	require.Error(t, err)
	_, err = FromLiteLLM([]byte("model_list:\n  - model_name: ok\n    litellm_params:\n      model: vertex_ai/gemini\n      vertex_project: \"proj\\nEVIL=1\"\n"))
	require.Error(t, err)
	_, err = FromLiteLLM([]byte("model_list:\n  - model_name: ok\n    litellm_params:\n      model: vertex_ai/gemini\n      vertex_location: \"us-central1\\nEVIL=1\"\n"))
	require.Error(t, err)
	_, err = FromLiteLLM([]byte("model_list:\n  - model_name: ok\n    litellm_params:\n      model: azure/dep\n      api_version: \"2025\\nEVIL=1\"\n"))
	require.Error(t, err)
	_, err = FromLiteLLM([]byte("model_list:\n  - model_name: ok\n    litellm_params:\n      model: openai/gpt-5.4\nlitellm_settings:\n  cache: true\n  cache_params:\n    host: \"redis\\nEVIL=1\"\n"))
	require.Error(t, err)

	// LiteLLM malformed region/project ref, exact AZURE env refs, self-only fallbacks, host:port & user:pass@host cache.
	in := `
model_list:
  - model_name: v1
    litellm_params:
      model: vertex_ai/gemini-4-carbon
      vertex_project: os.environ/BAD;PROJ
  - model_name: az1
    litellm_params:
      model: azure/dep1
      api_base: os.environ/AZURE_OPENAI_ENDPOINT
      api_version: os.environ/AZURE_OPENAI_API_VERSION
router_settings:
  fallbacks:
    - v1:
        - v1
        - ""
    - "":
        - v1
litellm_settings:
  cache: true
  cache_params:
    host: user:secret99@valkey.local:6379
`
	res, err := FromLiteLLM([]byte(in))
	require.NoError(t, err)
	assert.NotContains(t, res.ConfigYAML, "secret99")
	assert.Equal(t, "", res.EnvVars["AZURE_OPENAI_ENDPOINT"])
	assert.Equal(t, "", res.EnvVars["AZURE_OPENAI_API_VERSION"])
	cfg := parseGeneratedConfig(t, res.ConfigYAML)
	assert.Equal(t, "valkey.local:6379", cfg.ValkeyEndpoint)
	assert.Empty(t, cfg.FallbackModels)

	// LiteLLM cache host with explicit host:port and unparseable URL branch.
	resHostPort, err := FromLiteLLM([]byte("model_list:\n  - model_name: m\n    litellm_params:\n      model: openai/gpt-5.4\nlitellm_settings:\n  cache: true\n  cache_params:\n    host: valkey.local:6380\n"))
	require.NoError(t, err)
	assert.Equal(t, "valkey.local:6380", parseGeneratedConfig(t, resHostPort.ConfigYAML).ValkeyEndpoint)

	resBadCache, err := FromLiteLLM([]byte("model_list:\n  - model_name: m\n    litellm_params:\n      model: openai/gpt-5.4\nlitellm_settings:\n  cache: true\n  cache_params:\n    host: \"http://[::1\"\n"))
	require.NoError(t, err)
	assert.Equal(t, "", parseGeneratedConfig(t, resBadCache.ConfigYAML).ValkeyEndpoint)

	// CLIProxyAPI edge & error branches.
	_, err = FromCLIProxyAPI([]byte("host: \"127.0.0.1\\nbad\"\napi-keys: [k1]\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("api-keys:\n  - \"k1\\nbad\"\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("claude-api-key:\n  - api-key: k1\n    base-url: ftp://bad\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("claude-api-key:\n  - api-key: k1\n    prefix: \"p\\nbad\"\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("claude-api-key:\n  - api-key: k1\n    models:\n      - name: \"m\\nbad\"\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("claude-api-key:\n  - api-key: k1\n    models:\n      - name: m1\n        alias: \"a\\nbad\"\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("openai-compatibility:\n  - name: \"bad\\nname\"\n    base-url: https://ok.example.com/v1\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("openai-compatibility:\n  - name: ok\n    base-url: https://ok.example.com/v1\n    prefix: \"p\\nbad\"\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("openai-compatibility:\n  - name: ok\n    base-url: https://ok.example.com/v1\n    api-key-entries:\n      - api-key: \"k\\nbad\"\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("openai-compatibility:\n  - name: ok\n    base-url: https://ok.example.com/v1\n    models:\n      - name: \"m\\nbad\"\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("oauth-model-alias:\n  claude:\n    - name: \"m\\nbad\"\n      alias: a1\n"))
	require.Error(t, err)
	_, err = FromCLIProxyAPI([]byte("oauth-model-alias:\n  claude:\n    - name: m1\n      alias: \"a\\nbad\"\n"))
	require.Error(t, err)

	// CLIProxyAPI malformed env key, empty entries, exact OPEN_GEMINI_API_KEY env ref, empty/self oauth alias.
	resCLI, err := FromCLIProxyAPI([]byte(`
api-keys:
  - ""
  - os.environ/OPEN_GEMINI_API_KEY
claude-api-key:
  - api-key: ""
  - api-key: os.environ/BAD;KEY
    models:
      - name: ""
      - name: claude-sonnet-4-6
oauth-model-alias:
  claude:
    - name: same
      alias: same
    - name: ""
      alias: skipped
`))
	require.NoError(t, err)
	assert.Equal(t, "", resCLI.EnvVars["OPEN_GEMINI_API_KEY"])
	assert.Empty(t, resCLI.ModelAliases)
}
