package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestEnterpriseConfigEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("port: 8080\n"), 0o600))

	t.Setenv("OGEM_SCIM_ENABLED", "true")
	t.Setenv("OGEM_SCIM_TOKEN", "tok-a,tok-b")
	t.Setenv("OGEM_SCIM_DEFAULT_ORG_ID", "org-scim")
	t.Setenv("OGEM_SCIM_ALLOWED_DOMAINS", "example.com,corp.example.com")

	t.Setenv("OGEM_SAML_ENABLED", "true")
	t.Setenv("OGEM_SAML_PROVIDER_NAME", "Entra SAML")
	t.Setenv("OGEM_SAML_ENTITY_ID", "https://gw.example.com/sp")
	t.Setenv("OGEM_SAML_ACS_URL", "https://gw.example.com/auth/saml/acs")
	t.Setenv("OGEM_SAML_IDP_SSO_URL", "https://idp.example.com/sso")
	t.Setenv("OGEM_SAML_IDP_ENTITY_ID", "https://idp.example.com/meta")
	t.Setenv("OGEM_SAML_IDP_CERT_PEM", "-----BEGIN CERTIFICATE-----\\nABC\\n-----END CERTIFICATE-----")
	t.Setenv("OGEM_SAML_ALLOWED_DOMAINS", "example.com")
	t.Setenv("OGEM_SAML_ALLOWED_ORGS", "org-1")
	t.Setenv("OGEM_SAML_ADMIN_EMAILS", "admin@example.com")

	t.Setenv("OGEM_SECRET_MANAGER_PROVIDER", "vault")
	t.Setenv("OGEM_SECRET_MANAGER_PREFIX", "ogem/keys/")
	t.Setenv("OGEM_SECRET_MANAGER_STORE_VIRTUAL_KEYS", "true")
	t.Setenv("OGEM_SECRET_MANAGER_READ_ONLY", "false")
	t.Setenv("OGEM_SECRET_MANAGER_CACHE_TTL", "2m")
	t.Setenv("VAULT_ADDR", "https://vault.example.com:8200")
	t.Setenv("VAULT_TOKEN", "hvs.test-token")
	t.Setenv("VAULT_KV_MOUNT", "kv-prod")
	t.Setenv("GCP_SECRET_PROJECT", "gcp-proj-1")
	t.Setenv("AZURE_KEY_VAULT_URL", "https://kv.vault.azure.net")
	t.Setenv("CONJUR_URL", "https://conjur.example.com")
	t.Setenv("CONJUR_ACCOUNT", "corp")
	t.Setenv("CONJUR_LOGIN", "host/ogem")
	t.Setenv("CONJUR_API_KEY", "conjur-secret-key")

	cfg, err := LoadConfig(cfgPath, zap.NewNop().Sugar())
	require.NoError(t, err)

	require.NotNil(t, cfg.SCIM)
	assert.True(t, cfg.SCIM.Enabled)
	assert.Equal(t, []string{"tok-a", "tok-b"}, cfg.SCIM.StaticTokens)
	assert.Equal(t, "org-scim", cfg.SCIM.DefaultOrgID)
	assert.Equal(t, []string{"example.com", "corp.example.com"}, cfg.SCIM.AllowedDomains)

	require.NotNil(t, cfg.SAML)
	assert.True(t, cfg.SAML.Enabled)
	assert.Equal(t, "Entra SAML", cfg.SAML.ProviderName)
	assert.Equal(t, "https://gw.example.com/sp", cfg.SAML.EntityID)
	assert.Equal(t, "https://gw.example.com/auth/saml/acs", cfg.SAML.ACSURL)
	assert.Equal(t, "https://idp.example.com/sso", cfg.SAML.IdPSSOURL)
	assert.Equal(t, "https://idp.example.com/meta", cfg.SAML.IdPEntityID)
	assert.Contains(t, cfg.SAML.IdPCertPEM, "\nABC\n")
	assert.Equal(t, []string{"example.com"}, cfg.SAML.AllowedDomains)
	assert.Equal(t, []string{"org-1"}, cfg.SAML.AllowedOrgs)
	assert.Equal(t, []string{"admin@example.com"}, cfg.SAML.AdminEmails)

	require.NotNil(t, cfg.SecretManager)
	assert.Equal(t, "vault", cfg.SecretManager.Provider)
	assert.Equal(t, "ogem/keys/", cfg.SecretManager.EffectivePrefix())
	assert.True(t, cfg.SecretManager.StoreVirtualKeys)
	assert.False(t, cfg.SecretManager.ReadOnly)
	assert.Equal(t, 2*time.Minute, cfg.SecretManager.CacheTTL)
	assert.Equal(t, "https://vault.example.com:8200", cfg.SecretManager.Vault.Address)
	assert.Equal(t, "hvs.test-token", cfg.SecretManager.Vault.Token)
	assert.Equal(t, "kv-prod", cfg.SecretManager.Vault.Mount)
	assert.Equal(t, "gcp-proj-1", cfg.SecretManager.GCP.ProjectID)
	assert.Equal(t, "https://kv.vault.azure.net", cfg.SecretManager.Azure.VaultURL)
	assert.Equal(t, "https://conjur.example.com", cfg.SecretManager.Conjur.ApplianceURL)
	assert.Equal(t, "corp", cfg.SecretManager.Conjur.Account)
	assert.Equal(t, "host/ogem", cfg.SecretManager.Conjur.Login)
	assert.Equal(t, "conjur-secret-key", cfg.SecretManager.Conjur.APIKey)

	redacted := cfg.Redacted()
	assert.Equal(t, "[REDACTED]", redacted.SCIM.StaticTokens[0])
	assert.Equal(t, "[REDACTED]", redacted.SecretManager.Vault.Token)
	assert.Equal(t, "[REDACTED]", redacted.SecretManager.Conjur.APIKey)
	assert.Equal(t, cfg.SAML.IdPCertPEM, redacted.SAML.IdPCertPEM)
}
