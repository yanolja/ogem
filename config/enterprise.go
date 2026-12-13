package config

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/yanolja/ogem/a2a"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/passthrough"
	"github.com/yanolja/ogem/secrets"
	"github.com/yanolja/ogem/utils/env"
)

// A2AConfig configures the Agent-to-Agent (A2A) protocol proxy and agent registry.
type A2AConfig struct {
	Enabled              bool        `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	BaseURL              string      `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	AllowPrivateNetworks bool        `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	Agents               []a2a.Agent `yaml:"agents,omitempty" json:"agents,omitempty"`
}

// GuardrailPolicyConfig declares a static scoped guardrail policy in YAML config.
type GuardrailPolicyConfig struct {
	Name        string         `yaml:"name" json:"name"`
	Kind        string         `yaml:"kind" json:"kind"`
	Mode        string         `yaml:"mode,omitempty" json:"mode,omitempty"`
	Config      map[string]any `yaml:"config,omitempty" json:"config,omitempty"`
	ScopeOrgID  string         `yaml:"scope_org_id,omitempty" json:"scope_org_id,omitempty"`
	ScopeTeamID string         `yaml:"scope_team_id,omitempty" json:"scope_team_id,omitempty"`
	ScopeKeyID  string         `yaml:"scope_key_id,omitempty" json:"scope_key_id,omitempty"`
	Enabled     bool           `yaml:"enabled" json:"enabled"`
}

// CloudPassthroughConfig configures native cloud SDK passthrough handlers
// (/bedrock/*, /vertex_ai/*, /vertex_ai/live, /v1beta/live).
type CloudPassthroughConfig struct {
	Bedrock *passthrough.BedrockPassthroughConfig `yaml:"bedrock,omitempty" json:"bedrock,omitempty"`
	Vertex  *passthrough.VertexPassthroughConfig  `yaml:"vertex,omitempty" json:"vertex,omitempty"`
	LiveWS  *passthrough.LiveWSConfig             `yaml:"live_ws,omitempty" json:"live_ws,omitempty"`
}

func applyEnterpriseFeatureEnvOverrides(cfg *Config) {
	if cfg == nil {
		return
	}
	applySCIMEnvOverrides(cfg)
	applySAMLEnvOverrides(cfg)
	applySecretManagerEnvOverrides(cfg)
}

func applySCIMEnvOverrides(cfg *Config) {
	enabledRaw := strings.TrimSpace(os.Getenv("OGEM_SCIM_ENABLED"))
	tokenRaw := strings.TrimSpace(os.Getenv("OGEM_SCIM_TOKEN"))
	defaultOrg := strings.TrimSpace(os.Getenv("OGEM_SCIM_DEFAULT_ORG_ID"))
	allowedDomains := strings.TrimSpace(os.Getenv("OGEM_SCIM_ALLOWED_DOMAINS"))

	hasAny := enabledRaw != "" || tokenRaw != "" || defaultOrg != "" || allowedDomains != ""
	if cfg.SCIM == nil {
		if !hasAny {
			return
		}
		cfg.SCIM = &auth.SCIMConfig{}
	}

	if tokenRaw != "" {
		tokens := splitTrimmedCSV(tokenRaw)
		if len(tokens) > 0 {
			cfg.SCIM.StaticTokens = dedupeNonEmptyKeys(append(cfg.SCIM.StaticTokens, tokens...))
		}
	}
	if defaultOrg != "" {
		cfg.SCIM.DefaultOrgID = defaultOrg
	}
	if allowedDomains != "" {
		cfg.SCIM.AllowedDomains = splitTrimmedCSV(allowedDomains)
	}
	if enabledRaw != "" {
		cfg.SCIM.Enabled = env.OptionalBoolVariable("OGEM_SCIM_ENABLED", cfg.SCIM.Enabled)
	} else if !cfg.SCIM.Enabled && tokenRaw != "" {
		cfg.SCIM.Enabled = true
	}
}

func applySAMLEnvOverrides(cfg *Config) {
	enabledRaw := strings.TrimSpace(os.Getenv("OGEM_SAML_ENABLED"))
	providerName := strings.TrimSpace(os.Getenv("OGEM_SAML_PROVIDER_NAME"))
	entityID := strings.TrimSpace(os.Getenv("OGEM_SAML_ENTITY_ID"))
	acsURL := strings.TrimSpace(os.Getenv("OGEM_SAML_ACS_URL"))
	idpSSOURL := strings.TrimSpace(os.Getenv("OGEM_SAML_IDP_SSO_URL"))
	idpEntityID := strings.TrimSpace(os.Getenv("OGEM_SAML_IDP_ENTITY_ID"))
	idpCertPEM := strings.TrimSpace(os.Getenv("OGEM_SAML_IDP_CERT_PEM"))
	allowedDomains := strings.TrimSpace(os.Getenv("OGEM_SAML_ALLOWED_DOMAINS"))
	allowedOrgs := strings.TrimSpace(os.Getenv("OGEM_SAML_ALLOWED_ORGS"))
	adminEmails := strings.TrimSpace(os.Getenv("OGEM_SAML_ADMIN_EMAILS"))
	sessionSecret := firstNonEmptyEnv("", "OGEM_SAML_SESSION_SECRET", "OGEM_SESSION_SECRET")

	hasAny := enabledRaw != "" || providerName != "" || entityID != "" || acsURL != "" ||
		idpSSOURL != "" || idpEntityID != "" || idpCertPEM != "" ||
		allowedDomains != "" || allowedOrgs != "" || adminEmails != ""

	if cfg.SAML == nil {
		if !hasAny {
			return
		}
		cfg.SAML = &auth.SAMLConfig{}
	}

	if providerName != "" {
		cfg.SAML.ProviderName = providerName
	}
	if entityID != "" {
		cfg.SAML.EntityID = entityID
	}
	if acsURL != "" {
		cfg.SAML.ACSURL = acsURL
	}
	if idpSSOURL != "" {
		cfg.SAML.IdPSSOURL = idpSSOURL
	}
	if idpEntityID != "" {
		cfg.SAML.IdPEntityID = idpEntityID
	}
	if idpCertPEM != "" {
		// Support escaped newlines in single-line environment variables.
		cfg.SAML.IdPCertPEM = strings.ReplaceAll(idpCertPEM, `\n`, "\n")
	}
	if allowedDomains != "" {
		cfg.SAML.AllowedDomains = splitTrimmedCSV(allowedDomains)
	}
	if allowedOrgs != "" {
		cfg.SAML.AllowedOrgs = splitTrimmedCSV(allowedOrgs)
	}
	if adminEmails != "" {
		cfg.SAML.AdminEmails = splitTrimmedCSV(adminEmails)
	}
	if sessionSecret != "" && strings.TrimSpace(cfg.SAML.SessionSecret) == "" {
		cfg.SAML.SessionSecret = sessionSecret
	}
	if enabledRaw != "" {
		cfg.SAML.Enabled = env.OptionalBoolVariable("OGEM_SAML_ENABLED", cfg.SAML.Enabled)
	} else if !cfg.SAML.Enabled &&
		strings.TrimSpace(cfg.SAML.EntityID) != "" &&
		strings.TrimSpace(cfg.SAML.ACSURL) != "" &&
		strings.TrimSpace(cfg.SAML.IdPSSOURL) != "" &&
		strings.TrimSpace(cfg.SAML.IdPCertPEM) != "" {
		cfg.SAML.Enabled = true
	}
}

func applySecretManagerEnvOverrides(cfg *Config) {
	provider := strings.TrimSpace(os.Getenv("OGEM_SECRET_MANAGER_PROVIDER"))
	prefix := strings.TrimSpace(os.Getenv("OGEM_SECRET_MANAGER_PREFIX"))
	storeVKRaw := strings.TrimSpace(os.Getenv("OGEM_SECRET_MANAGER_STORE_VIRTUAL_KEYS"))
	readOnlyRaw := strings.TrimSpace(os.Getenv("OGEM_SECRET_MANAGER_READ_ONLY"))
	cacheTTLRaw := strings.TrimSpace(os.Getenv("OGEM_SECRET_MANAGER_CACHE_TTL"))

	vaultAddr := strings.TrimSpace(os.Getenv("VAULT_ADDR"))
	vaultToken := strings.TrimSpace(os.Getenv("VAULT_TOKEN"))
	vaultMount := strings.TrimSpace(os.Getenv("VAULT_KV_MOUNT"))
	gcpProject := firstNonEmptyEnv("", "GCP_SECRET_PROJECT")
	azureVaultURL := strings.TrimSpace(os.Getenv("AZURE_KEY_VAULT_URL"))
	conjurURL := firstNonEmptyEnv("", "CONJUR_URL", "CONJUR_APPLIANCE_URL")
	conjurAccount := strings.TrimSpace(os.Getenv("CONJUR_ACCOUNT"))
	conjurLogin := strings.TrimSpace(os.Getenv("CONJUR_LOGIN"))
	conjurAPIKey := strings.TrimSpace(os.Getenv("CONJUR_API_KEY"))

	hasPrimary := provider != "" || prefix != "" || storeVKRaw != "" || readOnlyRaw != "" || cacheTTLRaw != ""
	if cfg.SecretManager == nil {
		if !hasPrimary {
			return
		}
		cfg.SecretManager = &secrets.Config{}
	}

	if provider != "" {
		cfg.SecretManager.Provider = provider
	}
	if prefix != "" {
		cfg.SecretManager.Prefix = prefix
		if strings.TrimSpace(cfg.SecretManager.KeyPrefix) == "" {
			cfg.SecretManager.KeyPrefix = prefix
		}
	}
	if storeVKRaw != "" {
		cfg.SecretManager.StoreVirtualKeys = env.OptionalBoolVariable("OGEM_SECRET_MANAGER_STORE_VIRTUAL_KEYS", cfg.SecretManager.StoreVirtualKeys)
	}
	if readOnlyRaw != "" {
		cfg.SecretManager.ReadOnly = env.OptionalBoolVariable("OGEM_SECRET_MANAGER_READ_ONLY", cfg.SecretManager.ReadOnly)
	}
	if cacheTTLRaw != "" {
		if d, err := time.ParseDuration(cacheTTLRaw); err == nil && d >= 0 {
			cfg.SecretManager.CacheTTL = d
		}
	}

	// Provider-specific environment fallbacks (only applied when cfg.SecretManager is configured).
	if vaultAddr != "" && strings.TrimSpace(cfg.SecretManager.Vault.Address) == "" {
		cfg.SecretManager.Vault.Address = vaultAddr
	}
	if vaultToken != "" && strings.TrimSpace(cfg.SecretManager.Vault.Token) == "" {
		cfg.SecretManager.Vault.Token = vaultToken
	}
	if vaultMount != "" && strings.TrimSpace(cfg.SecretManager.Vault.Mount) == "" {
		cfg.SecretManager.Vault.Mount = vaultMount
	}
	if gcpProject != "" && strings.TrimSpace(cfg.SecretManager.GCP.ProjectID) == "" {
		cfg.SecretManager.GCP.ProjectID = gcpProject
	}
	if azureVaultURL != "" && strings.TrimSpace(cfg.SecretManager.Azure.VaultURL) == "" {
		cfg.SecretManager.Azure.VaultURL = azureVaultURL
	}
	if conjurURL != "" && strings.TrimSpace(cfg.SecretManager.Conjur.ApplianceURL) == "" {
		cfg.SecretManager.Conjur.ApplianceURL = conjurURL
	}
	if conjurAccount != "" && strings.TrimSpace(cfg.SecretManager.Conjur.Account) == "" {
		cfg.SecretManager.Conjur.Account = conjurAccount
	}
	if conjurLogin != "" && strings.TrimSpace(cfg.SecretManager.Conjur.Login) == "" {
		cfg.SecretManager.Conjur.Login = conjurLogin
	}
	if conjurAPIKey != "" && strings.TrimSpace(cfg.SecretManager.Conjur.APIKey) == "" {
		cfg.SecretManager.Conjur.APIKey = conjurAPIKey
	}
}

// ResolveConfigSecrets resolves all secret://... and ${secret:...} references
// across Config secret fields using provider.
func ResolveConfigSecrets(ctx context.Context, cfg *Config, provider secrets.Provider) error {
	if cfg == nil || provider == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	resolveField := func(fieldName string, target *string) error {
		if target == nil || strings.TrimSpace(*target) == "" {
			return nil
		}
		resolved, err := secrets.ResolveString(ctx, provider, *target)
		if err != nil {
			return fmt.Errorf("resolve secret for %s: %w", fieldName, err)
		}
		*target = resolved
		return nil
	}

	resolveMap := func(prefix string, m map[string]string) error {
		for k, v := range m {
			if strings.TrimSpace(v) == "" {
				continue
			}
			resolved, err := secrets.ResolveString(ctx, provider, v)
			if err != nil {
				return fmt.Errorf("resolve secret for %s[%s]: %w", prefix, k, err)
			}
			m[k] = resolved
		}
		return nil
	}

	topFields := []struct {
		name string
		ptr  *string
	}{
		{"ogem_api_key", &cfg.OgemApiKey},
		{"master_api_key", &cfg.MasterApiKey},
		{"openai_api_key", &cfg.OpenAiApiKey},
		{"claude_api_key", &cfg.ClaudeApiKey},
		{"genai_studio_api_key", &cfg.GenaiStudioApiKey},
		{"mistral_api_key", &cfg.MistralApiKey},
		{"xai_api_key", &cfg.XAIApiKey},
		{"groq_api_key", &cfg.GroqApiKey},
		{"openrouter_api_key", &cfg.OpenRouterApiKey},
		{"cohere_api_key", &cfg.CohereApiKey},
		{"azure_api_key", &cfg.AzureApiKey},
		{"bedrock_access_key_id", &cfg.BedrockAccessKeyID},
		{"bedrock_secret_access_key", &cfg.BedrockSecretAccessKey},
		{"bedrock_session_token", &cfg.BedrockSessionToken},
		{"huggingface_api_key", &cfg.HuggingFaceApiKey},
		{"elevenlabs_api_key", &cfg.ElevenLabsApiKey},
		{"deepgram_api_key", &cfg.DeepgramApiKey},
		{"bfl_api_key", &cfg.BflApiKey},
		{"watsonx_api_key", &cfg.WatsonxApiKey},
	}
	for _, f := range topFields {
		if err := resolveField(f.name, f.ptr); err != nil {
			return err
		}
	}

	for providerName, keys := range cfg.ProviderAPIKeys {
		for i := range keys {
			if err := resolveField(fmt.Sprintf("provider_api_keys.%s[%d]", providerName, i), &keys[i]); err != nil {
				return err
			}
		}
		cfg.ProviderAPIKeys[providerName] = keys
	}

	for providerName, creds := range cfg.ProviderCredentials {
		for i := range creds {
			if err := resolveField(fmt.Sprintf("provider_credentials.%s[%d].api_key", providerName, i), &creds[i].APIKey); err != nil {
				return err
			}
			if err := resolveField(fmt.Sprintf("provider_credentials.%s[%d].proxy_url", providerName, i), &creds[i].ProxyURL); err != nil {
				return err
			}
			if err := resolveMap(fmt.Sprintf("provider_credentials.%s[%d].headers", providerName, i), creds[i].Headers); err != nil {
				return err
			}
		}
		cfg.ProviderCredentials[providerName] = creds
	}

	if cfg.OIDC != nil {
		if err := resolveField("oidc.client_secret", &cfg.OIDC.ClientSecret); err != nil {
			return err
		}
		if err := resolveField("oidc.session_secret", &cfg.OIDC.SessionSecret); err != nil {
			return err
		}
	}

	if cfg.SAML != nil {
		if err := resolveField("saml.session_secret", &cfg.SAML.SessionSecret); err != nil {
			return err
		}
	}

	if cfg.SCIM != nil {
		for i := range cfg.SCIM.StaticTokens {
			if err := resolveField(fmt.Sprintf("scim.static_tokens[%d]", i), &cfg.SCIM.StaticTokens[i]); err != nil {
				return err
			}
		}
	}

	if cfg.Database != nil {
		if err := resolveField("database.dsn", &cfg.Database.DSN); err != nil {
			return err
		}
	}

	if cfg.Encryption != nil {
		if err := resolveField("encryption.key", &cfg.Encryption.Key); err != nil {
			return err
		}
	}
	if cfg.Security != nil && cfg.Security.Encryption != nil {
		if err := resolveField("security.encryption.key", &cfg.Security.Encryption.Key); err != nil {
			return err
		}
	}

	if cfg.UsageCallback != nil {
		if err := resolveField("usage_callback.api_key", &cfg.UsageCallback.APIKey); err != nil {
			return err
		}
		if err := resolveMap("usage_callback.extra_headers", cfg.UsageCallback.ExtraHeaders); err != nil {
			return err
		}
	}

	if cfg.JWT != nil {
		if err := resolveField("jwt.secret_key", &cfg.JWT.SecretKey); err != nil {
			return err
		}
		if err := resolveField("jwt.private_key", &cfg.JWT.PrivateKey); err != nil {
			return err
		}
	}

	if cfg.OAuthPool != nil {
		if err := resolveField("oauth_pool.encryption_key", &cfg.OAuthPool.EncryptionKey); err != nil {
			return err
		}
		for pType, pCfg := range cfg.OAuthPool.Providers {
			if err := resolveField(fmt.Sprintf("oauth_pool.providers.%s.client_secret", pType), &pCfg.ClientSecret); err != nil {
				return err
			}
			cfg.OAuthPool.Providers[pType] = pCfg
		}
	}

	for i := range cfg.PassthroughRoutes {
		if err := resolveField(fmt.Sprintf("passthrough_routes[%d].api_key", i), &cfg.PassthroughRoutes[i].APIKey); err != nil {
			return err
		}
		if err := resolveMap(fmt.Sprintf("passthrough_routes[%d].extra_headers", i), cfg.PassthroughRoutes[i].ExtraHeaders); err != nil {
			return err
		}
	}

	for i := range cfg.MCPServers {
		if err := resolveMap(fmt.Sprintf("mcp_servers[%d].headers", i), cfg.MCPServers[i].Headers); err != nil {
			return err
		}
		if cfg.MCPServers[i].Auth != nil {
			if err := resolveField(fmt.Sprintf("mcp_servers[%d].auth.token", i), &cfg.MCPServers[i].Auth.Token); err != nil {
				return err
			}
			if err := resolveField(fmt.Sprintf("mcp_servers[%d].auth.client_secret", i), &cfg.MCPServers[i].Auth.ClientSecret); err != nil {
				return err
			}
			if err := resolveMap(fmt.Sprintf("mcp_servers[%d].auth.headers", i), cfg.MCPServers[i].Auth.Headers); err != nil {
				return err
			}
		}
	}

	if cfg.MCPOAuth != nil {
		if err := resolveField("mcp_oauth.signing_key", &cfg.MCPOAuth.SigningKeySecret); err != nil {
			return err
		}
	}

	if cfg.A2A != nil {
		for i := range cfg.A2A.Agents {
			ac := &cfg.A2A.Agents[i].AdapterConfig
			if err := resolveField(fmt.Sprintf("a2a.agents[%d].adapter_config.api_key", i), &ac.APIKey); err != nil {
				return err
			}
			if err := resolveField(fmt.Sprintf("a2a.agents[%d].adapter_config.bearer_token", i), &ac.BearerToken); err != nil {
				return err
			}
			if err := resolveField(fmt.Sprintf("a2a.agents[%d].adapter_config.aws_access_key_id", i), &ac.AWSAccessKeyID); err != nil {
				return err
			}
			if err := resolveField(fmt.Sprintf("a2a.agents[%d].adapter_config.aws_secret_access_key", i), &ac.AWSSecretAccessKey); err != nil {
				return err
			}
			if err := resolveField(fmt.Sprintf("a2a.agents[%d].adapter_config.aws_session_token", i), &ac.AWSSessionToken); err != nil {
				return err
			}
			if err := resolveMap(fmt.Sprintf("a2a.agents[%d].adapter_config.headers", i), ac.Headers); err != nil {
				return err
			}
		}
	}

	for i := range cfg.GuardrailPolicies {
		if err := resolveAnyMapSecrets(ctx, provider, fmt.Sprintf("guardrail_policies[%d].config", i), cfg.GuardrailPolicies[i].Config); err != nil {
			return err
		}
	}

	if cfg.Monitoring != nil {
		if err := resolveMonitoringSecrets(cfg.Monitoring, resolveField, resolveMap); err != nil {
			return err
		}
	}

	if cfg.CloudPassthrough != nil {
		if cfg.CloudPassthrough.Bedrock != nil {
			if err := resolveField("cloud_passthrough.bedrock.access_key_id", &cfg.CloudPassthrough.Bedrock.AccessKeyID); err != nil {
				return err
			}
			if err := resolveField("cloud_passthrough.bedrock.secret_access_key", &cfg.CloudPassthrough.Bedrock.SecretAccessKey); err != nil {
				return err
			}
			if err := resolveField("cloud_passthrough.bedrock.session_token", &cfg.CloudPassthrough.Bedrock.SessionToken); err != nil {
				return err
			}
		}
		if cfg.CloudPassthrough.LiveWS != nil {
			if err := resolveField("cloud_passthrough.live_ws.studio_api_key", &cfg.CloudPassthrough.LiveWS.StudioAPIKey); err != nil {
				return err
			}
		}
	}

	if cfg.Videos != nil {
		if err := resolveField("videos.openai.api_key", &cfg.Videos.OpenAI.APIKey); err != nil {
			return err
		}
		if err := resolveField("videos.runway.api_key", &cfg.Videos.Runway.APIKey); err != nil {
			return err
		}
		if err := resolveField("videos.fal.api_key", &cfg.Videos.Fal.APIKey); err != nil {
			return err
		}
	}
	if cfg.OCR != nil {
		if err := resolveField("ocr.mistral_api_key", &cfg.OCR.MistralAPIKey); err != nil {
			return err
		}
	}
	if cfg.Search != nil {
		if err := resolveField("search.perplexity.api_key", &cfg.Search.Perplexity.APIKey); err != nil {
			return err
		}
		if err := resolveField("search.tavily.api_key", &cfg.Search.Tavily.APIKey); err != nil {
			return err
		}
		if err := resolveField("search.exa.api_key", &cfg.Search.Exa.APIKey); err != nil {
			return err
		}
		if err := resolveField("search.brave.api_key", &cfg.Search.Brave.APIKey); err != nil {
			return err
		}
		if err := resolveField("search.gemini.api_key", &cfg.Search.Gemini.APIKey); err != nil {
			return err
		}
	}

	return nil
}

func resolveMonitoringSecrets(
	mon *monitoring.MonitoringConfig,
	resolveField func(string, *string) error,
	resolveMap func(string, map[string]string) error,
) error {
	if mon == nil {
		return nil
	}
	if mon.Datadog != nil {
		if err := resolveField("monitoring.datadog.api_key", &mon.Datadog.APIKey); err != nil {
			return err
		}
		if err := resolveField("monitoring.datadog.app_key", &mon.Datadog.AppKey); err != nil {
			return err
		}
	}
	if mon.Langfuse != nil {
		if err := resolveField("monitoring.langfuse.public_key", &mon.Langfuse.PublicKey); err != nil {
			return err
		}
		if err := resolveField("monitoring.langfuse.secret_key", &mon.Langfuse.SecretKey); err != nil {
			return err
		}
	}
	if mon.ClickHouse != nil {
		if err := resolveField("monitoring.clickhouse.password", &mon.ClickHouse.Password); err != nil {
			return err
		}
	}
	if mon.S3JSONL != nil {
		if err := resolveField("monitoring.s3_jsonl.access_key_id", &mon.S3JSONL.AccessKeyID); err != nil {
			return err
		}
		if err := resolveField("monitoring.s3_jsonl.secret_access_key", &mon.S3JSONL.SecretAccessKey); err != nil {
			return err
		}
		if err := resolveField("monitoring.s3_jsonl.session_token", &mon.S3JSONL.SessionToken); err != nil {
			return err
		}
		if err := resolveField("monitoring.s3_jsonl.bearer_token", &mon.S3JSONL.BearerToken); err != nil {
			return err
		}
	}
	if mon.GCS != nil {
		if err := resolveField("monitoring.gcs.bearer_token", &mon.GCS.BearerToken); err != nil {
			return err
		}
		if err := resolveField("monitoring.gcs.credentials_json", &mon.GCS.CredentialsJSON); err != nil {
			return err
		}
		if err := resolveMap("monitoring.gcs.headers", mon.GCS.Headers); err != nil {
			return err
		}
	}
	if mon.FOCUS != nil {
		if err := resolveField("monitoring.focus.webhook_secret", &mon.FOCUS.WebhookSecret); err != nil {
			return err
		}
		if err := resolveField("monitoring.focus.bearer_token", &mon.FOCUS.BearerToken); err != nil {
			return err
		}
		if err := resolveMap("monitoring.focus.headers", mon.FOCUS.Headers); err != nil {
			return err
		}
		if mon.FOCUS.S3 != nil {
			if err := resolveField("monitoring.focus.s3.access_key_id", &mon.FOCUS.S3.AccessKeyID); err != nil {
				return err
			}
			if err := resolveField("monitoring.focus.s3.secret_access_key", &mon.FOCUS.S3.SecretAccessKey); err != nil {
				return err
			}
			if err := resolveField("monitoring.focus.s3.session_token", &mon.FOCUS.S3.SessionToken); err != nil {
				return err
			}
			if err := resolveField("monitoring.focus.s3.bearer_token", &mon.FOCUS.S3.BearerToken); err != nil {
				return err
			}
		}
		if mon.FOCUS.GCS != nil {
			if err := resolveField("monitoring.focus.gcs.bearer_token", &mon.FOCUS.GCS.BearerToken); err != nil {
				return err
			}
			if err := resolveField("monitoring.focus.gcs.credentials_json", &mon.FOCUS.GCS.CredentialsJSON); err != nil {
				return err
			}
		}
	}
	if mon.WebhookFanout != nil {
		for i := range mon.WebhookFanout.Subscribers {
			if err := resolveField(fmt.Sprintf("monitoring.webhook_fanout.subscribers[%d].secret", i), &mon.WebhookFanout.Subscribers[i].Secret); err != nil {
				return err
			}
			if err := resolveMap(fmt.Sprintf("monitoring.webhook_fanout.subscribers[%d].headers", i), mon.WebhookFanout.Subscribers[i].Headers); err != nil {
				return err
			}
		}
	}
	if mon.Braintrust != nil {
		if err := resolveField("monitoring.braintrust.api_key", &mon.Braintrust.APIKey); err != nil {
			return err
		}
		if err := resolveMap("monitoring.braintrust.headers", mon.Braintrust.Headers); err != nil {
			return err
		}
	}
	if mon.Helicone != nil {
		if err := resolveField("monitoring.helicone.api_key", &mon.Helicone.APIKey); err != nil {
			return err
		}
		if err := resolveMap("monitoring.helicone.headers", mon.Helicone.Headers); err != nil {
			return err
		}
	}
	if mon.PostHog != nil {
		if err := resolveField("monitoring.posthog.api_key", &mon.PostHog.APIKey); err != nil {
			return err
		}
		if err := resolveMap("monitoring.posthog.headers", mon.PostHog.Headers); err != nil {
			return err
		}
	}
	if mon.ArizePhoenix != nil {
		if err := resolveField("monitoring.arize_phoenix.api_key", &mon.ArizePhoenix.APIKey); err != nil {
			return err
		}
		if err := resolveMap("monitoring.arize_phoenix.headers", mon.ArizePhoenix.Headers); err != nil {
			return err
		}
	}
	return nil
}

func resolveAnyMapSecrets(ctx context.Context, provider secrets.Provider, prefix string, m map[string]any) error {
	for k, v := range m {
		switch typed := v.(type) {
		case string:
			if strings.TrimSpace(typed) == "" {
				continue
			}
			resolved, err := secrets.ResolveString(ctx, provider, typed)
			if err != nil {
				return fmt.Errorf("resolve secret for %s.%s: %w", prefix, k, err)
			}
			m[k] = resolved
		case map[string]any:
			if err := resolveAnyMapSecrets(ctx, provider, prefix+"."+k, typed); err != nil {
				return err
			}
		case map[string]string:
			for hk, hv := range typed {
				if strings.TrimSpace(hv) == "" {
					continue
				}
				resolved, err := secrets.ResolveString(ctx, provider, hv)
				if err != nil {
					return fmt.Errorf("resolve secret for %s.%s.%s: %w", prefix, k, hk, err)
				}
				typed[hk] = resolved
			}
		}
	}
	return nil
}

func redactEnterpriseConfig(c *Config, cp *Config, redact func(string) string) {
	if c == nil || cp == nil {
		return
	}

	// Scrub extended MCPServerConfig auth/env credentials.
	if len(cp.MCPServers) > 0 {
		for i := range cp.MCPServers {
			if len(c.MCPServers[i].Env) > 0 {
				maskedEnv := make([]string, len(c.MCPServers[i].Env))
				for j, kv := range c.MCPServers[i].Env {
					if idx := strings.IndexByte(kv, '='); idx > 0 {
						maskedEnv[j] = kv[:idx+1] + redact(kv[idx+1:])
					} else {
						maskedEnv[j] = redact(kv)
					}
				}
				cp.MCPServers[i].Env = maskedEnv
			}
			if c.MCPServers[i].Auth != nil {
				authCopy := *c.MCPServers[i].Auth
				authCopy.Token = redact(authCopy.Token)
				authCopy.ClientSecret = redact(authCopy.ClientSecret)
				authCopy.Headers = redactStringMap(c.MCPServers[i].Auth.Headers, redact)
				cp.MCPServers[i].Auth = &authCopy
			}
		}
	}

	if c.SCIM != nil {
		scimCopy := *c.SCIM
		if len(c.SCIM.StaticTokens) > 0 {
			masked := make([]string, len(c.SCIM.StaticTokens))
			for i, tok := range c.SCIM.StaticTokens {
				masked[i] = redact(tok)
			}
			scimCopy.StaticTokens = masked
		}
		if c.SCIM.AllowedDomains != nil {
			scimCopy.AllowedDomains = append([]string(nil), c.SCIM.AllowedDomains...)
		}
		cp.SCIM = &scimCopy
	}

	if c.SAML != nil {
		samlCopy := *c.SAML
		// IdPCertPEM is a public X.509 certificate and intentionally left unredacted.
		samlCopy.SessionSecret = redact(samlCopy.SessionSecret)
		if c.SAML.AllowedDomains != nil {
			samlCopy.AllowedDomains = append([]string(nil), c.SAML.AllowedDomains...)
		}
		if c.SAML.AllowedOrgs != nil {
			samlCopy.AllowedOrgs = append([]string(nil), c.SAML.AllowedOrgs...)
		}
		if c.SAML.AdminEmails != nil {
			samlCopy.AdminEmails = append([]string(nil), c.SAML.AdminEmails...)
		}
		if c.SAML.GroupRoleMapping != nil {
			mCopy := make(map[string]string, len(c.SAML.GroupRoleMapping))
			for k, v := range c.SAML.GroupRoleMapping {
				mCopy[k] = v
			}
			samlCopy.GroupRoleMapping = mCopy
		}
		cp.SAML = &samlCopy
	}

	if c.SecretManager != nil {
		smCopy := *c.SecretManager
		smCopy.Vault.Token = redact(smCopy.Vault.Token)
		smCopy.Vault.SecretID = redact(smCopy.Vault.SecretID)
		smCopy.AWS.AccessKeyID = redact(smCopy.AWS.AccessKeyID)
		smCopy.AWS.SecretAccessKey = redact(smCopy.AWS.SecretAccessKey)
		smCopy.AWS.SessionToken = redact(smCopy.AWS.SessionToken)
		smCopy.GCP.BearerToken = redact(smCopy.GCP.BearerToken)
		smCopy.Azure.ClientSecret = redact(smCopy.Azure.ClientSecret)
		smCopy.Azure.BearerToken = redact(smCopy.Azure.BearerToken)
		smCopy.Conjur.APIKey = redact(smCopy.Conjur.APIKey)
		cp.SecretManager = &smCopy
	}

	if c.MCPOAuth != nil {
		oaCopy := *c.MCPOAuth
		if len(c.MCPOAuth.SigningKey) > 0 {
			oaCopy.SigningKey = []byte("[REDACTED]")
		}
		oaCopy.SigningKeySecret = redact(oaCopy.SigningKeySecret)
		if c.MCPOAuth.ScopesSupported != nil {
			oaCopy.ScopesSupported = append([]string(nil), c.MCPOAuth.ScopesSupported...)
		}
		cp.MCPOAuth = &oaCopy
	}

	if c.MCPEnterprise != nil {
		meCopy := *c.MCPEnterprise
		if c.MCPEnterprise.Toolsets != nil {
			ts := make(map[string][]string, len(c.MCPEnterprise.Toolsets))
			for k, v := range c.MCPEnterprise.Toolsets {
				ts[k] = append([]string(nil), v...)
			}
			meCopy.Toolsets = ts
		}
		if c.MCPEnterprise.ToolCosts != nil {
			tc := make(map[string]float64, len(c.MCPEnterprise.ToolCosts))
			for k, v := range c.MCPEnterprise.ToolCosts {
				tc[k] = v
			}
			meCopy.ToolCosts = tc
		}
		cp.MCPEnterprise = &meCopy
	}

	if c.A2A != nil {
		a2aCopy := *c.A2A
		if len(c.A2A.Agents) > 0 {
			agents := make([]a2a.Agent, len(c.A2A.Agents))
			for i := range c.A2A.Agents {
				sanitized := c.A2A.Agents[i].Sanitized()
				if sanitized != nil {
					sanitized.AdapterConfig.AWSAccessKeyID = redact(sanitized.AdapterConfig.AWSAccessKeyID)
					agents[i] = *sanitized
				}
			}
			a2aCopy.Agents = agents
		}
		cp.A2A = &a2aCopy
	}

	if len(c.GuardrailPolicies) > 0 {
		policies := make([]GuardrailPolicyConfig, len(c.GuardrailPolicies))
		for i, pol := range c.GuardrailPolicies {
			pCopy := pol
			if pol.Config != nil {
				pCopy.Config = redactAnyMap(pol.Config, redact)
			}
			policies[i] = pCopy
		}
		cp.GuardrailPolicies = policies
	}

	if c.Monitoring != nil && cp.Monitoring != nil {
		if c.Monitoring.GCS != nil {
			gCopy := redactGCSExporterConfig(c.Monitoring.GCS, redact)
			cp.Monitoring.GCS = gCopy
		}
		if c.Monitoring.FOCUS != nil {
			fCopy := *c.Monitoring.FOCUS
			fCopy.WebhookSecret = redact(fCopy.WebhookSecret)
			fCopy.BearerToken = redact(fCopy.BearerToken)
			fCopy.Headers = redactStringMap(c.Monitoring.FOCUS.Headers, redact)
			if c.Monitoring.FOCUS.S3 != nil {
				s3Copy := *c.Monitoring.FOCUS.S3
				s3Copy.AccessKeyID = redact(s3Copy.AccessKeyID)
				s3Copy.SecretAccessKey = redact(s3Copy.SecretAccessKey)
				s3Copy.SessionToken = redact(s3Copy.SessionToken)
				s3Copy.BearerToken = redact(s3Copy.BearerToken)
				s3Copy.Headers = redactStringMap(c.Monitoring.FOCUS.S3.Headers, redact)
				fCopy.S3 = &s3Copy
			}
			if c.Monitoring.FOCUS.GCS != nil {
				fCopy.GCS = redactGCSExporterConfig(c.Monitoring.FOCUS.GCS, redact)
			}
			cp.Monitoring.FOCUS = &fCopy
		}
		if c.Monitoring.WebhookFanout != nil {
			wfCopy := *c.Monitoring.WebhookFanout
			if len(c.Monitoring.WebhookFanout.Subscribers) > 0 {
				subs := make([]monitoring.WebhookSubscriber, len(c.Monitoring.WebhookFanout.Subscribers))
				for i, sub := range c.Monitoring.WebhookFanout.Subscribers {
					sCopy := sub
					sCopy.Secret = redact(sCopy.Secret)
					sCopy.Headers = redactStringMap(sub.Headers, redact)
					subs[i] = sCopy
				}
				wfCopy.Subscribers = subs
			}
			cp.Monitoring.WebhookFanout = &wfCopy
		}
		if c.Monitoring.Braintrust != nil {
			btCopy := *c.Monitoring.Braintrust
			btCopy.APIKey = redact(btCopy.APIKey)
			btCopy.Headers = redactStringMap(c.Monitoring.Braintrust.Headers, redact)
			cp.Monitoring.Braintrust = &btCopy
		}
		if c.Monitoring.Helicone != nil {
			heCopy := *c.Monitoring.Helicone
			heCopy.APIKey = redact(heCopy.APIKey)
			heCopy.Headers = redactStringMap(c.Monitoring.Helicone.Headers, redact)
			cp.Monitoring.Helicone = &heCopy
		}
		if c.Monitoring.PostHog != nil {
			phCopy := *c.Monitoring.PostHog
			phCopy.APIKey = redact(phCopy.APIKey)
			phCopy.Headers = redactStringMap(c.Monitoring.PostHog.Headers, redact)
			cp.Monitoring.PostHog = &phCopy
		}
		if c.Monitoring.ArizePhoenix != nil {
			apCopy := *c.Monitoring.ArizePhoenix
			apCopy.APIKey = redact(apCopy.APIKey)
			apCopy.Headers = redactStringMap(c.Monitoring.ArizePhoenix.Headers, redact)
			cp.Monitoring.ArizePhoenix = &apCopy
		}
	}

	if c.CloudPassthrough != nil {
		ptCopy := *c.CloudPassthrough
		if c.CloudPassthrough.Bedrock != nil {
			bCopy := *c.CloudPassthrough.Bedrock
			bCopy.AccessKeyID = redact(bCopy.AccessKeyID)
			bCopy.SecretAccessKey = redact(bCopy.SecretAccessKey)
			bCopy.SessionToken = redact(bCopy.SessionToken)
			ptCopy.Bedrock = &bCopy
		}
		if c.CloudPassthrough.Vertex != nil {
			vCopy := *c.CloudPassthrough.Vertex
			ptCopy.Vertex = &vCopy
		}
		if c.CloudPassthrough.LiveWS != nil {
			lCopy := *c.CloudPassthrough.LiveWS
			lCopy.StudioAPIKey = redact(lCopy.StudioAPIKey)
			if c.CloudPassthrough.LiveWS.AllowedOrigins != nil {
				lCopy.AllowedOrigins = append([]string(nil), c.CloudPassthrough.LiveWS.AllowedOrigins...)
			}
			ptCopy.LiveWS = &lCopy
		}
		cp.CloudPassthrough = &ptCopy
	}

	if c.Videos != nil {
		vCopy := *c.Videos
		vCopy.OpenAI.APIKey = redact(vCopy.OpenAI.APIKey)
		vCopy.Runway.APIKey = redact(vCopy.Runway.APIKey)
		vCopy.Fal.APIKey = redact(vCopy.Fal.APIKey)
		cp.Videos = &vCopy
	}
	if c.OCR != nil {
		oCopy := *c.OCR
		oCopy.MistralAPIKey = redact(oCopy.MistralAPIKey)
		cp.OCR = &oCopy
	}
	if c.Search != nil {
		sCopy := *c.Search
		sCopy.Perplexity.APIKey = redact(sCopy.Perplexity.APIKey)
		sCopy.Tavily.APIKey = redact(sCopy.Tavily.APIKey)
		sCopy.Exa.APIKey = redact(sCopy.Exa.APIKey)
		sCopy.Brave.APIKey = redact(sCopy.Brave.APIKey)
		sCopy.Gemini.APIKey = redact(sCopy.Gemini.APIKey)
		cp.Search = &sCopy
	}
}

func redactGCSExporterConfig(src *monitoring.GCSExporterConfig, redact func(string) string) *monitoring.GCSExporterConfig {
	if src == nil {
		return nil
	}
	gCopy := *src
	gCopy.BearerToken = redact(gCopy.BearerToken)
	gCopy.CredentialsJSON = redact(gCopy.CredentialsJSON)
	gCopy.Headers = redactStringMap(src.Headers, redact)
	return &gCopy
}

func isSensitiveConfigKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	return strings.Contains(lower, "api_key") ||
		strings.Contains(lower, "apikey") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "token") ||
		strings.Contains(lower, "password") ||
		strings.Contains(lower, "credential") ||
		strings.Contains(lower, "authorization") ||
		strings.Contains(lower, "private_key") ||
		strings.Contains(lower, "access_key")
}

func redactAnyMap(src map[string]any, redact func(string) string) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		lower := strings.ToLower(strings.TrimSpace(k))
		switch typed := v.(type) {
		case string:
			if isSensitiveConfigKey(k) {
				out[k] = redact(typed)
			} else {
				out[k] = typed
			}
		case map[string]any:
			if lower == "headers" {
				masked := make(map[string]any, len(typed))
				for hk, hv := range typed {
					if s, ok := hv.(string); ok {
						masked[hk] = redact(s)
					} else {
						masked[hk] = "[REDACTED]"
					}
				}
				out[k] = masked
			} else {
				out[k] = redactAnyMap(typed, redact)
			}
		case map[string]string:
			if lower == "headers" {
				out[k] = redactStringMap(typed, redact)
			} else {
				cp := make(map[string]string, len(typed))
				for hk, hv := range typed {
					if isSensitiveConfigKey(hk) {
						cp[hk] = redact(hv)
					} else {
						cp[hk] = hv
					}
				}
				out[k] = cp
			}
		default:
			out[k] = v
		}
	}
	return out
}
