package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/oauthpool"
)

func TestCmdLogin_FailsClearlyWhenPoolDisabled(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("port: 8080\noauth_pool:\n  enabled: false\n"), 0o600))

	var stdout, stderr bytes.Buffer
	code := cmdLogin([]string{"--config", cfgPath, "--status"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "oauth_pool.enabled is false")
	assert.Contains(t, stderr.String(), "--enable")
}

func TestCmdLogin_ValidationErrorsAndHelp(t *testing.T) {
	t.Run("missing action", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cmdLogin(nil, strings.NewReader(""), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr.String(), "specify a provider")
	})

	t.Run("mutually exclusive flags", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cmdLogin([]string{"--list", "--status"}, strings.NewReader(""), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr.String(), "mutually exclusive")
	})

	t.Run("invalid provider", func(t *testing.T) {
		storeDir := t.TempDir()
		var stdout, stderr bytes.Buffer
		code := cmdLogin([]string{"--store-dir", storeDir, "unknown-provider"}, strings.NewReader(""), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr.String(), "unsupported provider")
	})

	t.Run("help includes login and watch", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"help"}, &stdout, &stderr)
		assert.Equal(t, 0, code)
		assert.Contains(t, stdout.String(), "ogem login <provider>")
		assert.Contains(t, stdout.String(), "--watch")
	})
}

func TestCmdLogin_PKCEListStatusAndRemoveLifecycle(t *testing.T) {
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"cli-access-tok","refresh_token":"cli-refresh-tok","expires_in":3600,"token_type":"Bearer"}`))
		case "/oauth/userinfo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"email":"cli-user@example.com"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSrv.Close()

	dir := t.TempDir()
	storeDir := filepath.Join(dir, "oauth-store")
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := fmt.Sprintf(`port: 8080
oauth_pool:
  enabled: true
  store_dir: %q
  providers:
    claude:
      authorize_url: "%s/oauth/authorize"
      token_url: "%s/oauth/token"
      userinfo_url: "%s/oauth/userinfo"
`, storeDir, mockSrv.URL, mockSrv.URL, mockSrv.URL)
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgYAML), 0o600))

	// 1. Complete PKCE login non-interactively via --code (also tests positional provider before flags)
	var stdout, stderr bytes.Buffer
	code := cmdLogin(
		[]string{"claude", "--config", cfgPath, "--label", "primary-cli", "--code", "auth-code-123"},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())
	assert.Contains(t, stdout.String(), "Successfully authenticated claude account")
	assert.Contains(t, stdout.String(), "primary-cli")

	// 2. List accounts as JSON and capture ID
	stdout.Reset()
	stderr.Reset()
	code = cmdLogin([]string{"--config", cfgPath, "--list", "--json"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())

	var listResp struct {
		Enabled  bool                      `json:"enabled"`
		Count    int                       `json:"count"`
		Accounts []oauthpool.PublicAccount `json:"accounts"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &listResp))
	assert.True(t, listResp.Enabled)
	require.Equal(t, 1, listResp.Count)
	acctID := listResp.Accounts[0].ID
	assert.Equal(t, oauthpool.ProviderClaude, listResp.Accounts[0].Provider)
	assert.Equal(t, "primary-cli", listResp.Accounts[0].Label)
	assert.Equal(t, "cli-user@example.com", listResp.Accounts[0].Email)

	// 3. List accounts as human table
	stdout.Reset()
	stderr.Reset()
	code = cmdLogin([]string{"--config", cfgPath, "--list"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code)
	assert.Contains(t, stdout.String(), acctID)
	assert.Contains(t, stdout.String(), "cli-user@example.com")

	// 4. Status output (both JSON and text)
	stdout.Reset()
	stderr.Reset()
	code = cmdLogin([]string{"--config", cfgPath, "--status", "--json"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code)
	var statusResp oauthpool.PoolStatus
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &statusResp))
	assert.True(t, statusResp.Enabled)
	assert.Equal(t, 1, statusResp.TotalAccounts)
	assert.Equal(t, 1, statusResp.ActiveAccounts)

	stdout.Reset()
	stderr.Reset()
	code = cmdLogin([]string{"--config", cfgPath, "--status"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code)
	assert.Contains(t, stdout.String(), "OAuth Pool Status")
	assert.Contains(t, stdout.String(), "oauth-claude")

	// 5. Remove account & confirm empty list
	stdout.Reset()
	stderr.Reset()
	code = cmdLogin([]string{"--config", cfgPath, "--remove", acctID}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())
	assert.Contains(t, stdout.String(), "Removed OAuth account "+acctID)

	// Removing again should fail with exit 1
	stdout.Reset()
	stderr.Reset()
	code = cmdLogin([]string{"--config", cfgPath, "--remove", acctID}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "account not found")

	// 6. Interactive stdin paste fallback with --no-loopback and --enable over disabled config
	disabledCfgPath := filepath.Join(dir, "disabled.yaml")
	disabledYAML := fmt.Sprintf(`port: 8080
oauth_pool:
  enabled: false
  store_dir: %q
  providers:
    gemini:
      authorize_url: "%s/oauth/authorize"
      token_url: "%s/oauth/token"
      userinfo_url: "%s/oauth/userinfo"
`, storeDir, mockSrv.URL, mockSrv.URL, mockSrv.URL)
	require.NoError(t, os.WriteFile(disabledCfgPath, []byte(disabledYAML), 0o600))

	stdout.Reset()
	stderr.Reset()
	code = cmdLogin(
		[]string{"gemini", "--config", disabledCfgPath, "--enable", "--no-loopback"},
		strings.NewReader("pasted-code-xyz\n"),
		&stdout,
		&stderr,
	)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())
	assert.Contains(t, stdout.String(), "Successfully authenticated gemini account")
}

func TestCmdLogin_DeviceFlowCopilot(t *testing.T) {
	var pollCount atomic.Int32
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			_, _ = w.Write([]byte(`{"device_code":"dev-123","user_code":"ABCD-EFGH","verification_uri":"https://github.com/login/device","expires_in":600,"interval":1}`))
		case "/login/oauth/access_token":
			n := pollCount.Add(1)
			switch n {
			case 1:
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
			case 2:
				_, _ = w.Write([]byte(`{"error":"slow_down"}`))
			default:
				_, _ = w.Write([]byte(`{"access_token":"ghu_copilot_oauth_token","token_type":"bearer","scope":"read:user"}`))
			}
		case "/copilot_internal/v2/token":
			_, _ = fmt.Fprintf(w, `{"token":"copilot-jwt-token","expires_at":%d}`, time.Now().Add(30*time.Minute).Unix())
		case "/user":
			_, _ = w.Write([]byte(`{"email":"copilot-dev@example.com"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSrv.Close()

	origSleep := loginSleep
	loginSleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	t.Cleanup(func() { loginSleep = origSleep })

	dir := t.TempDir()
	storeDir := filepath.Join(dir, "copilot-store")
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := fmt.Sprintf(`port: 8080
oauth_pool:
  enabled: true
  store_dir: %q
  providers:
    copilot:
      device_code_url: "%s/login/device/code"
      token_url: "%s/login/oauth/access_token"
      copilot_token_url: "%s/copilot_internal/v2/token"
      userinfo_url: "%s/user"
`, storeDir, mockSrv.URL, mockSrv.URL, mockSrv.URL, mockSrv.URL)
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgYAML), 0o600))

	var stdout, stderr bytes.Buffer
	code := cmdLogin([]string{"copilot", "--config", cfgPath, "--label", "work-copilot"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())
	assert.Contains(t, stdout.String(), "User Code: ABCD-EFGH")
	assert.Contains(t, stdout.String(), "Successfully authenticated copilot account")
	assert.Contains(t, stdout.String(), "copilot-dev@example.com")
	assert.Equal(t, int32(3), pollCount.Load())
}

func TestCmdServe_WatchFlagForwarded(t *testing.T) {
	origRunner := serveRunner
	var captured serveOptions
	serveRunner = func(opts serveOptions, _ *zap.SugaredLogger) error {
		captured = opts
		return nil
	}
	t.Cleanup(func() { serveRunner = origRunner })

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"serve", "--config", "custom.yaml", "--watch", "--port", "9090"}, &stdout, &stderr)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())
	assert.Equal(t, "custom.yaml", captured.ConfigPath)
	assert.True(t, captured.Watch)
	assert.Equal(t, 9090, captured.Port)
}
