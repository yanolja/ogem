package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/gateway"
	"github.com/yanolja/ogem/openai"
)

func runOgemCLI(t testing.TB, sandbox *SandboxProxy, workDir string, extraEnv []string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// #nosec G204 -- invokes the freshly compiled local ogem binary with controlled test CLI args
	cmd := exec.CommandContext(ctx, compiledOgemBinary(t), args...)
	cmd.Dir = workDir
	cmd.Env = baseSubprocessEnv(t, sandbox, extraEnv)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// =============================================================================
// Gap 4 — Special Compat Presets (writer, assemblyai, voyage) & --detect-local
// =============================================================================

func TestSandboxE2E_SpecialCompatPresetsAndDetectLocal(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	const masterKey = "ogem-master-compat-local-e2e"

	// Part A: Special compat presets verifying non-standard wire behaviors
	cfgYAML := `
allow_unauthenticated: false
ping_interval: "0"
providers:
  writer:
    regions:
      writer:
        models:
          - name: "palmyra-x5"
            rate_key: "writer-palmyra"
            rpm: 500
            tpm: 1000000
  assemblyai:
    regions:
      assemblyai:
        models:
          - name: "default"
            rate_key: "assemblyai-default"
            rpm: 500
            tpm: 1000000
  voyage:
    regions:
      voyage:
        models:
          - name: "rerank-2.5"
            rate_key: "voyage-rerank"
            rpm: 500
            tpm: 1000000
`

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"WRITER_API_KEY=writer-sandbox-secret",
		"ASSEMBLYAI_API_KEY=aai-sandbox-raw-secret",
		"VOYAGE_API_KEY=voyage-sandbox-secret",
	})

	// 1. writer (api.writer.com): MUST POST to /v1/chat (NOT /v1/chat/completions) via withChatPath("/chat")
	status, _, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "writer/palmyra-x5",
		"messages": []map[string]any{{"role": "user", "content": "hello writer"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "writer-chat-path-ok:palmyra-x5")

	writerReqs := sandbox.RequestsForHost("api.writer.com")
	require.Len(t, writerReqs, 1)
	assert.Equal(t, "/v1/chat", writerReqs[0].Path, "writer compat preset must POST to /v1/chat")
	assert.Equal(t, "Bearer writer-sandbox-secret", writerReqs[0].Headers.Get("Authorization"))

	// 2. assemblyai (llm-gateway.assemblyai.com): MUST send raw Authorization header (NO Bearer prefix!)
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "assemblyai/default",
		"messages": []map[string]any{{"role": "user", "content": "hello assemblyai"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "assemblyai-raw-auth-ok:default")

	aaiReqs := sandbox.RequestsForHost("llm-gateway.assemblyai.com")
	require.Len(t, aaiReqs, 1)
	assert.Equal(t, "aai-sandbox-raw-secret", aaiReqs[0].Headers.Get("Authorization"), "assemblyai must send raw Authorization without Bearer prefix")

	// 3. voyage (api.voyageai.com): MUST send top_k (NOT top_n) on /v1/rerank via withRerankTopK()
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/rerank", bearerHdr(masterKey), map[string]any{
		"model":     "voyage/rerank-2.5",
		"query":     "distributed cache",
		"documents": []string{"first doc", "second doc"},
		"top_n":     2,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "0.95")

	voyageReqs := sandbox.RequestsForHost("api.voyageai.com")
	require.Len(t, voyageReqs, 1)
	assert.Equal(t, "/v1/rerank", voyageReqs[0].Path)
	voyageBody := decodeJSONMap(t, voyageReqs[0].Body)
	assert.Equal(t, float64(2), voyageBody["top_k"], "voyage rerank must serialize top_k")
	assert.NotContains(t, voyageBody, "top_n", "voyage rerank must NOT serialize top_n")

	inst.Stop(t)

	// Part B: Local inference auto-detection (--auto --detect-local) with mock Ollama server (zero config.yaml)
	mockOllama := newMockOllamaServer(t)
	localInst := startSandboxedOgemWithArgs(t, sandbox, "", []string{"--auto", "--detect-local"}, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"OLLAMA_BASE_URL=" + mockOllama.URL + "/v1",
	})

	status, _, raw = localInst.doRequest(t, http.MethodGet, "/v1/models", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "llama4-local:8b", "--detect-local must discover Ollama /api/tags models")

	status, _, raw = localInst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "llama4-local:8b",
		"messages": []map[string]any{{"role": "user", "content": "hello local ollama"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "ollama-local-ok:llama4-local:8b")

	localInst.Stop(t)
	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// Gap 5 (Part 1) — All CLI Subcommands on Real Compiled Binary
// =============================================================================

func TestSandboxE2E_CLISubcommands(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	workDir := t.TempDir()

	// 1. ogem version
	out, err := runOgemCLI(t, sandbox, workDir, nil, "version")
	require.NoError(t, err, out)
	assert.Contains(t, out, "ogem ")
	assert.Contains(t, out, "go1.")

	// 2. ogem providers & ogem providers --category enterprise
	out, err = runOgemCLI(t, sandbox, workDir, nil, "providers")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Total: 137 provider(s) (17 native, 120 compat presets)")

	out, err = runOgemCLI(t, sandbox, workDir, nil, "providers", "--category", "enterprise")
	require.NoError(t, err, out)
	assert.Contains(t, out, "vertex")
	assert.Contains(t, out, "bedrock")
	assert.Contains(t, out, "cloudflare")

	// 3. ogem init (--output, --env, file modes 0644/0600, refuse overwrite without --force, succeed with --force)
	initDir := t.TempDir()
	initCfgPath := filepath.Join(initDir, "config.yaml")
	initEnvPath := filepath.Join(initDir, ".env")

	out, err = runOgemCLI(t, sandbox, initDir, []string{"OPENAI_API_KEY=sk-init-detect-1"}, "init", "--output", initCfgPath, "--env", initEnvPath)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Initialized ogem starter files")

	cfgInfo, err := os.Stat(initCfgPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), cfgInfo.Mode().Perm(), "config.yaml must be 0644")

	envInfo, err := os.Stat(initEnvPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), envInfo.Mode().Perm(), ".env must be 0600")

	// #nosec G304 -- reading test-generated file inside t.TempDir()
	initCfgBytes, err := os.ReadFile(initCfgPath)
	require.NoError(t, err)
	assert.NotContains(t, string(initCfgBytes), "sk-init-detect-1", "init config.yaml must remain secret-free")

	// Refuse overwrite without --force
	out, err = runOgemCLI(t, sandbox, initDir, nil, "init", "--output", initCfgPath, "--env", initEnvPath)
	require.Error(t, err, "init without --force must refuse overwriting existing files")
	assert.Contains(t, out, "--force")

	// Succeed with --force
	out, err = runOgemCLI(t, sandbox, initDir, []string{"OPENAI_API_KEY=sk-init-detect-1"}, "init", "--output", initCfgPath, "--env", initEnvPath, "--force")
	require.NoError(t, err, out)

	// 4. ogem doctor --config <tmp>/config.yaml
	out, err = runOgemCLI(t, sandbox, initDir, []string{
		"OPEN_GEMINI_API_KEY=ogem-doctor-key",
		"OPENAI_API_KEY=sk-doctor-openai",
	}, "doctor", "--config", initCfgPath)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Doctor: OK")

	// 5. ogem env (--target claude-code --shell sh, --target openrouter --shell fish)
	out, err = runOgemCLI(t, sandbox, workDir, nil, "env", "--target", "claude-code", "--shell", "sh", "--url", "http://127.0.0.1:8080", "--key", "ogem-test-token")
	require.NoError(t, err, out)
	assert.Contains(t, out, "export ANTHROPIC_BASE_URL='http://127.0.0.1:8080'")
	assert.Contains(t, out, "export ANTHROPIC_API_KEY='ogem-test-token'")

	out, err = runOgemCLI(t, sandbox, workDir, nil, "env", "--target", "openrouter", "--shell", "fish", "--url", "http://127.0.0.1:8080", "--key", "ogem-fish-token")
	require.NoError(t, err, out)
	assert.Contains(t, out, "set -gx OPENROUTER_BASE_URL 'http://127.0.0.1:8080/api/v1'")
	assert.Contains(t, out, "set -gx OPENROUTER_API_KEY 'ogem-fish-token'")

	// 6. ogem migrate --from litellm <sample> -> zero secret leaks + live boot & serve!
	const (
		litellmOpenAIInputVal = "sk-litellm-literal-openai-999"
		litellmMasterInputVal = "ogem-litellm-literal-master-888"
	)
	migDir := t.TempDir()
	litellmInPath := filepath.Join(migDir, "litellm.yaml")
	litellmOutCfg := filepath.Join(migDir, "ogem-litellm.yaml")
	litellmOutEnv := filepath.Join(migDir, "ogem-litellm.env")

	litellmSample := `
model_list:
  - model_name: smart-gpt
    litellm_params:
      model: openai/gpt-6.2-sol
      api_key: ` + litellmOpenAIInputVal + `
      rpm: 1000
      tpm: 1000000
general_settings:
  master_key: ` + litellmMasterInputVal + `
`
	require.NoError(t, os.WriteFile(litellmInPath, []byte(litellmSample), 0o600))

	out, err = runOgemCLI(t, sandbox, migDir, nil, "migrate", "--from", "litellm", litellmInPath, "--output", litellmOutCfg, "--env", litellmOutEnv)
	require.NoError(t, err, out)

	// #nosec G304 -- reading test-generated migrated config inside t.TempDir()
	litellmCfgBytes, err := os.ReadFile(litellmOutCfg)
	require.NoError(t, err)
	assert.NotContains(t, string(litellmCfgBytes), litellmOpenAIInputVal, "migrated LiteLLM YAML must NEVER leak raw OpenAI key")
	assert.NotContains(t, string(litellmCfgBytes), litellmMasterInputVal, "migrated LiteLLM YAML must NEVER leak raw master key")

	litellmEnvInfo, err := os.Stat(litellmOutEnv)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), litellmEnvInfo.Mode().Perm())

	// Boot real compiled ogem binary using the migrated LiteLLM config!
	litellmInst := startSandboxedOgemFromConfigPath(t, sandbox, litellmOutCfg, []string{
		"OPEN_GEMINI_API_KEY=ogem-mig-litellm-key",
		"MASTER_API_KEY=ogem-mig-litellm-key",
		"OPENAI_API_KEY=sk-openai-migrated-litellm",
	})
	status, _, raw := litellmInst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr("ogem-mig-litellm-key"), map[string]any{
		"model":    "smart-gpt",
		"messages": []map[string]any{{"role": "user", "content": "migrated litellm live check"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "openai-ok:gpt-6.2-sol")
	litellmInst.Stop(t)

	// 7. ogem migrate --from cliproxyapi <sample> -> zero secret leaks + live boot & serve!
	const (
		cliProxyGWInputVal     = "ogem-cliproxy-gw-777"
		cliProxyOpenAIInputVal = "sk-cliproxy-openai-666"
	)
	cliProxyInPath := filepath.Join(migDir, "cliproxy.yaml")
	cliProxyOutCfg := filepath.Join(migDir, "ogem-cliproxy.yaml")
	cliProxyOutEnv := filepath.Join(migDir, "ogem-cliproxy.env")

	cliProxySample := `
host: 127.0.0.1
port: 8317
api-keys:
  - ` + cliProxyGWInputVal + `
openai-api-key:
  - api-key: ` + cliProxyOpenAIInputVal + `
    models:
      - name: gpt-6.2-sol
        alias: codex-fast
`
	require.NoError(t, os.WriteFile(cliProxyInPath, []byte(cliProxySample), 0o600))

	out, err = runOgemCLI(t, sandbox, migDir, nil, "migrate", "--from", "cliproxyapi", cliProxyInPath, "--output", cliProxyOutCfg, "--env", cliProxyOutEnv)
	require.NoError(t, err, out)

	// #nosec G304 -- reading test-generated migrated config inside t.TempDir()
	cliProxyCfgBytes, err := os.ReadFile(cliProxyOutCfg)
	require.NoError(t, err)
	assert.NotContains(t, string(cliProxyCfgBytes), cliProxyGWInputVal, "migrated CLIProxyAPI YAML must NEVER leak raw gateway key")
	assert.NotContains(t, string(cliProxyCfgBytes), cliProxyOpenAIInputVal, "migrated CLIProxyAPI YAML must NEVER leak raw OpenAI key")

	// Boot real compiled ogem binary using the migrated CLIProxyAPI config!
	cliProxyInst := startSandboxedOgemFromConfigPath(t, sandbox, cliProxyOutCfg, []string{
		"OPEN_GEMINI_API_KEY=ogem-mig-cliproxy-key",
		"OPENAI_API_KEY=sk-openai-migrated-cliproxy",
	})
	status, _, raw = cliProxyInst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr("ogem-mig-cliproxy-key"), map[string]any{
		"model":    "codex-fast",
		"messages": []map[string]any{{"role": "user", "content": "migrated cliproxy live check"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "openai-ok:gpt-6.2-sol")
	cliProxyInst.Stop(t)

	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// Gap 5 (Part 2) — Embeddable In-Process Go SDK (gateway.NewBuilder())
// Mode A (Zero-socket Go), Mode B (Zero-socket HTTP), Mode C (Embedded TCP)
// =============================================================================

func TestSandboxE2E_EmbeddableGatewaySDK(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	t.Setenv("HTTPS_PROXY", sandbox.ProxyURL())
	t.Setenv("HTTP_PROXY", sandbox.ProxyURL())
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("SSL_CERT_FILE", sandbox.CAFile())

	const (
		masterKey = "ogem-sdk-sandbox-key"
		openaiKey = "sk-openai-sdk-sandbox"
		claudeKey = "sk-ant-sdk-sandbox"
	)

	cfg := &config.Config{
		OgemApiKey:           masterKey,
		AllowUnauthenticated: false,
		PingInterval:         "0",
		RetryInterval:        "1m",
		FileStorageDir:       t.TempDir(),
		OpenAiApiKey:         openaiKey,
		ClaudeApiKey:         claudeKey,
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{
								Name:                 "gpt-6.2-sol",
								RateKey:              "gpt-6.2-sol",
								MaxRequestsPerMinute: 1000,
								MaxTokensPerMinute:   1000000,
							},
						},
					},
				},
			},
			"claude": {
				Regions: map[string]*ogem.RegionStatus{
					"claude": {
						Models: []*ogem.SupportedModel{
							{
								Name:                 "claude-opus-5-5",
								RateKey:              "claude-opus-5-5",
								MaxRequestsPerMinute: 1000,
								MaxTokensPerMinute:   1000000,
							},
						},
					},
				},
			},
		},
	}

	ctx := context.Background()
	gw, err := gateway.NewBuilder().
		WithConfig(cfg).
		WithListenAddr("127.0.0.1:0").
		WithDisablePingLoop(true).
		Build(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = gw.Close(shutdownCtx)
	})

	// Zero listening sockets prior to Mode C Start()
	assert.Empty(t, gw.Addr(), "Modes A & B must NOT bind any listening socket")
	assert.Empty(t, gw.URL(), "Modes A & B must NOT bind any listening socket")

	// --- Mode A: Zero-socket direct Go API (sync + streaming) ---
	promptText := "hello sdk mode A"
	syncResp, err := gw.ChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: &promptText},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, syncResp)
	require.NotEmpty(t, syncResp.Choices)
	require.NotNil(t, syncResp.Choices[0].Message.Content)
	require.NotNil(t, syncResp.Choices[0].Message.Content.String)
	assert.Equal(t, "openai-ok:gpt-6.2-sol", *syncResp.Choices[0].Message.Content.String)

	streamTrue := true
	chunkCh, errCh := gw.ChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:  "gpt-6.2-sol",
		Stream: &streamTrue,
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: &openai.MessageContent{String: &promptText},
			},
		},
	})
	var streamedContent strings.Builder
	for chunk := range chunkCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				streamedContent.WriteString(*ch.Delta.Content)
			}
		}
	}
	for streamErr := range errCh {
		require.NoError(t, streamErr)
	}
	assert.Contains(t, streamedContent.String(), "openai-ok:gpt-6.2-sol")

	// --- Mode B: Zero-socket in-process HTTP client (/api/v1/chat/completions & /v1/messages sync + live SSE) ---
	inProcClient := gw.HTTPClient()
	require.NotNil(t, inProcClient)

	orBody, err := json.Marshal(map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "sdk mode B openrouter"}},
	})
	require.NoError(t, err)
	orReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://ogem.local/api/v1/chat/completions", bytes.NewReader(orBody))
	require.NoError(t, err)
	orReq.Header.Set("Authorization", "Bearer "+masterKey)
	orReq.Header.Set("Content-Type", "application/json")

	// #nosec G704 -- in-process zero-socket RoundTripper (no network egress)
	orResp, err := inProcClient.Do(orReq)
	require.NoError(t, err)
	orRaw, err := io.ReadAll(orResp.Body)
	require.NoError(t, orResp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, orResp.StatusCode, string(orRaw))
	assert.Contains(t, string(orRaw), "openai-ok:gpt-6.2-sol")

	// Mode B: /v1/messages sync
	anthSyncBody, err := json.Marshal(map[string]any{
		"model":      "claude-opus-5-5",
		"max_tokens": 128,
		"messages":   []map[string]any{{"role": "user", "content": "sdk mode B anthropic sync"}},
	})
	require.NoError(t, err)
	anthSyncReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://ogem.local/v1/messages", bytes.NewReader(anthSyncBody))
	require.NoError(t, err)
	anthSyncReq.Header.Set("x-api-key", masterKey)
	anthSyncReq.Header.Set("anthropic-version", "2023-06-01")
	anthSyncReq.Header.Set("Content-Type", "application/json")

	// #nosec G704 -- in-process zero-socket RoundTripper
	anthSyncResp, err := inProcClient.Do(anthSyncReq)
	require.NoError(t, err)
	anthSyncRaw, err := io.ReadAll(anthSyncResp.Body)
	require.NoError(t, anthSyncResp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, anthSyncResp.StatusCode, string(anthSyncRaw))
	assert.Contains(t, string(anthSyncRaw), "anthropic-sync-ok")

	// Mode B: /v1/messages live SSE streaming
	anthStreamBody, err := json.Marshal(map[string]any{
		"model":      "claude-opus-5-5",
		"max_tokens": 128,
		"stream":     true,
		"messages":   []map[string]any{{"role": "user", "content": "sdk mode B anthropic stream"}},
	})
	require.NoError(t, err)
	anthStreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://ogem.local/v1/messages", bytes.NewReader(anthStreamBody))
	require.NoError(t, err)
	anthStreamReq.Header.Set("x-api-key", masterKey)
	anthStreamReq.Header.Set("anthropic-version", "2023-06-01")
	anthStreamReq.Header.Set("Content-Type", "application/json")

	// #nosec G704 -- in-process zero-socket RoundTripper
	anthStreamResp, err := inProcClient.Do(anthStreamReq)
	require.NoError(t, err)
	anthStreamRaw, err := io.ReadAll(anthStreamResp.Body)
	require.NoError(t, anthStreamResp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, anthStreamResp.StatusCode, string(anthStreamRaw))
	assert.Contains(t, anthStreamResp.Header.Get("Content-Type"), "text/event-stream")
	assert.Contains(t, string(anthStreamRaw), "anthropic-stream-ok")
	assert.Contains(t, string(anthStreamRaw), "event: message_stop")

	// Still 0 listening sockets after Mode A & Mode B!
	assert.Empty(t, gw.Addr(), "Modes A & B must complete with zero listening sockets")

	// --- Mode C: Embedded loopback Start(ctx) -> real HTTP request -> Close(ctx) ---
	baseURL, err := gw.Start(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, baseURL)
	assert.Equal(t, baseURL, gw.URL())
	assert.NotEmpty(t, gw.Addr())

	tcpBody, err := json.Marshal(map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "sdk mode C tcp"}},
	})
	require.NoError(t, err)
	tcpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, gw.URL()+"/v1/chat/completions", bytes.NewReader(tcpBody))
	require.NoError(t, err)
	tcpReq.Header.Set("Authorization", "Bearer "+masterKey)
	tcpReq.Header.Set("Content-Type", "application/json")

	directClient := newDirectHTTPClient()
	// #nosec G704 -- embedded loopback test listener URL
	tcpResp, err := directClient.Do(tcpReq)
	require.NoError(t, err)
	tcpRaw, err := io.ReadAll(tcpResp.Body)
	require.NoError(t, tcpResp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, tcpResp.StatusCode, string(tcpRaw))
	assert.Contains(t, string(tcpRaw), "openai-ok:gpt-6.2-sol")

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	require.NoError(t, gw.Close(closeCtx))

	sandbox.AssertNoUnexpectedEgress(t)
}
