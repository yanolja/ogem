package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/migrate"
)

const helperEnvFlag = "GO_WANT_OGEM_RUN_HELPER"

type runProbeReport struct {
	Env                map[string]string `json:"env"`
	EnvPresent         map[string]bool   `json:"env_present"`
	HealthzStatus      int               `json:"healthz_status"`
	ModelsUnauthStatus int               `json:"models_unauth_status"`
	ModelsAuthStatus   int               `json:"models_auth_status"`
	ModelsAuthBody     string            `json:"models_auth_body"`
	OpenRouterStatus   int               `json:"openrouter_status"`
	GeminiStatus       int               `json:"gemini_status"`
	AnthropicStatus    int               `json:"anthropic_status"`
}

func helperArgsAfterDoubleDash(args []string) []string {
	for i, arg := range args {
		if arg == "--" {
			return args[i+1:]
		}
	}
	return nil
}

// TestOgemRunHelperProcess acts as a portable self-re-exec child binary for
// end-to-end `ogem run` tests (zero external binary dependencies).
func TestOgemRunHelperProcess(t *testing.T) {
	if os.Getenv(helperEnvFlag) != "1" {
		return
	}

	args := helperArgsAfterDoubleDash(os.Args)
	if len(args) == 0 {
		_, _ = fmt.Fprintln(os.Stderr, "helper: missing mode")
		os.Exit(99)
	}

	switch args[0] {
	case "probe-all":
		os.Exit(runHelperProbeAll())
	case "dump-env":
		os.Exit(runHelperDumpEnv())
	case "exit-42":
		os.Exit(42)
	case "echo-stdin":
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "helper stdin error: %v\n", err)
			os.Exit(98)
		}
		_, _ = os.Stdout.Write(data)
		os.Exit(0)
	case "wait-signal":
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, os.Interrupt)
		_, _ = fmt.Fprintln(os.Stdout, "READY")
		select {
		case sig := <-sigCh:
			_, _ = fmt.Fprintf(os.Stdout, "SIGNAL:%s\n", sig.String())
			os.Exit(0)
		case <-time.After(5 * time.Second):
			_, _ = fmt.Fprintln(os.Stderr, "helper timed out waiting for signal")
			os.Exit(97)
		}
	case "wait-kill":
		_, _ = fmt.Fprintln(os.Stdout, "READY")
		time.Sleep(10 * time.Second)
		os.Exit(0)
	default:
		_, _ = fmt.Fprintf(os.Stderr, "helper: unknown mode %q\n", args[0])
		os.Exit(96)
	}
}

func runHelperProbeAll() int {
	client := &http.Client{Timeout: 5 * time.Second}
	keys := []string{
		"OGEM_BASE_URL",
		"OGEM_API_KEY",
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"OPENAI_BASE_URL",
		"OPENAI_API_KEY",
		"GOOGLE_GEMINI_BASE_URL",
		"GEMINI_API_KEY",
		"OPENROUTER_BASE_URL",
		"OPENROUTER_API_KEY",
	}

	report := runProbeReport{
		Env:        make(map[string]string, len(keys)),
		EnvPresent: make(map[string]bool, len(keys)),
	}
	for _, k := range keys {
		val, ok := os.LookupEnv(k)
		report.Env[k] = val
		report.EnvPresent[k] = ok
	}

	baseURL := report.Env["OGEM_BASE_URL"]
	apiKey := report.Env["OGEM_API_KEY"]

	doReq := func(method, rawURL, body string, headers map[string]string) (int, string, error) {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(context.Background(), method, rawURL, r)
		if err != nil {
			return 0, "", err
		}
		for hk, hv := range headers {
			req.Header.Set(hk, hv)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		b, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return resp.StatusCode, "", readErr
		}
		return resp.StatusCode, string(b), nil
	}

	var err error
	if report.HealthzStatus, _, err = doReq(http.MethodGet, baseURL+"/healthz", "", nil); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "healthz failed: %v\n", err)
		return 91
	}
	if report.ModelsUnauthStatus, _, err = doReq(http.MethodGet, baseURL+"/v1/models", "", nil); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "unauth models failed: %v\n", err)
		return 92
	}
	if report.ModelsAuthStatus, report.ModelsAuthBody, err = doReq(http.MethodGet, baseURL+"/v1/models", "", map[string]string{
		"Authorization": "Bearer " + apiKey,
	}); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "auth models failed: %v\n", err)
		return 93
	}
	if report.OpenRouterStatus, _, err = doReq(http.MethodGet, report.Env["OPENROUTER_BASE_URL"]+"/models", "", map[string]string{
		"Authorization": "Bearer " + report.Env["OPENROUTER_API_KEY"],
	}); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "openrouter models failed: %v\n", err)
		return 94
	}
	if report.GeminiStatus, _, err = doReq(http.MethodGet, report.Env["GOOGLE_GEMINI_BASE_URL"]+"/v1beta/models", "", map[string]string{
		"x-goog-api-key": report.Env["GEMINI_API_KEY"],
	}); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "gemini models failed: %v\n", err)
		return 95
	}
	if report.AnthropicStatus, _, err = doReq(
		http.MethodPost,
		report.Env["ANTHROPIC_BASE_URL"]+"/v1/messages/count_tokens",
		`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hello"}]}`,
		map[string]string{
			"x-api-key":    report.Env["ANTHROPIC_API_KEY"],
			"Content-Type": "application/json",
		},
	); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "anthropic count_tokens failed: %v\n", err)
		return 96
	}

	enc := json.NewEncoder(os.Stdout)
	if err := enc.Encode(report); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "encode report failed: %v\n", err)
		return 90
	}
	return 0
}

func runHelperDumpEnv() int {
	keys := []string{
		"OGEM_BASE_URL",
		"OGEM_API_KEY",
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"OPENAI_BASE_URL",
		"OPENAI_API_KEY",
		"GOOGLE_GEMINI_BASE_URL",
		"GEMINI_API_KEY",
		"OPENROUTER_BASE_URL",
		"OPENROUTER_API_KEY",
		"KEEP_ME_SENTINEL",
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			out[k] = v
		}
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "encode env failed: %v\n", err)
		return 90
	}
	return 0
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	require.NoError(t, os.Unsetenv(key))
}

func TestOgemRun_EndToEndLiveEphemeralProxy(t *testing.T) {
	t.Setenv(helperEnvFlag, "1")
	unsetEnv(t, "OPEN_GEMINI_API_KEY")
	unsetEnv(t, "ALLOW_UNAUTHENTICATED")
	t.Setenv("OPENAI_API_KEY", "sk-real-upstream-secret-must-not-reach-child")
	t.Setenv("OPENAI_BASE_URL", "https://stale-shell-openai.example/v1")
	t.Setenv("ANTHROPIC_BASE_URL", "https://stale-shell-anthropic.example")
	t.Setenv("KEEP_ME_SENTINEL", "preserved-value")

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{
		"run", "--auto", "--",
		os.Args[0], "-test.run=^TestOgemRunHelperProcess$", "--", "probe-all",
	}, &stdout, &stderr)

	require.Equal(t, 0, code, "stderr: %s", stderr.String())
	// Zero server log pollution on child stdout/stderr.
	assert.Empty(t, stderr.String(), "expected zero log pollution on stderr")

	var report runProbeReport
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &report), "stdout must contain only clean child JSON output, got: %q", stdout.String())

	baseURL := report.Env["OGEM_BASE_URL"]
	apiKey := report.Env["OGEM_API_KEY"]

	// All injected client URLs point at the live ephemeral loopback proxy.
	assert.True(t, strings.HasPrefix(baseURL, "http://127.0.0.1:"), "expected loopback URL, got %q", baseURL)
	assert.Equal(t, baseURL, report.Env["ANTHROPIC_BASE_URL"])
	assert.Equal(t, baseURL+"/v1", report.Env["OPENAI_BASE_URL"])
	assert.Equal(t, baseURL+"/api/v1", report.Env["OPENROUTER_BASE_URL"])
	assert.Equal(t, baseURL, report.Env["GOOGLE_GEMINI_BASE_URL"])

	// Ephemeral fail-closed session key replaces upstream OPENAI_API_KEY in child env.
	assert.True(t, strings.HasPrefix(apiKey, "ogem_run_"), "expected ephemeral ogem_run_ session key, got %q", apiKey)
	assert.Len(t, apiKey, len("ogem_run_")+64)
	assert.Equal(t, apiKey, report.Env["ANTHROPIC_API_KEY"])
	assert.Equal(t, apiKey, report.Env["ANTHROPIC_AUTH_TOKEN"])
	assert.Equal(t, apiKey, report.Env["OPENAI_API_KEY"])
	assert.Equal(t, apiKey, report.Env["GEMINI_API_KEY"])
	assert.Equal(t, apiKey, report.Env["OPENROUTER_API_KEY"])
	assert.NotContains(t, stdout.String(), "sk-real-upstream-secret-must-not-reach-child")

	// Live HTTP checks through ephemeral proxy succeeded & enforced fail-closed auth.
	assert.Equal(t, http.StatusOK, report.HealthzStatus)
	assert.Equal(t, http.StatusUnauthorized, report.ModelsUnauthStatus)
	assert.Equal(t, http.StatusOK, report.ModelsAuthStatus)
	assert.Contains(t, report.ModelsAuthBody, `"object":"list"`)
	assert.Equal(t, http.StatusOK, report.OpenRouterStatus)
	assert.Equal(t, http.StatusOK, report.GeminiStatus)
	assert.Equal(t, http.StatusOK, report.AnthropicStatus)

	// After `ogem run` exits, the ephemeral proxy listener must be closed cleanly.
	dialer := net.Dialer{Timeout: 200 * time.Millisecond}
	hostPort := strings.TrimPrefix(baseURL, "http://")
	conn, dialErr := dialer.Dial("tcp", hostPort)
	if conn != nil {
		_ = conn.Close()
	}
	assert.Error(t, dialErr, "ephemeral proxy listener %s should be closed after ogem run exits", hostPort)
}

func TestOgemRun_TargetFilteringAndNoDoubleDash(t *testing.T) {
	t.Setenv(helperEnvFlag, "1")
	unsetEnv(t, "OPEN_GEMINI_API_KEY")
	unsetEnv(t, "ALLOW_UNAUTHENTICATED")
	t.Setenv("ANTHROPIC_BASE_URL", "https://old.anthropic.example")
	unsetEnv(t, "OPENAI_BASE_URL")
	unsetEnv(t, "OPENROUTER_BASE_URL")
	unsetEnv(t, "GOOGLE_GEMINI_BASE_URL")
	t.Setenv("KEEP_ME_SENTINEL", "still-here")

	// Without `--`: flags stop at first non-flag arg (os.Args[0]).
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{
		"run", "--auto", "--target", "claude-code",
		os.Args[0], "-test.run=^TestOgemRunHelperProcess$", "--", "dump-env",
	}, &stdout, &stderr)

	require.Equal(t, 0, code, "stderr: %s", stderr.String())
	assert.Empty(t, stderr.String())

	var envMap map[string]string
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envMap))

	baseURL := envMap["OGEM_BASE_URL"]
	assert.True(t, strings.HasPrefix(baseURL, "http://127.0.0.1:"))
	assert.Equal(t, baseURL, envMap["ANTHROPIC_BASE_URL"])
	assert.True(t, strings.HasPrefix(envMap["OGEM_API_KEY"], "ogem_run_"))
	assert.Equal(t, envMap["OGEM_API_KEY"], envMap["ANTHROPIC_API_KEY"])
	assert.Equal(t, envMap["OGEM_API_KEY"], envMap["ANTHROPIC_AUTH_TOKEN"])

	// Non-selected targets must NOT be injected.
	_, hasOpenAI := envMap["OPENAI_BASE_URL"]
	_, hasOpenRouter := envMap["OPENROUTER_BASE_URL"]
	_, hasGemini := envMap["GOOGLE_GEMINI_BASE_URL"]
	assert.False(t, hasOpenAI)
	assert.False(t, hasOpenRouter)
	assert.False(t, hasGemini)
	assert.Equal(t, "still-here", envMap["KEEP_ME_SENTINEL"])
}

func TestOgemRun_ExplicitConfigKeyAndUnauthenticatedMode(t *testing.T) {
	t.Setenv(helperEnvFlag, "1")
	unsetEnv(t, "AUTO_DISCOVER")
	unsetEnv(t, "OPEN_GEMINI_API_KEY")
	unsetEnv(t, "ALLOW_UNAUTHENTICATED")

	t.Run("reuses configured OPEN_GEMINI_API_KEY from environment", func(t *testing.T) {
		t.Setenv("OPEN_GEMINI_API_KEY", "  ogem_configured_session_key  ")
		tmpDir := t.TempDir()
		cfgPath := filepath.Join(tmpDir, "run.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`
port: 8080
retry_interval: "1m"
ping_interval: "0"
`), 0o600))

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{
			"run", "--config", cfgPath, "--listen", "  ", "--",
			os.Args[0], "-test.run=^TestOgemRunHelperProcess$", "--", "probe-all",
		}, &stdout, &stderr)
		require.Equal(t, 0, code, "stderr: %s", stderr.String())
		assert.Empty(t, stderr.String())

		var report runProbeReport
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
		assert.Equal(t, "ogem_configured_session_key", report.Env["OGEM_API_KEY"])
		assert.Equal(t, http.StatusUnauthorized, report.ModelsUnauthStatus)
		assert.Equal(t, http.StatusOK, report.ModelsAuthStatus)
	})

	t.Run("allow_unauthenticated omits session key and permits unauthenticated requests", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgPath := filepath.Join(tmpDir, "unauth.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`
port: 8080
retry_interval: "1m"
ping_interval: "0"
allow_unauthenticated: true
`), 0o600))

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{
			"run", "--config", cfgPath, "--",
			os.Args[0], "-test.run=^TestOgemRunHelperProcess$", "--", "probe-all",
		}, &stdout, &stderr)
		require.Equal(t, 0, code, "stderr: %s", stderr.String())
		assert.Empty(t, stderr.String())

		var report runProbeReport
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
		assert.False(t, report.EnvPresent["OGEM_API_KEY"])
		assert.Equal(t, http.StatusOK, report.ModelsUnauthStatus)
	})
}

func TestOgemRun_ExitCodeStdinAndShellSubprocess(t *testing.T) {
	t.Setenv(helperEnvFlag, "1")
	t.Setenv("OPEN_GEMINI_API_KEY", "")
	t.Setenv("ALLOW_UNAUTHENTICATED", "false")

	t.Run("propagates exact non-zero child exit code 42", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{
			"run", "--auto", "--",
			os.Args[0], "-test.run=^TestOgemRunHelperProcess$", "--", "exit-42",
		}, &stdout, &stderr)
		assert.Equal(t, 42, code)
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
	})

	t.Run("wires stdin cleanly to child process", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cmdRun([]string{
			"--auto", "--",
			os.Args[0], "-test.run=^TestOgemRunHelperProcess$", "--", "echo-stdin",
		}, strings.NewReader("hello-from-stdin"), &stdout, &stderr)
		require.Equal(t, 0, code, "stderr: %s", stderr.String())
		assert.Equal(t, "hello-from-stdin", stdout.String())
		assert.Empty(t, stderr.String())
	})

	t.Run("runs /bin/sh subprocess with clean stdout/stderr and injected URLs", func(t *testing.T) {
		if _, err := exec.LookPath("/bin/sh"); err != nil {
			t.Skip("/bin/sh not available")
		}
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{
			"run", "--auto", "--",
			"/bin/sh", "-c", `printf '%s|%s|%s|%s|%s' "$OGEM_BASE_URL" "$ANTHROPIC_BASE_URL" "$OPENAI_BASE_URL" "$OPENROUTER_BASE_URL" "$GOOGLE_GEMINI_BASE_URL"`,
		}, &stdout, &stderr)
		require.Equal(t, 0, code, "stderr: %s", stderr.String())
		assert.Empty(t, stderr.String())

		parts := strings.Split(stdout.String(), "|")
		require.Len(t, parts, 5)
		baseURL := parts[0]
		assert.True(t, strings.HasPrefix(baseURL, "http://127.0.0.1:"))
		assert.Equal(t, baseURL, parts[1])
		assert.Equal(t, baseURL+"/v1", parts[2])
		assert.Equal(t, baseURL+"/api/v1", parts[3])
		assert.Equal(t, baseURL, parts[4])
	})
}

func TestOgemRun_FailClosedErrorsAndValidation(t *testing.T) {
	t.Setenv("AUTO_DISCOVER", "")

	t.Run("missing command returns exit 2", func(t *testing.T) {
		for _, args := range [][]string{
			{"run"},
			{"run", "--"},
			{"run", "--auto"},
			{"run", "--", "   "},
		} {
			var out, errBuf bytes.Buffer
			assert.Equal(t, 2, runCLI(args, &out, &errBuf), "args=%v", args)
			assert.Contains(t, errBuf.String(), "missing command to run")
			assert.Empty(t, out.String())
		}
	})

	t.Run("help returns exit 0 with run usage", func(t *testing.T) {
		for _, args := range [][]string{{"run", "--help"}, {"run", "-h"}} {
			var out, errBuf bytes.Buffer
			assert.Equal(t, 0, runCLI(args, &out, &errBuf))
			assert.Contains(t, out.String(), "ogem run [flags] -- <command> [args...]")
			assert.Contains(t, out.String(), "Run flags:")
		}
	})

	t.Run("invalid flags, target, and listen address return exit 2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		assert.Equal(t, 2, runCLI([]string{"run", "--unknown-flag", "--", "true"}, &out, &errBuf))

		errBuf.Reset()
		assert.Equal(t, 2, runCLI([]string{"run", "--target", "bogus", "--", "true"}, &out, &errBuf))
		assert.Contains(t, errBuf.String(), "unknown client target")

		errBuf.Reset()
		assert.Equal(t, 2, runCLI([]string{"run", "--listen", "not-a-host-port", "--", "true"}, &out, &errBuf))
		assert.Contains(t, errBuf.String(), "invalid --listen")

		errBuf.Reset()
		assert.Equal(t, 2, runCLI([]string{"run", "--listen", "127.0.0.1:", "--", "true"}, &out, &errBuf))
		assert.Contains(t, errBuf.String(), "invalid --listen")
	})

	t.Run("nonexistent command returns exit 127", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runCLI([]string{"run", "--auto", "--", "ogem-definitely-nonexistent-binary-xyz-999"}, &out, &errBuf)
		assert.Equal(t, 127, code)
		assert.Contains(t, errBuf.String(), "command not found")
		assert.Empty(t, out.String())
	})

	t.Run("missing explicit config returns exit 1", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runCLI([]string{"run", "--config", filepath.Join(t.TempDir(), "missing.yaml"), "--", os.Args[0]}, &out, &errBuf)
		assert.Equal(t, 1, code)
		assert.Contains(t, errBuf.String(), "failed to load config")
	})

	t.Run("invalid gateway build config returns exit 1", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "bad.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("retry_interval: \"not-a-duration\"\n"), 0o600))

		var out, errBuf bytes.Buffer
		code := runCLI([]string{"run", "--config", cfgPath, "--", os.Args[0]}, &out, &errBuf)
		assert.Equal(t, 1, code)
		assert.Contains(t, errBuf.String(), "failed to initialize ephemeral gateway")
	})

	t.Run("listen bind conflict fails cleanly with exit 1", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		var out, errBuf bytes.Buffer
		code := runCLI([]string{"run", "--auto", "--listen", ln.Addr().String(), "--", os.Args[0]}, &out, &errBuf)
		assert.Equal(t, 1, code)
		assert.Contains(t, errBuf.String(), "failed to start ephemeral gateway")
	})

	t.Run("rejects multiline OPEN_GEMINI_API_KEY during client env build", func(t *testing.T) {
		t.Setenv("OPEN_GEMINI_API_KEY", "bad\ninjected-key")
		var out, errBuf bytes.Buffer
		code := runCLI([]string{"run", "--auto", "--", os.Args[0]}, &out, &errBuf)
		assert.Equal(t, 1, code)
		assert.Contains(t, errBuf.String(), "failed to build client environment")
	})

	t.Run("executable with missing interpreter fails cmd.Start cleanly with exit 1", func(t *testing.T) {
		unsetEnv(t, "OPEN_GEMINI_API_KEY")
		scriptPath := filepath.Join(t.TempDir(), "broken-shebang.sh")
		require.NoError(t, os.WriteFile(scriptPath, []byte("#!/nonexistent/ogem-missing-interpreter\necho hi\n"), 0o700)) // #nosec G306 -- test executable script

		var out, errBuf bytes.Buffer
		code := runCLI([]string{"run", "--auto", "--", scriptPath}, &out, &errBuf)
		assert.Equal(t, 1, code)
		assert.Contains(t, errBuf.String(), "failed to start")
	})

	t.Run("canceled context and nil writers are handled safely", func(t *testing.T) {
		assert.Equal(t, 2, cmdRunContext(nil, nil, nil, nil, nil)) //nolint:staticcheck // intentional nil-ctx defensive test

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		var out, errBuf bytes.Buffer
		code := cmdRunContext(canceledCtx, []string{"--auto", "--", os.Args[0]}, nil, &out, &errBuf)
		assert.Equal(t, 1, code)
		assert.Contains(t, errBuf.String(), "failed to start ephemeral gateway")
	})
}

func TestMergeEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"OPENAI_BASE_URL=https://old-1.example/v1",
		"OPENAI_BASE_URL=https://old-2.example/v1",
		"OPENAI_API_KEY=sk-upstream-secret",
		"HOME=/home/dev",
		"MALFORMED_NO_EQUALS",
	}
	baseSnapshot := append([]string(nil), base...)

	overrides := []migrate.EnvVar{
		{Name: "", Value: "ignored"},
		{Name: "OGEM_BASE_URL", Value: "http://127.0.0.1:12345"},
		{Name: "OPENAI_BASE_URL", Value: "http://127.0.0.1:12345/v1"},
		{Name: "OPENAI_API_KEY", Value: "first-value"},
		{Name: "OPENAI_API_KEY", Value: "ogem_run_final"},
	}

	merged := mergeEnv(base, overrides)

	// Input slice must never be mutated.
	assert.Equal(t, baseSnapshot, base)

	// Count occurrences of every key to guarantee zero duplicates for overridden keys.
	counts := make(map[string]int)
	values := make(map[string]string)
	for _, entry := range merged {
		if k, v, ok := strings.Cut(entry, "="); ok {
			counts[k]++
			values[k] = v
		}
	}

	assert.Equal(t, 1, counts["PATH"])
	assert.Equal(t, "/usr/bin:/bin", values["PATH"])
	assert.Equal(t, 1, counts["HOME"])
	assert.Equal(t, "/home/dev", values["HOME"])
	assert.Equal(t, 1, counts["OGEM_BASE_URL"])
	assert.Equal(t, "http://127.0.0.1:12345", values["OGEM_BASE_URL"])
	assert.Equal(t, 1, counts["OPENAI_BASE_URL"])
	assert.Equal(t, "http://127.0.0.1:12345/v1", values["OPENAI_BASE_URL"])
	assert.Equal(t, 1, counts["OPENAI_API_KEY"])
	assert.Equal(t, "ogem_run_final", values["OPENAI_API_KEY"])
	assert.Contains(t, merged, "MALFORMED_NO_EQUALS")
}

func TestResolveRunSessionKey(t *testing.T) {
	existingToken := "  test-session-val  "
	cfgStatic := &config.Config{OgemApiKey: existingToken}
	k, err := resolveRunSessionKey(cfgStatic)
	require.NoError(t, err)
	assert.Equal(t, "test-session-val", k)
	assert.Equal(t, "test-session-val", cfgStatic.OgemApiKey)

	cfgUnauth := &config.Config{AllowUnauthenticated: true}
	k, err = resolveRunSessionKey(cfgUnauth)
	require.NoError(t, err)
	assert.Empty(t, k)
	assert.Empty(t, cfgUnauth.OgemApiKey)

	cfgEphemeral := &config.Config{EnableVirtualKeys: true}
	k, err = resolveRunSessionKey(cfgEphemeral)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(k, "ogem_run_"))
	assert.Len(t, k, len("ogem_run_")+64)
	assert.Equal(t, k, cfgEphemeral.OgemApiKey)
}

func TestForwardChildSignalsAndExitCodeFromError(t *testing.T) {
	t.Run("forwardChildSignals handles nil process and closed channels safely", func(t *testing.T) {
		done := make(chan struct{})
		sigCh := make(chan os.Signal)
		forwardChildSignals(sigCh, done, nil)

		close(sigCh)
		forwardChildSignals(sigCh, done, &os.Process{Pid: -1})
	})

	t.Run("forwardChildSignals delivers SIGTERM to a running child process", func(t *testing.T) {
		t.Setenv(helperEnvFlag, "1")
		testBin, err := os.Executable()
		require.NoError(t, err)

		// #nosec G204 -- re-executing current test binary in controlled test
		cmd := exec.Command(testBin, "-test.run=^TestOgemRunHelperProcess$", "--", "wait-signal")
		cmd.Env = os.Environ()
		stdoutPipe, err := cmd.StdoutPipe()
		require.NoError(t, err)
		require.NoError(t, cmd.Start())

		readyBuf := make([]byte, 64)
		n, readErr := stdoutPipe.Read(readyBuf)
		require.NoError(t, readErr)
		require.Contains(t, string(readyBuf[:n]), "READY")

		sigCh := make(chan os.Signal, 1)
		done := make(chan struct{})
		fwdDone := make(chan struct{})
		go func() {
			defer close(fwdDone)
			forwardChildSignals(sigCh, done, cmd.Process)
		}()

		sigCh <- syscall.SIGTERM
		rest, _ := io.ReadAll(stdoutPipe)
		waitErr := cmd.Wait()
		close(done)
		<-fwdDone

		assert.NoError(t, waitErr)
		assert.Contains(t, string(rest), "SIGNAL:terminated")
	})

	t.Run("exitCodeFromError handles nil, signal kill, and generic errors", func(t *testing.T) {
		var errBuf bytes.Buffer
		assert.Equal(t, 0, exitCodeFromError(nil, &errBuf))
		assert.Empty(t, errBuf.String())

		assert.Equal(t, 1, exitCodeFromError(errors.New("exec broke"), &errBuf))
		assert.Contains(t, errBuf.String(), "exec broke")

		// Child killed by SIGKILL has ExitCode() == -1 -> mapped to 1.
		t.Setenv(helperEnvFlag, "1")
		testBin, err := os.Executable()
		require.NoError(t, err)
		// #nosec G204 -- re-executing current test binary in controlled test
		cmd := exec.Command(testBin, "-test.run=^TestOgemRunHelperProcess$", "--", "wait-kill")
		cmd.Env = os.Environ()
		stdoutPipe, err := cmd.StdoutPipe()
		require.NoError(t, err)
		require.NoError(t, cmd.Start())

		buf := make([]byte, 32)
		_, _ = stdoutPipe.Read(buf)
		require.NoError(t, cmd.Process.Kill())
		waitErr := cmd.Wait()
		require.Error(t, waitErr)

		errBuf.Reset()
		assert.Equal(t, 1, exitCodeFromError(waitErr, &errBuf))
		assert.Empty(t, errBuf.String())
	})
}
