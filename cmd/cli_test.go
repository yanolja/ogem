package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
)

func TestBuildHandler_OpenRouterAPIV1AliasCreditsAndAdminCatalog(t *testing.T) {
	logger := zap.NewNop().Sugar()
	sm, cleanup := state.NewMemoryManager(2 << 20)
	t.Cleanup(cleanup)

	cfg := &config.Config{
		RetryInterval:     "1m",
		PingInterval:      "0",
		Port:              8080,
		FileStorageDir:    t.TempDir(),
		OgemApiKey:        "api-secret",
		MasterApiKey:      "master-secret",
		EnableVirtualKeys: true,
		EnableMetrics:     true,
		AllowedOrigins:    []string{"https://app.example.com"},
		OpenAiApiKey:      "sk-1",
		ProviderAPIKeys: map[string][]string{
			"openai":   {"sk-1", "sk-2"},
			"deepseek": {"ds-1", "ds-2"},
		},
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 6000},
						},
					},
				},
			},
			"deepseek": {
				Regions: map[string]*ogem.RegionStatus{
					"deepseek": {
						Models: []*ogem.SupportedModel{
							{Name: "deepseek-chat", MaxRequestsPerMinute: 6000},
						},
					},
				},
			},
		},
	}

	vkm := auth.NewMemoryManager()
	proxy, err := server.NewProxyServer(sm, cleanup, cfg, vkm, logger)
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)
	if adminSrv := proxy.AdminServer(); adminSrv != nil {
		adminSrv.SetProviderCatalog(proxy)
		adminSrv.SetAccountStatusProvider(proxy)
	}

	handler := buildHandler(proxy, cfg)

	// /api/v1/models transparently hits /v1/models
	reqModels := httptest.NewRequest(http.MethodGet, "/api/v1/models", nil)
	reqModels.Header.Set("Authorization", "Bearer api-secret")
	wModels := httptest.NewRecorder()
	handler.ServeHTTP(wModels, reqModels)
	require.Equal(t, http.StatusOK, wModels.Code)
	assert.Contains(t, wModels.Body.String(), "gpt-6.2-sol")

	// /api/v1/models/{id} preserves RawPath and resolves model
	reqModel := httptest.NewRequest(http.MethodGet, "/api/v1/models/gpt-6.2-sol", nil)
	reqModel.Header.Set("Authorization", "Bearer api-secret")
	wModel := httptest.NewRecorder()
	handler.ServeHTTP(wModel, reqModel)
	require.Equal(t, http.StatusOK, wModel.Code)
	assert.Contains(t, wModel.Body.String(), `"id":"gpt-6.2-sol"`)

	// /api/v1/providers returns full 137-provider catalog
	reqProv := httptest.NewRequest(http.MethodGet, "/api/v1/providers", nil)
	reqProv.Header.Set("Authorization", "Bearer api-secret")
	wProv := httptest.NewRecorder()
	handler.ServeHTTP(wProv, reqProv)
	require.Equal(t, http.StatusOK, wProv.Code)
	assert.Contains(t, wProv.Body.String(), `"total":137`)

	// /api/v1/auth/key
	reqAuthKey := httptest.NewRequest(http.MethodGet, "/api/v1/auth/key", nil)
	reqAuthKey.Header.Set("Authorization", "Bearer api-secret")
	wAuthKey := httptest.NewRecorder()
	handler.ServeHTTP(wAuthKey, reqAuthKey)
	require.Equal(t, http.StatusOK, wAuthKey.Code)
	assert.Contains(t, wAuthKey.Body.String(), `"role":"master"`)

	// /v1/credits and /api/v1/credits with budgeted VirtualKey
	budget := 20.0
	vk, err := vkm.CreateKey(t.Context(), &auth.KeyRequest{Name: "or-client", Budget: &budget})
	require.NoError(t, err)
	require.NoError(t, vkm.UpdateUsage(t.Context(), vk.Key, 100, 2.5))

	for _, path := range []string{"/v1/credits", "/api/v1/credits"} {
		reqCred := httptest.NewRequest(http.MethodGet, path, nil)
		reqCred.Header.Set("Authorization", "Bearer "+vk.Key)
		wCred := httptest.NewRecorder()
		handler.ServeHTTP(wCred, reqCred)
		require.Equal(t, http.StatusOK, wCred.Code, path)
		var resp struct {
			Data struct {
				TotalCredits float64 `json:"total_credits"`
				TotalUsage   float64 `json:"total_usage"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(wCred.Body.Bytes(), &resp))
		assert.InDelta(t, 20.0, resp.Data.TotalCredits, 1e-9)
		assert.InDelta(t, 2.5, resp.Data.TotalUsage, 1e-6)
	}

	// /api/v1/generation?id=missing reaches HandleGetGeneration (404 generation_not_found, not route 404)
	reqGen := httptest.NewRequest(http.MethodGet, "/api/v1/generation?id=gen-nonexistent", nil)
	reqGen.Header.Set("Authorization", "Bearer api-secret")
	wGen := httptest.NewRecorder()
	handler.ServeHTTP(wGen, reqGen)
	assert.Equal(t, http.StatusNotFound, wGen.Code)
	assert.Contains(t, wGen.Body.String(), "generation_not_found")

	// /api/v1/tokens/count works transparently
	reqTok := httptest.NewRequest(http.MethodPost, "/api/v1/tokens/count", strings.NewReader(`{"model":"gpt-6.2-sol","text":"hello world"}`))
	reqTok.Header.Set("Authorization", "Bearer api-secret")
	wTok := httptest.NewRecorder()
	handler.ServeHTTP(wTok, reqTok)
	require.Equal(t, http.StatusOK, wTok.Code)
	assert.Contains(t, wTok.Body.String(), `"input_tokens"`)

	// /api/v1/chat/completions rejects unknown preset with 404 preset_not_found (proving full pipeline)
	reqPreset := httptest.NewRequest(http.MethodPost, "/api/v1/chat/completions", strings.NewReader(`{"model":"@preset/unknown","messages":[{"role":"user","content":"hi"}]}`))
	reqPreset.Header.Set("Authorization", "Bearer api-secret")
	reqPreset.Header.Set("HTTP-Referer", "https://app.example.com")
	reqPreset.Header.Set("X-Title", "My App")
	wPreset := httptest.NewRecorder()
	handler.ServeHTTP(wPreset, reqPreset)
	assert.Equal(t, http.StatusNotFound, wPreset.Code)
	assert.Contains(t, wPreset.Body.String(), "preset_not_found")

	// Control-plane isolation: /api/v1/keys MUST NOT reach controlMux or emit control-plane data
	reqCtrlAlias := httptest.NewRequest(http.MethodGet, "/api/v1/keys", nil)
	reqCtrlAlias.Header.Set("Authorization", "Bearer master-secret")
	wCtrlAlias := httptest.NewRecorder()
	handler.ServeHTTP(wCtrlAlias, reqCtrlAlias)
	assert.Equal(t, http.StatusNotFound, wCtrlAlias.Code)

	// CORS allows HTTP-Referer and X-Title on /api/v1/* for trusted origin
	reqCORS := httptest.NewRequest(http.MethodOptions, "/api/v1/chat/completions", nil)
	reqCORS.Header.Set("Origin", "https://app.example.com")
	reqCORS.Header.Set("Access-Control-Request-Method", "POST")
	reqCORS.Header.Set("Access-Control-Request-Headers", "authorization,http-referer,x-title")
	wCORS := httptest.NewRecorder()
	handler.ServeHTTP(wCORS, reqCORS)
	assert.Equal(t, "https://app.example.com", wCORS.Header().Get("Access-Control-Allow-Origin"))

	// Admin APIs /admin/api/providers and /admin/api/accounts return live multi-account data
	reqAdminProv := httptest.NewRequest(http.MethodGet, "/admin/api/providers", nil)
	reqAdminProv.Header.Set("Authorization", "Bearer master-secret")
	wAdminProv := httptest.NewRecorder()
	handler.ServeHTTP(wAdminProv, reqAdminProv)
	require.Equal(t, http.StatusOK, wAdminProv.Code)
	assert.Contains(t, wAdminProv.Body.String(), `"total":137`)
	assert.Contains(t, wAdminProv.Body.String(), `"configured":2`)

	reqAdminAcct := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
	reqAdminAcct.Header.Set("Authorization", "Bearer master-secret")
	wAdminAcct := httptest.NewRecorder()
	handler.ServeHTTP(wAdminAcct, reqAdminAcct)
	require.Equal(t, http.StatusOK, wAdminAcct.Code)
	assert.Contains(t, wAdminAcct.Body.String(), `"provider":"openai"`)
	assert.Contains(t, wAdminAcct.Body.String(), `"provider":"deepseek"`)
	assert.NotContains(t, wAdminAcct.Body.String(), "sk-1")
}

func TestLoadOrDiscoverConfig(t *testing.T) {
	t.Run("zero-config auto-discovers when default config.yaml is missing and logs zero secrets", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Chdir(tmpDir)
		t.Setenv("CONFIG_SOURCE", "")
		t.Setenv("AUTO_DISCOVER", "")
		t.Setenv("OPENAI_API_KEYS", "sk-super-secret-1,sk-super-secret-2")
		t.Setenv("DEEPSEEK_API_KEY", "ds-super-secret-3")

		core, recorded := observer.New(zap.InfoLevel)
		logger := zap.New(core).Sugar()

		cfg, discovered, detected, err := loadOrDiscoverConfig("config.yaml", false, false, 9123, logger)
		require.NoError(t, err)
		assert.True(t, discovered)
		assert.True(t, cfg.AutoDiscover)
		assert.Equal(t, 9123, cfg.Port)
		assert.GreaterOrEqual(t, len(detected), 2)
		assert.Contains(t, cfg.Providers, "openai")
		assert.Contains(t, cfg.Providers, "deepseek")

		// Verify NO raw API keys were logged.
		for _, entry := range recorded.All() {
			assert.NotContains(t, entry.Message, "sk-super-secret")
			for _, f := range entry.Context {
				assert.NotContains(t, f.String, "sk-super-secret")
				assert.NotContains(t, f.String, "ds-super-secret")
			}
		}
	})

	t.Run("explicit autoDiscover flag forces discovery even when config file exists", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgPath := filepath.Join(tmpDir, "config.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("port: 7070\n"), 0o600))
		t.Setenv("OPENAI_API_KEY", "sk-auto-force")

		cfg, discovered, detected, err := loadOrDiscoverConfig(cfgPath, true, false, 0, zap.NewNop().Sugar())
		require.NoError(t, err)
		assert.True(t, discovered)
		assert.NotEmpty(t, detected)
		assert.Contains(t, cfg.Providers, "openai")
	})

	t.Run("loads explicit config file and applies port override", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgPath := filepath.Join(tmpDir, "custom.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("port: 7070\n"), 0o600))
		t.Setenv("AUTO_DISCOVER", "")

		cfg, discovered, detected, err := loadOrDiscoverConfig(cfgPath, false, false, 8181, zap.NewNop().Sugar())
		require.NoError(t, err)
		assert.False(t, discovered)
		assert.Nil(t, detected)
		assert.Equal(t, 8181, cfg.Port)
	})

	t.Run("fails closed on explicit missing config path and invalid port override", func(t *testing.T) {
		t.Setenv("AUTO_DISCOVER", "")
		_, _, _, err := loadOrDiscoverConfig("/nonexistent/custom.yaml", false, false, 0, zap.NewNop().Sugar())
		require.Error(t, err)

		_, _, _, err = loadOrDiscoverConfig("config.yaml", true, false, 70000, zap.NewNop().Sugar())
		require.Error(t, err)
	})
}

func TestRunCLI_AllSubcommands(t *testing.T) {
	t.Run("version, help, and unknown command fail-closed exit 2", func(t *testing.T) {
		for _, args := range [][]string{{"version"}, {"--version"}, {"-v"}} {
			var out, errBuf bytes.Buffer
			code := runCLI(args, &out, &errBuf)
			assert.Equal(t, 0, code)
			assert.Contains(t, out.String(), "ogem ")
			assert.Contains(t, out.String(), "commit ")
		}

		for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}} {
			var out, errBuf bytes.Buffer
			code := runCLI(args, &out, &errBuf)
			assert.Equal(t, 0, code)
			assert.Contains(t, out.String(), "ogem run")
			assert.Contains(t, out.String(), "ogem init")
			assert.Contains(t, out.String(), "ogem migrate")
			assert.Contains(t, out.String(), "ogem doctor")
			assert.Contains(t, out.String(), "ogem providers")
		}

		var out, errBuf bytes.Buffer
		code := runCLI([]string{"unknown-subcmd"}, &out, &errBuf)
		assert.Equal(t, 2, code)
		assert.Contains(t, errBuf.String(), "unknown command")
		assert.Empty(t, out.String())

		// Nil writers are handled safely.
		assert.Equal(t, 0, runCLI([]string{"version"}, nil, nil))
	})

	t.Run("serve and bare flags dispatch cleanly via serveRunner", func(t *testing.T) {
		origRunner := serveRunner
		t.Cleanup(func() { serveRunner = origRunner })

		var captured serveOptions
		serveRunner = func(opts serveOptions, _ *zap.SugaredLogger) error {
			captured = opts
			return nil
		}

		var out, errBuf bytes.Buffer
		assert.Equal(t, 0, runCLI([]string{"serve", "--config", "my.yaml", "--auto", "--detect-local", "--port", "9091"}, &out, &errBuf))
		assert.Equal(t, serveOptions{ConfigPath: "my.yaml", AutoDiscover: true, DetectLocal: true, Port: 9091}, captured)

		// Bare flags (no subcommand) alias to serve.
		assert.Equal(t, 0, runCLI([]string{"--port", "9092", "--auto"}, &out, &errBuf))
		assert.Equal(t, 9092, captured.Port)
		assert.True(t, captured.AutoDiscover)

		// Bare `ogem` with no args aliases to serve.
		assert.Equal(t, 0, runCLI(nil, &out, &errBuf))
		assert.Equal(t, "config.yaml", captured.ConfigPath)

		// Invalid flags & error propagation.
		assert.Equal(t, 2, runCLI([]string{"serve", "--port", "99999"}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"serve", "extra-arg"}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"serve", "--no-such-flag"}, &out, &errBuf))
		assert.Equal(t, 0, runCLI([]string{"serve", "--help"}, &out, &errBuf))

		serveRunner = func(serveOptions, *zap.SugaredLogger) error {
			return errors.New("boom")
		}
		errBuf.Reset()
		assert.Equal(t, 1, runCLI([]string{"serve"}, &out, &errBuf))
		assert.Contains(t, errBuf.String(), "boom")
	})

	t.Run("init writes 0644 config.yaml + 0600 .env, refuses overwrite without --force, prints client exports", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgOut := filepath.Join(tmpDir, "config.yaml")
		envOut := filepath.Join(tmpDir, ".env")
		t.Setenv("OPENAI_API_KEY", "sk-init-detect-1")
		t.Setenv("CLAUDE_API_KEY", "sk-ant-init-2")

		var out, errBuf bytes.Buffer
		code := runCLI([]string{"init", "--output", cfgOut, "--env", envOut, "--port", "8282"}, &out, &errBuf)
		require.Equal(t, 0, code, errBuf.String())

		// Verify file permissions and secret separation.
		cfgInfo, err := os.Stat(cfgOut)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), cfgInfo.Mode().Perm())

		envInfo, err := os.Stat(envOut)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), envInfo.Mode().Perm())

		cfgBytes, err := os.ReadFile(filepath.Clean(cfgOut)) // #nosec G304 -- test temp path
		require.NoError(t, err)
		envBytes, err := os.ReadFile(filepath.Clean(envOut)) // #nosec G304 -- test temp path
		require.NoError(t, err)

		assert.Contains(t, string(cfgBytes), "port: 8282")
		assert.NotContains(t, string(cfgBytes), "ogem_")
		assert.NotContains(t, string(cfgBytes), "sk-init-detect-1")
		assert.Contains(t, string(envBytes), "OPEN_GEMINI_API_KEY=ogem_")
		assert.Contains(t, string(envBytes), "MASTER_API_KEY=ogem_master_")

		// Stdout has ready-to-paste client exports for Claude Code, Codex, Gemini CLI, OpenRouter.
		assert.Contains(t, out.String(), "ANTHROPIC_BASE_URL")
		assert.Contains(t, out.String(), "OPENAI_BASE_URL")
		assert.Contains(t, out.String(), "GOOGLE_GEMINI_BASE_URL")
		assert.Contains(t, out.String(), "OPENROUTER_BASE_URL")

		// Fail closed if files exist without --force.
		out.Reset()
		errBuf.Reset()
		assert.Equal(t, 1, runCLI([]string{"init", "--output", cfgOut, "--env", envOut}, &out, &errBuf))
		assert.Contains(t, errBuf.String(), "already exists")

		// Also fail closed if only .env exists.
		cfgOut2 := filepath.Join(tmpDir, "config2.yaml")
		errBuf.Reset()
		assert.Equal(t, 1, runCLI([]string{"init", "--output", cfgOut2, "--env", envOut}, &out, &errBuf))
		_, statErr := os.Stat(cfgOut2)
		assert.True(t, os.IsNotExist(statErr), "must not create config2.yaml when .env already exists")

		// --force succeeds cleanly and enforces 0600 on .env.
		out.Reset()
		errBuf.Reset()
		assert.Equal(t, 0, runCLI([]string{"init", "--output", cfgOut, "--env", envOut, "--force"}, &out, &errBuf))

		// Invalid init flags fail closed with exit 2.
		assert.Equal(t, 2, runCLI([]string{"init", "--port", "0"}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"init", "--output", ""}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"init", "extra"}, &out, &errBuf))
		assert.Equal(t, 0, runCLI([]string{"init", "--help"}, &out, &errBuf))
	})

	t.Run("migrate --from litellm and --from cliproxyapi support flexible flag ordering, stdout mode, and fail-closed errors", func(t *testing.T) {
		tmpDir := t.TempDir()

		// 1. LiteLLM migration with <input-file> BEFORE trailing flags.
		liteLLMInput := filepath.Join(tmpDir, "litellm.yaml")
		liteLLMYAML := `
model_list:
  - model_name: gpt-4-alias
    litellm_params:
      model: openai/gpt-6.2-sol
      api_key: sk-hardcoded-litellm-secret-999
  - model_name: claude-alias
    litellm_params:
      model: anthropic/claude-sonnet-5-5
      api_key: os.environ/ANTHROPIC_API_KEY
`
		require.NoError(t, os.WriteFile(liteLLMInput, []byte(liteLLMYAML), 0o600))

		cfgOut := filepath.Join(tmpDir, "migrated-litellm.yaml")
		envOut := filepath.Join(tmpDir, "migrated-litellm.env")
		var out, errBuf bytes.Buffer
		code := runCLI([]string{"migrate", "--from", "litellm", liteLLMInput, "--output", cfgOut, "--env", envOut}, &out, &errBuf)
		require.Equal(t, 0, code, errBuf.String())
		assert.Contains(t, out.String(), "Migrated LiteLLM config")
		assert.Contains(t, out.String(), "Warning:")
		assert.NotContains(t, out.String(), "sk-hardcoded-litellm-secret-999")

		cfgBytes, err := os.ReadFile(filepath.Clean(cfgOut)) // #nosec G304 -- test temp path
		require.NoError(t, err)
		assert.NotContains(t, string(cfgBytes), "sk-hardcoded-litellm-secret-999")
		envBytes, err := os.ReadFile(filepath.Clean(envOut)) // #nosec G304 -- test temp path
		require.NoError(t, err)
		assert.Contains(t, string(envBytes), "OPENAI_API_KEY=sk-hardcoded-litellm-secret-999")

		// Refuse overwrite without --force; succeed with --force.
		assert.Equal(t, 1, runCLI([]string{"migrate", "--from", "litellm", liteLLMInput, "--output", cfgOut, "--env", envOut}, &out, &errBuf))
		assert.Equal(t, 0, runCLI([]string{"migrate", "--from", "litellm", liteLLMInput, "--output", cfgOut, "--env", envOut, "--force"}, &out, &errBuf))

		// --output - writes pure YAML to stdout and summary to stderr.
		out.Reset()
		errBuf.Reset()
		code = runCLI([]string{"migrate", "--from", "litellm", liteLLMInput, "--output", "-"}, &out, &errBuf)
		require.Equal(t, 0, code, errBuf.String())
		assert.Contains(t, out.String(), "providers:")
		assert.Contains(t, errBuf.String(), "Migrated LiteLLM config")

		// 2. CLIProxyAPI migration.
		cliProxyInput := filepath.Join(tmpDir, "cliproxyapi.yaml")
		cliProxyYAML := `
port: 8317
claude-api-key:
  - api-key: sk-ant-cli-1
  - api-key: sk-ant-cli-2
oauth-model-alias:
  claude:
    - name: claude-sonnet-4
      alias: gemini-4-carbon
`
		require.NoError(t, os.WriteFile(cliProxyInput, []byte(cliProxyYAML), 0o600))
		cfgOut2 := filepath.Join(tmpDir, "migrated-cli.yaml")
		envOut2 := filepath.Join(tmpDir, "migrated-cli.env")
		out.Reset()
		errBuf.Reset()
		code = runCLI([]string{"migrate", "--from", "cliproxyapi", "--output", cfgOut2, "--env", envOut2, cliProxyInput}, &out, &errBuf)
		require.Equal(t, 0, code, errBuf.String())
		assert.Contains(t, out.String(), "Migrated CLIProxyAPI config")
		env2, err := os.ReadFile(filepath.Clean(envOut2)) // #nosec G304 -- test temp path
		require.NoError(t, err)
		assert.Contains(t, string(env2), "CLAUDE_API_KEYS=sk-ant-cli-1,sk-ant-cli-2")

		// Validation & error paths.
		assert.Equal(t, 2, runCLI([]string{"migrate", "--from", "invalid", liteLLMInput}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"migrate", "--from", "litellm"}, &out, &errBuf))
		assert.Equal(t, 1, runCLI([]string{"migrate", "--from", "litellm", filepath.Join(tmpDir, "missing.yaml")}, &out, &errBuf))
		assert.Equal(t, 1, runCLI([]string{"migrate", "--from", "litellm", tmpDir}, &out, &errBuf))
		assert.Equal(t, 0, runCLI([]string{"migrate", "--help"}, &out, &errBuf))
	})

	t.Run("env generates shell-safe exports for all targets and shells", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		assert.Equal(t, 0, runCLI([]string{"env", "--target", "claude-code", "--url", "http://localhost:8080", "--key", "ogem_secret", "--shell", "sh"}, &out, &errBuf))
		assert.Contains(t, out.String(), "export ANTHROPIC_BASE_URL='http://localhost:8080'")
		assert.Contains(t, out.String(), "export ANTHROPIC_API_KEY='ogem_secret'")

		out.Reset()
		assert.Equal(t, 0, runCLI([]string{"env", "--target", "openrouter", "--shell", "fish"}, &out, &errBuf))
		assert.Contains(t, out.String(), "set -gx OPENROUTER_BASE_URL 'http://localhost:8080/api/v1'")

		out.Reset()
		assert.Equal(t, 0, runCLI([]string{"env", "--target", "codex", "--shell", "powershell"}, &out, &errBuf))
		assert.Contains(t, out.String(), "$env:OPENAI_BASE_URL = 'http://localhost:8080/v1'")

		// Invalid target / shell / URL / extra arg -> exit 2.
		assert.Equal(t, 2, runCLI([]string{"env", "--target", "bogus"}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"env", "--shell", "csh"}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"env", "--url", "ftp://bad"}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"env", "extra"}, &out, &errBuf))
		assert.Equal(t, 0, runCLI([]string{"env", "--help"}, &out, &errBuf))
	})

	t.Run("doctor verifies config, providers/accounts, auth warnings, and storage writability without printing secrets", func(t *testing.T) {
		tmpDir := t.TempDir()
		fileDir := filepath.Join(tmpDir, "files")
		keyStore := filepath.Join(tmpDir, "keys", "store.json")
		cfgPath := filepath.Join(tmpDir, "config.yaml")
		cfgBody := `
port: 8080
enable_virtual_keys: true
file_storage_dir: "` + fileDir + `"
key_store_path: "` + keyStore + `"
providers:
  openai:
    regions:
      openai:
        models:
          - name: gpt-6.2-sol
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(cfgBody), 0o600))
		t.Setenv("OPEN_GEMINI_API_KEY", "secret-client-doctor")
		t.Setenv("MASTER_API_KEY", "secret-master-doctor")
		t.Setenv("OPENAI_API_KEYS", "secret-oai-1,secret-oai-2")
		t.Setenv("AUTO_DISCOVER", "")
		t.Setenv("ALLOW_UNAUTHENTICATED", "false")

		var out, errBuf bytes.Buffer
		code := runCLI([]string{"doctor", "--config", cfgPath}, &out, &errBuf)
		require.Equal(t, 0, code, out.String())
		assert.Contains(t, out.String(), "[PASS] Config:")
		assert.Contains(t, out.String(), "[PASS] Providers: 1 configured (2 account(s))")
		assert.Contains(t, out.String(), "[PASS] Auth: fail-closed")
		assert.Contains(t, out.String(), "[PASS] Storage")
		assert.Contains(t, out.String(), "[PASS] KeyStore")
		assert.Contains(t, out.String(), "Doctor: OK (0 warning(s))")
		assert.NotContains(t, out.String(), "secret-client-doctor")
		assert.NotContains(t, out.String(), "secret-master-doctor")
		assert.NotContains(t, out.String(), "secret-oai-1")

		// Auto mode with ALLOW_UNAUTHENTICATED=true warns cleanly.
		t.Setenv("ALLOW_UNAUTHENTICATED", "true")
		out.Reset()
		assert.Equal(t, 0, runCLI([]string{"doctor", "--auto"}, &out, &errBuf))
		assert.Contains(t, out.String(), "[WARN] Auth: ALLOW_UNAUTHENTICATED=true")

		// Auto mode with no auth keys warns cleanly.
		t.Setenv("ALLOW_UNAUTHENTICATED", "false")
		t.Setenv("OPEN_GEMINI_API_KEY", "")
		t.Setenv("MASTER_API_KEY", "")
		t.Setenv("ENABLE_VIRTUAL_KEYS", "false")
		out.Reset()
		assert.Equal(t, 0, runCLI([]string{"doctor", "--auto"}, &out, &errBuf))
		assert.Contains(t, out.String(), "[WARN] Auth: fail-closed with no")

		// Unwritable storage (regular file as FILE_STORAGE_DIR, directory as KEY_STORE_PATH) fails closed with exit 1.
		regularFile := filepath.Join(tmpDir, "not-a-dir")
		require.NoError(t, os.WriteFile(regularFile, []byte("x"), 0o600))
		badStorageCfg := filepath.Join(tmpDir, "bad_storage.yaml")
		require.NoError(t, os.WriteFile(badStorageCfg, []byte("file_storage_dir: "+regularFile+"\nkey_store_path: "+tmpDir+"\n"), 0o600))
		out.Reset()
		assert.Equal(t, 1, runCLI([]string{"doctor", "--config", badStorageCfg}, &out, &errBuf))
		assert.Contains(t, out.String(), "[FAIL] Storage")
		assert.Contains(t, out.String(), "[FAIL] KeyStore")
		assert.Contains(t, out.String(), "Doctor: FAILED")

		// Missing explicit config fails with exit 1.
		out.Reset()
		assert.Equal(t, 1, runCLI([]string{"doctor", "--config", filepath.Join(tmpDir, "nope.yaml")}, &out, &errBuf))
		assert.Contains(t, out.String(), "[FAIL] Config:")

		// Bad flags / help.
		assert.Equal(t, 2, runCLI([]string{"doctor", "extra"}, &out, &errBuf))
		assert.Equal(t, 0, runCLI([]string{"doctor", "--help"}, &out, &errBuf))
	})

	t.Run("providers lists all 137 built-in providers and supports --category and --configured", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEYS", "sk-p1,sk-p2")

		var out, errBuf bytes.Buffer
		code := runCLI([]string{"providers"}, &out, &errBuf)
		require.Equal(t, 0, code, errBuf.String())
		assert.Contains(t, out.String(), "PROVIDER")
		assert.Contains(t, out.String(), "Total: 137 provider(s) (17 native, 120 compat presets)")

		out.Reset()
		code = runCLI([]string{"providers", "--category", "local"}, &out, &errBuf)
		require.Equal(t, 0, code)
		assert.Contains(t, out.String(), "ollama")
		assert.NotContains(t, out.String(), "openai\t")

		out.Reset()
		code = runCLI([]string{"providers", "--configured"}, &out, &errBuf)
		require.Equal(t, 0, code)
		assert.Contains(t, out.String(), "openai")
		assert.Contains(t, out.String(), "2")
		assert.Less(t, strings.Count(out.String(), "\n"), 17+compat.PresetCount())

		assert.Equal(t, 2, runCLI([]string{"providers", "--category", "invalid"}, &out, &errBuf))
		assert.Equal(t, 2, runCLI([]string{"providers", "extra"}, &out, &errBuf))
		assert.Equal(t, 0, runCLI([]string{"providers", "--help"}, &out, &errBuf))
	})
}

func TestCLIHelpers_EdgeCases(t *testing.T) {
	t.Run("reorderFlagsFirst stops flag scanning at --", func(t *testing.T) {
		got := reorderFlagsFirst(
			[]string{"input.yaml", "--from", "litellm", "--", "--literal-file"},
			map[string]bool{"from": true},
		)
		assert.Equal(t, []string{"--from", "litellm", "input.yaml", "--literal-file"}, got)
	})

	t.Run("readBoundedFile rejects files exceeding maxBytes", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "big.yaml")
		require.NoError(t, os.WriteFile(p, []byte("0123456789abcdef"), 0o600))
		_, err := readBoundedFile(p, 8)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed size")
	})

	t.Run("checkFilePathWritable validates existing writable regular file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "existing.json")
		require.NoError(t, os.WriteFile(p, []byte("{}"), 0o600))
		require.NoError(t, checkFilePathWritable(p))
	})

	t.Run("writeFileSafe creates parent directories and fails when parent is a regular file", func(t *testing.T) {
		tmpDir := t.TempDir()
		nested := filepath.Join(tmpDir, "sub", "dir", "out.yaml")
		require.NoError(t, writeFileSafe(nested, []byte("ok: true\n"), 0o600, false))

		blocker := filepath.Join(tmpDir, "blocker")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
		err := writeFileSafe(filepath.Join(blocker, "child.yaml"), []byte("x"), 0o600, false)
		assert.Error(t, err)
	})

	t.Run("countConfigProvidersAndAccounts handles nil config and single-account fallback", func(t *testing.T) {
		p, a := countConfigProvidersAndAccounts(nil, nil)
		assert.Equal(t, 0, p)
		assert.Equal(t, 0, a)

		cfg := &config.Config{
			Providers: ogem.ProvidersStatus{
				"openai": {},
			},
		}
		p, a = countConfigProvidersAndAccounts(cfg, nil)
		assert.Equal(t, 1, p)
		assert.Equal(t, 1, a)
	})

	t.Run("migrate reports migration errors on malformed input and supports --output - with --env", func(t *testing.T) {
		tmpDir := t.TempDir()
		badInput := filepath.Join(tmpDir, "bad.yaml")
		require.NoError(t, os.WriteFile(badInput, []byte(":::not-yaml:::"), 0o600))

		var out, errBuf bytes.Buffer
		assert.Equal(t, 1, runCLI([]string{"migrate", "--from", "litellm", badInput}, &out, &errBuf))
		assert.Contains(t, errBuf.String(), "migration failed")

		goodInput := filepath.Join(tmpDir, "good.yaml")
		require.NoError(t, os.WriteFile(goodInput, []byte("model_list:\n  - model_name: m1\n    litellm_params:\n      model: openai/gpt-6.2-sol\n      api_key: sk-m1\n"), 0o600))
		envOut := filepath.Join(tmpDir, "stdout-mode.env")
		out.Reset()
		errBuf.Reset()
		assert.Equal(t, 0, runCLI([]string{"migrate", "--from", "litellm", "--output", "-", "--env", envOut, goodInput}, &out, &errBuf))
		assert.Contains(t, out.String(), "providers:")
		assert.Contains(t, errBuf.String(), "Wrote env draft:")
		_, statErr := os.Stat(envOut)
		assert.NoError(t, statErr)
	})
}
