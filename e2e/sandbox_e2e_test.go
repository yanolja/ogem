package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	ogemBinaryOnce sync.Once
	ogemBinaryPath string
	ogemBinaryErr  error
	ogemBuildDir   string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if ogemBuildDir != "" {
		_ = os.RemoveAll(ogemBuildDir)
	}
	os.Exit(code)
}

func compiledOgemBinary(t testing.TB) string {
	t.Helper()
	ogemBinaryOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ogem-e2e-bin-*")
		if err != nil {
			ogemBinaryErr = fmt.Errorf("create temp build dir: %w", err)
			return
		}
		ogemBuildDir = dir
		binPath := filepath.Join(dir, "ogem")

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		// #nosec G204 -- compiles the local ../cmd/ package into an isolated test temp directory
		cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../cmd/")
		out, err := cmd.CombinedOutput()
		if err != nil {
			ogemBinaryErr = fmt.Errorf("go build ../cmd/ failed: %w\n%s", err, string(out))
			return
		}
		ogemBinaryPath = binPath
	})
	require.NoError(t, ogemBinaryErr)
	require.NotEmpty(t, ogemBinaryPath)
	return ogemBinaryPath
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type ogemInstance struct {
	baseURL    string
	port       int
	configPath string
	cmd        *exec.Cmd
	logs       *syncBuffer
	client     *http.Client
	exitCh     chan error
	stopOnce   sync.Once
}

func reserveLoopbackPort(t testing.TB) int {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr, ok := ln.Addr().(*net.TCPAddr)
	require.True(t, ok)
	port := addr.Port
	require.NoError(t, ln.Close())
	return port
}

func newDirectHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
		},
		Timeout: 20 * time.Second,
	}
}

func baseSubprocessEnv(t testing.TB, sandbox *SandboxProxy, extraEnv []string) []string {
	t.Helper()
	homeDir := t.TempDir()
	fileDir := t.TempDir()

	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + homeDir,
		"FILE_STORAGE_DIR=" + fileDir,
		"PING_INTERVAL=0",
	}
	env = append(env, sandbox.Env()...)
	env = append(env, extraEnv...)
	return env
}

// startSandboxedOgem launches the compiled ogem binary in an isolated stripped-env subprocess.
// Pass an empty cfgYAML to boot in zero-config auto-discovery mode (no config.yaml on disk).
func startSandboxedOgem(t testing.TB, sandbox *SandboxProxy, cfgYAML string, extraEnv []string) *ogemInstance {
	t.Helper()
	return startSandboxedOgemWithArgs(t, sandbox, cfgYAML, nil, extraEnv)
}

// startSandboxedOgemFromConfigPath boots the compiled ogem binary from an existing config file on disk.
func startSandboxedOgemFromConfigPath(t testing.TB, sandbox *SandboxProxy, configPath string, extraEnv []string) *ogemInstance {
	t.Helper()
	return launchSandboxedOgem(t, sandbox, configPath, nil, extraEnv)
}

// startSandboxedOgemWithArgs launches ogem with optional inline YAML config and extra CLI flags.
func startSandboxedOgemWithArgs(t testing.TB, sandbox *SandboxProxy, cfgYAML string, extraArgs []string, extraEnv []string) *ogemInstance {
	t.Helper()

	var configPath string
	if strings.TrimSpace(cfgYAML) != "" {
		workDir := t.TempDir()
		configPath = filepath.Join(workDir, "config.yaml")
		require.NoError(t, os.WriteFile(configPath, []byte(cfgYAML), 0o600))
	}
	return launchSandboxedOgem(t, sandbox, configPath, extraArgs, extraEnv)
}

func launchSandboxedOgem(t testing.TB, sandbox *SandboxProxy, configPath string, extraArgs []string, extraEnv []string) *ogemInstance {
	t.Helper()

	bin := compiledOgemBinary(t)
	port := reserveLoopbackPort(t)
	workDir := t.TempDir()

	args := make([]string, 0, len(extraArgs)+4)
	if strings.TrimSpace(configPath) != "" {
		args = append(args, "--config", configPath)
	}
	args = append(args, extraArgs...)
	args = append(args, "--port", fmt.Sprintf("%d", port))

	// #nosec G204 -- invokes the freshly compiled local ogem binary in a sandboxed subprocess
	cmd := exec.Command(bin, args...)
	cmd.Dir = workDir
	cmd.Env = baseSubprocessEnv(t, sandbox, extraEnv)

	logs := &syncBuffer{}
	cmd.Stdout = logs
	cmd.Stderr = logs

	require.NoError(t, cmd.Start(), "failed to start ogem subprocess")

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	inst := &ogemInstance{
		baseURL:    fmt.Sprintf("http://127.0.0.1:%d", port),
		port:       port,
		configPath: configPath,
		cmd:        cmd,
		logs:       logs,
		client:     newDirectHTTPClient(),
		exitCh:     exitCh,
	}

	t.Cleanup(func() {
		inst.Stop(t)
		if t.Failed() {
			t.Logf("=== ogem subprocess logs (port %d) ===\n%s", inst.port, inst.logs.String())
		}
	})

	waitForOgemReady(t, inst)
	return inst
}

func waitForOgemReady(t testing.TB, inst *ogemInstance) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-inst.exitCh:
			t.Fatalf("ogem exited prematurely (%v):\n%s", err, inst.logs.String())
		default:
		}

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, inst.baseURL+"/healthz", nil)
		require.NoError(t, err)
		// #nosec G704 -- loopback test server URL
		resp, err := inst.client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("ogem failed to become healthy within 15s:\n%s", inst.logs.String())
}

func (o *ogemInstance) Stop(t testing.TB) {
	t.Helper()
	o.stopOnce.Do(func() {
		if o.cmd == nil || o.cmd.Process == nil {
			return
		}
		_ = o.cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-o.exitCh:
			assert.NoError(t, err, "ogem should exit cleanly with code 0 on SIGINT; logs:\n%s", o.logs.String())
		case <-time.After(10 * time.Second):
			_ = o.cmd.Process.Kill()
			waitErr := <-o.exitCh
			t.Errorf("ogem did not exit within 10s after SIGINT (kill wait=%v); logs:\n%s", waitErr, o.logs.String())
		}
	})
}

func (o *ogemInstance) doRequest(
	t testing.TB,
	method string,
	path string,
	headers map[string]string,
	body io.Reader,
) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, o.baseURL+path, body)
	require.NoError(t, err)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// #nosec G704 -- loopback test server URL
	resp, err := o.client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header.Clone(), raw
}

func (o *ogemInstance) doJSON(
	t testing.TB,
	method string,
	path string,
	headers map[string]string,
	payload any,
) (int, http.Header, []byte) {
	t.Helper()
	var body io.Reader
	hdrs := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		hdrs[k] = v
	}
	if payload != nil {
		b, err := json.Marshal(payload)
		require.NoError(t, err)
		body = bytes.NewReader(b)
		if _, ok := hdrs["Content-Type"]; !ok {
			hdrs["Content-Type"] = "application/json"
		}
	}
	return o.doRequest(t, method, path, hdrs, body)
}

func bearerHdr(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key}
}

func decodeJSONMap(t testing.TB, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m), "invalid JSON body: %s", string(raw))
	return m
}

func buildMultipartBody(
	t testing.TB,
	fields map[string]string,
	files []struct {
		fieldName string
		fileName  string
		data      []byte
	},
) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		require.NoError(t, mw.WriteField(k, v))
	}
	for _, f := range files {
		part, err := mw.CreateFormFile(f.fieldName, f.fileName)
		require.NoError(t, err)
		_, err = part.Write(f.data)
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())
	return &buf, mw.FormDataContentType()
}

// =============================================================================
// 1. OpenAI Full Protocol Suite + Realtime WebSocket (Zero Client-Key Leakage)
// =============================================================================

func TestSandboxE2E_OpenAIProtocolsAndRealtime(t *testing.T) {
	sandbox := newSandboxProxy(t)
	stubs := newStubSuite(t, sandbox)

	const (
		masterKey = "ogem-master-openai-e2e"
		openaiKey = "sk-openai-sandbox-primary"
	)

	cfgYAML := `
allow_unauthenticated: false
enable_virtual_keys: true
enable_realtime: true
realtime_allow_private_networks: true
ping_interval: "0"
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-sol"
            rate_key: "gpt-6.2-sol"
            rpm: 1000
            tpm: 1000000
          - name: "gpt-5.4-mini"
            rate_key: "gpt-5.4-mini"
            rpm: 1000
            tpm: 1000000
          - name: "text-embedding-3-small"
            rate_key: "text-embedding-3-small"
            rpm: 1000
            tpm: 1000000
          - name: "gpt-image-1.5"
            rate_key: "gpt-image-1.5"
            rpm: 500
            tpm: 1000000
          - name: "gpt-4o-transcribe"
            rate_key: "gpt-4o-transcribe"
            rpm: 500
            tpm: 1000000
          - name: "gpt-4o-mini-tts"
            rate_key: "gpt-4o-mini-tts"
            rpm: 500
            tpm: 1000000
          - name: "omni-moderation-latest"
            rate_key: "omni-moderation-latest"
            rpm: 500
            tpm: 1000000
          - name: "gpt-realtime"
            rate_key: "gpt-realtime"
            rpm: 500
            tpm: 1000000
`

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"MASTER_API_KEY=" + masterKey,
		"OPENAI_API_KEY=" + openaiKey,
	})

	// 1. Chat sync (standard + tool call)
	status, _, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "hello sandbox"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	chatObj := decodeJSONMap(t, raw)
	choices := chatObj["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	assert.Equal(t, "openai-ok:gpt-6.2-sol", msg["content"])

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "please use_tool now"}},
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{"name": "get_weather", "parameters": map[string]any{"type": "object"}}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "get_weather")

	// 2. Chat SSE streaming
	status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":          "gpt-6.2-sol",
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"messages":       []map[string]any{{"role": "user", "content": "stream test"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "text/event-stream")
	assert.Contains(t, string(raw), "openai-ok:gpt-6.2-sol")
	assert.Contains(t, string(raw), `"total_tokens":20`)
	assert.Contains(t, string(raw), "data: [DONE]")

	// 3. Legacy Completions sync & SSE streaming
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/completions", bearerHdr(masterKey), map[string]any{
		"model":  "gpt-6.2-sol",
		"prompt": "legacy sync prompt",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "legacy-sync-ok")

	status, hdrs, raw = inst.doJSON(t, http.MethodPost, "/v1/completions", bearerHdr(masterKey), map[string]any{
		"model":  "gpt-6.2-sol",
		"prompt": "legacy stream prompt",
		"stream": true,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "text/event-stream")
	assert.Contains(t, string(raw), `"object":"text_completion"`)
	assert.Contains(t, string(raw), "stream-ok")
	assert.Contains(t, string(raw), "data: [DONE]")

	// 4. Responses API: sync + previous_response_id + input_items + input_tokens + compact + SSE + native passthrough
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/responses", bearerHdr(masterKey), map[string]any{
		"model": "gpt-6.2-sol",
		"input": "first turn responses",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	resp1 := decodeJSONMap(t, raw)
	resp1ID, _ := resp1["id"].(string)
	require.NotEmpty(t, resp1ID)
	assert.Equal(t, "completed", resp1["status"])

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/responses", bearerHdr(masterKey), map[string]any{
		"model":                "gpt-6.2-sol",
		"previous_response_id": resp1ID,
		"input":                "follow-up turn",
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/responses/"+resp1ID+"/input_items", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	itemsResp := decodeJSONMap(t, raw)
	assert.Equal(t, "list", itemsResp["object"])
	assert.NotEmpty(t, itemsResp["data"])

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/responses/input_tokens", bearerHdr(masterKey), map[string]any{
		"model":                "gpt-6.2-sol",
		"previous_response_id": resp1ID,
		"input":                "estimate tokens here",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	tokResp := decodeJSONMap(t, raw)
	assert.Equal(t, "response.input_tokens", tokResp["object"])
	assert.Greater(t, tokResp["input_tokens"].(float64), float64(0))

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/responses/compact", bearerHdr(masterKey), map[string]any{
		"model": "gpt-6.2-sol",
		"input": "compact this conversation",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	compactObj := decodeJSONMap(t, raw)
	assert.Equal(t, "response.compaction", compactObj["object"])

	status, hdrs, raw = inst.doJSON(t, http.MethodPost, "/v1/responses", bearerHdr(masterKey), map[string]any{
		"model":  "gpt-6.2-sol",
		"input":  "stream responses test",
		"stream": true,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "text/event-stream")
	assert.Contains(t, string(raw), "response.created")
	assert.Contains(t, string(raw), "response.completed")

	// Native passthrough /v1/responses (sync + SSE) with OpenAI hosted code_interpreter tool
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/responses", bearerHdr(masterKey), map[string]any{
		"model": "gpt-6.2-sol",
		"input": "run python snippet",
		"tools": []map[string]any{{"type": "code_interpreter"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "native-responses-ok")

	status, hdrs, raw = inst.doJSON(t, http.MethodPost, "/v1/responses", bearerHdr(masterKey), map[string]any{
		"model":  "gpt-6.2-sol",
		"input":  "stream python snippet",
		"stream": true,
		"tools":  []map[string]any{{"type": "code_interpreter"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "text/event-stream")
	assert.Contains(t, string(raw), "native-responses-ok")

	// 5. Embeddings with base64 encoding_format
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/embeddings", bearerHdr(masterKey), map[string]any{
		"model":           "text-embedding-3-small",
		"input":           "embed me",
		"encoding_format": "base64",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	embObj := decodeJSONMap(t, raw)
	embData := embObj["data"].([]any)[0].(map[string]any)
	embB64, ok := embData["embedding"].(string)
	require.True(t, ok, "expected base64 embedding string, got %T", embData["embedding"])
	embRaw, err := base64.StdEncoding.DecodeString(embB64)
	require.NoError(t, err)
	require.Len(t, embRaw, 16)
	assert.InDelta(t, 0.125, float64(math.Float32frombits(binary.LittleEndian.Uint32(embRaw[0:4]))), 1e-6)

	// 6. Images generation + multi-image image[] edit
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/images/generations", bearerHdr(masterKey), map[string]any{
		"model":  "gpt-image-1.5",
		"prompt": "a geometric sphere",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), minimalPNGBase64)

	editBuf, editCT := buildMultipartBody(t,
		map[string]string{"model": "gpt-image-1.5", "prompt": "combine both images"},
		[]struct {
			fieldName string
			fileName  string
			data      []byte
		}{
			{fieldName: "image[]", fileName: "a.png", data: minimalPNGBytes},
			{fieldName: "image[]", fileName: "b.png", data: minimalPNGBytes},
		},
	)
	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/images/edits", map[string]string{
		"Authorization": "Bearer " + masterKey,
		"Content-Type":  editCT,
	}, editBuf)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, []string{"image[]", "image[]"}, stubs.ImageEditFields(), "upstream api.openai.com must receive image[] multipart fields")

	// 7. Audio: speech + transcriptions (text / verbose_json / json) + translations
	status, hdrs, raw = inst.doJSON(t, http.MethodPost, "/v1/audio/speech", bearerHdr(masterKey), map[string]any{
		"model": "gpt-4o-mini-tts",
		"voice": "alloy",
		"input": "speak this",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "audio/mpeg")
	assert.True(t, bytes.HasPrefix(raw, []byte("ID3")))

	for _, tc := range []struct {
		format     string
		wantCT     string
		wantSubstr string
	}{
		{format: "text", wantCT: "text/plain", wantSubstr: "sandbox plain transcript"},
		{format: "verbose_json", wantCT: "application/json", wantSubstr: `"segments"`},
		{format: "json", wantCT: "application/json", wantSubstr: "sandbox json transcript"},
	} {
		trBuf, trCT := buildMultipartBody(t,
			map[string]string{"model": "gpt-4o-transcribe", "response_format": tc.format},
			[]struct {
				fieldName string
				fileName  string
				data      []byte
			}{{fieldName: "file", fileName: "sample.wav", data: []byte("RIFF\x00\x00\x00\x00WAVE")}},
		)
		status, hdrs, raw = inst.doRequest(t, http.MethodPost, "/v1/audio/transcriptions", map[string]string{
			"Authorization": "Bearer " + masterKey,
			"Content-Type":  trCT,
		}, trBuf)
		require.Equal(t, http.StatusOK, status, "format=%s body=%s", tc.format, string(raw))
		assert.Contains(t, hdrs.Get("Content-Type"), tc.wantCT)
		assert.Contains(t, string(raw), tc.wantSubstr)
	}

	tlBuf, tlCT := buildMultipartBody(t,
		map[string]string{"model": "gpt-4o-transcribe"},
		[]struct {
			fieldName string
			fileName  string
			data      []byte
		}{{fieldName: "file", fileName: "sample.wav", data: []byte("RIFF\x00\x00\x00\x00WAVE")}},
	)
	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/audio/translations", map[string]string{
		"Authorization": "Bearer " + masterKey,
		"Content-Type":  tlCT,
	}, tlBuf)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "sandbox openai translation")

	// 8. Moderations (string + multimodal omni-moderation-latest)
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/moderations", bearerHdr(masterKey), map[string]any{
		"model": "omni-moderation-latest",
		"input": "check this string",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), `"illicit":true`)

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/moderations", bearerHdr(masterKey), map[string]any{
		"model": "omni-moderation-latest",
		"input": []map[string]any{
			{"type": "text", "text": "multimodal check"},
			{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + minimalPNGBase64}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), `"category_applied_input_types"`)
	assert.Contains(t, string(raw), `"image"`)

	// 9. Files CRUD + ?purpose= filter
	ftData := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}` + "\n")
	f1Buf, f1CT := buildMultipartBody(t,
		map[string]string{"purpose": "fine-tune"},
		[]struct {
			fieldName string
			fileName  string
			data      []byte
		}{{fieldName: "file", fileName: "train.jsonl", data: ftData}},
	)
	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/files", map[string]string{
		"Authorization": "Bearer " + masterKey,
		"Content-Type":  f1CT,
	}, f1Buf)
	require.Equal(t, http.StatusOK, status, string(raw))
	ftFileID := decodeJSONMap(t, raw)["id"].(string)
	require.NotEmpty(t, ftFileID)

	f2Buf, f2CT := buildMultipartBody(t,
		map[string]string{"purpose": "vision"},
		[]struct {
			fieldName string
			fileName  string
			data      []byte
		}{{fieldName: "file", fileName: "img.png", data: minimalPNGBytes}},
	)
	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/files", map[string]string{
		"Authorization": "Bearer " + masterKey,
		"Content-Type":  f2CT,
	}, f2Buf)
	require.Equal(t, http.StatusOK, status, string(raw))
	visFileID := decodeJSONMap(t, raw)["id"].(string)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/files?purpose=fine-tune", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	filesList := decodeJSONMap(t, raw)["data"].([]any)
	require.Len(t, filesList, 1)
	assert.Equal(t, ftFileID, filesList[0].(map[string]any)["id"])

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/files/"+ftFileID, bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/files/"+ftFileID+"/content", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, ftData, raw)

	// 10. Fine-Tuning lifecycle (/events, /checkpoints, /pause, /resume, /cancel)
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/fine_tuning/jobs", bearerHdr(masterKey), map[string]any{
		"model":         "gpt-5.4-mini",
		"training_file": ftFileID,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	jobID := decodeJSONMap(t, raw)["id"].(string)
	require.Equal(t, "ftjob-sandbox-1", jobID)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/fine_tuning/jobs/"+jobID+"/events", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "ftevent-1")

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/fine_tuning/jobs/"+jobID+"/checkpoints", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "ftckpt-1")

	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/fine_tuning/jobs/"+jobID+"/pause", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "paused", decodeJSONMap(t, raw)["status"])

	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/fine_tuning/jobs/"+jobID+"/resume", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "running", decodeJSONMap(t, raw)["status"])

	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/fine_tuning/jobs/"+jobID+"/cancel", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "cancelled", decodeJSONMap(t, raw)["status"])

	// Delete uploaded vision file
	status, _, raw = inst.doRequest(t, http.MethodDelete, "/v1/files/"+visFileID, bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, true, decodeJSONMap(t, raw)["deleted"])

	// 11. DELETE /v1/models/{id}
	status, _, raw = inst.doRequest(t, http.MethodDelete, "/v1/models/ft:gpt-5.4-mini:sandbox:1", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, true, decodeJSONMap(t, raw)["deleted"])

	// 12. Realtime REST client_secrets + WebSocket (/v1/realtime) with subprotocol key auth
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/realtime/client_secrets", bearerHdr(masterKey), map[string]any{
		"session": map[string]any{"type": "realtime", "model": "gpt-realtime"},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "ek_sandbox_realtime_secret")

	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/v1/realtime?model=gpt-realtime", inst.port)
	dialer := websocket.Dialer{
		Proxy:        nil,
		Subprotocols: []string{"realtime", "openai-insecure-api-key." + masterKey},
	}
	wsConn, wsResp, err := dialer.Dial(wsURL, nil)
	if wsResp != nil && wsResp.Body != nil {
		_ = wsResp.Body.Close()
	}
	require.NoError(t, err, "WebSocket dial to ogem /v1/realtime failed")
	defer func() { _ = wsConn.Close() }()

	require.NoError(t, wsConn.WriteMessage(websocket.TextMessage, []byte("ping-realtime")))
	mType, mPayload, err := wsConn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, websocket.TextMessage, mType)
	assert.Equal(t, "echo:ping-realtime", string(mPayload))

	pcmIn := []byte{0x10, 0x20, 0x30, 0x40}
	require.NoError(t, wsConn.WriteMessage(websocket.BinaryMessage, pcmIn))
	mType, mPayload, err = wsConn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, websocket.BinaryMessage, mType)
	assert.Equal(t, []byte{0x40, 0x30, 0x20, 0x10}, mPayload)
	require.NoError(t, wsConn.Close())

	rtHeaders := stubs.RealtimeUpstreamHeaders()
	require.NotEmpty(t, rtHeaders, "api.openai.com /v1/realtime must be reached via MITM sandbox")
	assert.Equal(t, "Bearer "+openaiKey, rtHeaders[0].Get("Authorization"))
	assert.NotContains(t, rtHeaders[0].Get("Authorization"), masterKey, "client ogem key must NEVER leak upstream")
	assert.NotContains(t, strings.Join(rtHeaders[0].Values("Sec-WebSocket-Protocol"), ","), masterKey)

	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 2. Native Anthropic Messages + CountTokens + Batches + `ogem run --target claude-code`
// =============================================================================

// TestSandboxHelperClaudeCodeClient is executed as the child command of
// `ogem run --target claude-code -- /bin/sh -c '...'` so the test runs cleanly
// in stripped `env -i` environments without depending on external curl/python binaries.
func TestSandboxHelperClaudeCodeClient(t *testing.T) {
	if os.Getenv("OGEM_SANDBOX_HELPER") != "1" {
		return
	}

	baseURL := strings.TrimRight(os.Getenv("ANTHROPIC_BASE_URL"), "/")
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	authTok := os.Getenv("ANTHROPIC_AUTH_TOKEN")
	require.NotEmpty(t, baseURL, "ANTHROPIC_BASE_URL must be injected by ogem run --target claude-code")
	require.NotEmpty(t, apiKey, "ANTHROPIC_API_KEY must be injected by ogem run --target claude-code")
	require.Equal(t, apiKey, authTok, "ANTHROPIC_AUTH_TOKEN must match ANTHROPIC_API_KEY")

	payload := map[string]any{
		"model":      "claude-opus-5-5",
		"max_tokens": 128,
		"stream":     true,
		"top_k":      40,
		"thinking":   map[string]any{"type": "adaptive"},
		"output_config": map[string]any{
			"effort": "high",
		},
		"cache_control": map[string]any{"type": "ephemeral"},
		"messages": []map[string]any{
			{"role": "user", "content": "hello from claude-code via ogem run"},
		},
	}
	rawBody, err := json.Marshal(payload)
	require.NoError(t, err)

	parsedBase, err := url.Parse(baseURL)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", parsedBase.Hostname(), "ephemeral ogem run listener must bind loopback")

	// #nosec G704 -- verified loopback ephemeral ogem run URL
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/messages", bytes.NewReader(rawBody))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "interleaved-thinking-2025-05-14")

	client := newDirectHTTPClient()
	// #nosec G704 -- loopback ephemeral ogem run URL
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
	require.Contains(t, string(body), "event: message_start")
	require.Contains(t, string(body), "openai-ok:gpt-6.2-astra")
	require.Contains(t, string(body), "event: message_stop")

	_, _ = fmt.Fprintln(os.Stdout, "CLAUDE_CODE_FLOW_OK")
}

func TestSandboxE2E_AnthropicAndClaudeCodeFlow(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	const (
		masterKey = "ogem-master-anthropic-e2e"
		claudeKey = "sk-ant-sandbox-1"
		openaiKey = "sk-openai-sandbox-2"
	)

	cfgYAML := `
allow_unauthenticated: false
ping_interval: "0"
providers:
  claude:
    regions:
      claude:
        models:
          - name: "claude-opus-5-5"
            rate_key: "claude-opus-5-5"
            rpm: 1000
            tpm: 1000000
          - name: "claude-sonnet-5-5"
            rate_key: "claude-sonnet-5-5"
            rpm: 1000
            tpm: 1000000
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-astra"
            rate_key: "gpt-6.2-astra"
            rpm: 1000
            tpm: 1000000
`

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"CLAUDE_API_KEY=" + claudeKey,
		"OPENAI_API_KEY=" + openaiKey,
	})

	anthHeaders := map[string]string{
		"x-api-key":         masterKey,
		"anthropic-version": "2023-06-01",
		"anthropic-beta":    "interleaved-thinking-2025-05-14,pdfs-2024-09-25",
	}

	// 1. Native /v1/messages sync with adaptive thinking, output_config, PDF document, tool_result.is_error
	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n%sandbox-pdf\n"))
	status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/messages", anthHeaders, map[string]any{
		"model":      "claude-opus-5-5",
		"max_tokens": 1024,
		"thinking":   map[string]any{"type": "adaptive"},
		"output_config": map[string]any{
			"effort": "high",
		},
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{
						"type": "document",
						"source": map[string]any{
							"type":       "base64",
							"media_type": "application/pdf",
							"data":       pdfB64,
						},
					},
					{"type": "text", "text": "Inspect PDF and run tool"},
				},
			},
			{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "tool_use", "id": "toolu_01", "name": "lookup", "input": map[string]any{"q": "test"}},
				},
			},
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "toolu_01", "content": "tool failed", "is_error": true},
				},
			},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.NotEmpty(t, hdrs.Get("request-id"), "Anthropic response must include request-id header")

	anthSync := decodeJSONMap(t, raw)
	blocks := anthSync["content"].([]any)
	require.GreaterOrEqual(t, len(blocks), 3)
	assert.Equal(t, "thinking", blocks[0].(map[string]any)["type"])
	assert.Equal(t, "sig_sync_anth_1", blocks[0].(map[string]any)["signature"])
	assert.Equal(t, "redacted_thinking", blocks[1].(map[string]any)["type"])
	assert.Equal(t, "redacted_sync_xyz", blocks[1].(map[string]any)["data"])
	assert.Equal(t, "anthropic-sync-ok", blocks[2].(map[string]any)["text"])

	usage := anthSync["usage"].(map[string]any)
	assert.Equal(t, float64(50), usage["input_tokens"], "input_tokens must remain uncached (no double-count)")
	assert.Equal(t, float64(15), usage["cache_creation_input_tokens"])
	assert.Equal(t, float64(35), usage["cache_read_input_tokens"])
	cacheCreation := usage["cache_creation"].(map[string]any)
	assert.Equal(t, float64(10), cacheCreation["ephemeral_5m_input_tokens"])
	assert.Equal(t, float64(5), cacheCreation["ephemeral_1h_input_tokens"])

	// Verify upstream api.anthropic.com wire payload
	anthReqs := sandbox.RequestsForHost("api.anthropic.com")
	require.NotEmpty(t, anthReqs)
	lastAnth := anthReqs[len(anthReqs)-1]
	assert.Contains(t, lastAnth.Headers.Get("anthropic-beta"), "interleaved-thinking-2025-05-14")
	assert.Contains(t, string(lastAnth.Body), `"type":"adaptive"`)
	assert.Contains(t, string(lastAnth.Body), `"output_config"`)
	assert.Contains(t, string(lastAnth.Body), `"application/pdf"`)
	assert.Contains(t, string(lastAnth.Body), `"is_error":true`)

	// 2. Native /v1/messages SSE streaming
	status, hdrs, raw = inst.doJSON(t, http.MethodPost, "/v1/messages", anthHeaders, map[string]any{
		"model":      "claude-opus-5-5",
		"max_tokens": 512,
		"stream":     true,
		"messages":   []map[string]any{{"role": "user", "content": "stream anthropic"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "text/event-stream")
	sseStr := string(raw)
	assert.Contains(t, sseStr, "event: message_start")
	assert.Contains(t, sseStr, "thinking_delta")
	assert.Contains(t, sseStr, "signature_delta")
	assert.Contains(t, sseStr, "sig_stream_anth_1")
	assert.Contains(t, sseStr, "redacted_thinking")
	assert.Contains(t, sseStr, "anthropic-stream-ok")
	assert.Contains(t, sseStr, "event: message_stop")

	// 3. Native /v1/messages/count_tokens delegation
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/messages/count_tokens", anthHeaders, map[string]any{
		"model":    "claude-opus-5-5",
		"messages": []map[string]any{{"role": "user", "content": "count me natively"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, float64(123), decodeJSONMap(t, raw)["input_tokens"])

	// 4. Native /v1/messages/batches CRUD + cancel
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/messages/batches", anthHeaders, map[string]any{
		"requests": []map[string]any{
			{"custom_id": "req-1", "params": map[string]any{"model": "claude-opus-5-5", "max_tokens": 32, "messages": []map[string]any{{"role": "user", "content": "hi"}}}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	batchID := decodeJSONMap(t, raw)["id"].(string)
	require.Equal(t, "msgbatch_sandbox_1", batchID)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/messages/batches", anthHeaders, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), batchID)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/messages/batches/"+batchID, anthHeaders, nil)
	require.Equal(t, http.StatusOK, status, string(raw))

	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/messages/batches/"+batchID+"/cancel", anthHeaders, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "canceling", decodeJSONMap(t, raw)["processing_status"])

	// 5. Anthropic-format GET /v1/models
	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1/models", anthHeaders, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	modelsResp := decodeJSONMap(t, raw)
	assert.Contains(t, modelsResp, "first_id")
	assert.Contains(t, modelsResp, "last_id")
	assert.Contains(t, modelsResp, "has_more")
	firstModel := modelsResp["data"].([]any)[0].(map[string]any)
	assert.Equal(t, "model", firstModel["type"])
	assert.NotEmpty(t, firstModel["display_name"])

	// 6. Real `ogem run --config ... --target claude-code -- /bin/sh -c '...'` aliasing claude-opus-5-5 -> gpt-6.2-astra
	aliasDir := t.TempDir()
	aliasCfgPath := filepath.Join(aliasDir, "alias.yaml")
	aliasYAML := `
allow_unauthenticated: false
ping_interval: "0"
model_aliases:
  claude-opus-5-5: gpt-6.2-astra
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-astra"
            rate_key: "gpt-6.2-astra"
            rpm: 1000
            tpm: 1000000
`
	require.NoError(t, os.WriteFile(aliasCfgPath, []byte(aliasYAML), 0o600))

	testBin, err := os.Executable()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// #nosec G204 -- invokes compiled ogem CLI wrapper with controlled helper test binary
	runCmd := exec.CommandContext(
		ctx,
		compiledOgemBinary(t),
		"run", "--config", aliasCfgPath, "--target", "claude-code",
		"--", "/bin/sh", "-c", `exec "$OGEM_TEST_BIN" -test.run=^TestSandboxHelperClaudeCodeClient$`,
	)
	runCmd.Dir = aliasDir
	runCmd.Env = baseSubprocessEnv(t, sandbox, []string{
		"OPENAI_API_KEY=" + openaiKey,
		"OGEM_SANDBOX_HELPER=1",
		"OGEM_TEST_BIN=" + testBin,
	})
	runOut, err := runCmd.CombinedOutput()
	require.NoError(t, err, "ogem run --target claude-code failed:\n%s", string(runOut))
	assert.Contains(t, string(runOut), "CLAUDE_CODE_FLOW_OK")

	openAIReqs := sandbox.RequestsForHost("api.openai.com")
	require.NotEmpty(t, openAIReqs, "aliased claude-code request must reach api.openai.com")
	lastOAI := openAIReqs[len(openAIReqs)-1]
	oaiPayload := decodeJSONMap(t, lastOAI.Body)
	assert.Equal(t, "gpt-6.2-astra", oaiPayload["model"])
	assert.NotContains(t, oaiPayload, "thinking", "non-OpenAI thinking field must be stripped")
	assert.NotContains(t, oaiPayload, "output_config", "non-OpenAI output_config field must be stripped")
	assert.NotContains(t, oaiPayload, "top_k", "non-OpenAI top_k field must be stripped")
	assert.NotContains(t, oaiPayload, "cache_control", "non-OpenAI cache_control field must be stripped")

	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 3. Native Google Gemini v1beta API (camelCase + snake_case + safetySettings preservation)
// =============================================================================

func TestSandboxE2E_GeminiNativeV1Beta(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	const (
		masterKey = "ogem-master-gemini-e2e"
		studioKey = "AIza-sandbox-studio-1"
	)

	cfgYAML := `
allow_unauthenticated: false
ping_interval: "0"
providers:
  studio:
    regions:
      studio:
        models:
          - name: "gemini-4-carbon"
            rate_key: "gemini-4-carbon"
            rpm: 1000
            tpm: 4000000
          - name: "gemini-3.8-flash"
            rate_key: "gemini-3.8-flash"
            rpm: 1000
            tpm: 4000000
          - name: "gemini-embedding-2"
            rate_key: "gemini-embedding-2"
            rpm: 1000
            tpm: 4000000
          - name: "gemini-nano-banana-2.1"
            rate_key: "gemini-nano-banana-2.1"
            rpm: 500
            tpm: 2000000
`

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"GENAI_STUDIO_API_KEY=" + studioKey,
	})

	gemHdr := map[string]string{"x-goog-api-key": masterKey}

	// 1. Paginated GET /v1beta/models + GET /v1beta/models/{model}
	status, _, raw := inst.doRequest(t, http.MethodGet, "/v1beta/models?pageSize=2", gemHdr, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	page1 := decodeJSONMap(t, raw)
	require.Len(t, page1["models"].([]any), 2)
	nextToken, _ := page1["nextPageToken"].(string)
	require.NotEmpty(t, nextToken)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1beta/models?pageSize=2&pageToken="+url.QueryEscape(nextToken), gemHdr, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	page2 := decodeJSONMap(t, raw)
	assert.Len(t, page2["models"].([]any), 2)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/v1beta/models/gemini-4-carbon", gemHdr, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "models/gemini-4-carbon", decodeJSONMap(t, raw)["name"])

	// 2. :generateContent (camelCase) verifying safetySettings NOT wiped to BLOCK_NONE + thinkingLevel + thoughtSignature
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1beta/models/gemini-4-carbon:generateContent", gemHdr, map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "explain safety settings"}}},
		},
		"safetySettings": []map[string]any{
			{"category": "HARM_CATEGORY_HATE_SPEECH", "threshold": "BLOCK_LOW_AND_ABOVE"},
		},
		"generationConfig": map[string]any{
			"thinkingConfig": map[string]any{
				"includeThoughts": true,
				"thinkingLevel":   "HIGH",
			},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "gemini-sync-ok:gemini-4-carbon")
	assert.Contains(t, string(raw), "thoughtSignature")

	gemReqs := sandbox.RequestsForHost("generativelanguage.googleapis.com")
	require.NotEmpty(t, gemReqs)
	camelUpstream := string(gemReqs[len(gemReqs)-1].Body)
	assert.Contains(t, camelUpstream, "BLOCK_LOW_AND_ABOVE")
	assert.NotContains(t, camelUpstream, "BLOCK_NONE", "explicit safetySettings must NOT be overwritten with BLOCK_NONE")
	assert.Contains(t, camelUpstream, "HIGH")

	// 3. :generateContent (snake_case ProtoJSON)
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1beta/models/gemini-4-carbon:generateContent", gemHdr, map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "snake case request"}}},
		},
		"safety_settings": []map[string]any{
			{"category": "HARM_CATEGORY_HARASSMENT", "threshold": "BLOCK_LOW_AND_ABOVE"},
		},
		"generation_config": map[string]any{
			"thinking_config": map[string]any{
				"include_thoughts": true,
				"thinking_level":   "MEDIUM",
			},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	gemReqs = sandbox.RequestsForHost("generativelanguage.googleapis.com")
	snakeUpstream := string(gemReqs[len(gemReqs)-1].Body)
	assert.Contains(t, snakeUpstream, "BLOCK_LOW_AND_ABOVE")
	assert.NotContains(t, snakeUpstream, "BLOCK_NONE")

	// 4. :streamGenerateContent (?alt=sse AND default JSON array)
	status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1beta/models/gemini-4-carbon:streamGenerateContent?alt=sse", gemHdr, map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "stream sse"}}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "text/event-stream")
	assert.Contains(t, string(raw), "gemini-stream-ok")
	assert.Contains(t, string(raw), "thoughtSignature")

	status, hdrs, raw = inst.doJSON(t, http.MethodPost, "/v1beta/models/gemini-4-carbon:streamGenerateContent", gemHdr, map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "stream json array"}}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "application/json")
	var jsonArr []map[string]any
	require.NoError(t, json.Unmarshal(raw, &jsonArr), "default :streamGenerateContent must emit a JSON array: %s", string(raw))
	assert.NotEmpty(t, jsonArr)
	assert.Contains(t, string(raw), "gemini-stream-ok")

	// 5. :embedContent & :batchEmbedContents
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1beta/models/gemini-embedding-2:embedContent", gemHdr, map[string]any{
		"content": map[string]any{"parts": []map[string]any{{"text": "single embedding"}}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.NotEmpty(t, decodeJSONMap(t, raw)["embedding"].(map[string]any)["values"])

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1beta/models/gemini-embedding-2:batchEmbedContents", gemHdr, map[string]any{
		"requests": []map[string]any{
			{"model": "models/gemini-embedding-2", "content": map[string]any{"parts": []map[string]any{{"text": "doc 1"}}}},
			{"model": "models/gemini-embedding-2", "content": map[string]any{"parts": []map[string]any{{"text": "doc 2"}}}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Len(t, decodeJSONMap(t, raw)["embeddings"].([]any), 2)

	// 6. :countTokens
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1beta/models/gemini-4-carbon:countTokens", gemHdr, map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "count these Gemini tokens"}}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Greater(t, decodeJSONMap(t, raw)["totalTokens"].(float64), float64(0))

	// 7. :predict (Imagen / multimodal image prediction returning base64 PNG)
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1beta/models/gemini-nano-banana-2.1:predict", gemHdr, map[string]any{
		"instances":  []map[string]any{{"prompt": "a bright star"}},
		"parameters": map[string]any{"sampleCount": 1},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	preds := decodeJSONMap(t, raw)["predictions"].([]any)
	require.Len(t, preds, 1)
	b64Out, _ := preds[0].(map[string]any)["bytesBase64Encoded"].(string)
	decodedPNG, err := base64.StdEncoding.DecodeString(b64Out)
	require.NoError(t, err)
	assert.Equal(t, minimalPNGBytes, decodedPNG)

	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 4. OpenRouter & LiteLLM Proxy Drop-In Surfaces
// =============================================================================

func TestSandboxE2E_OpenRouterAndLiteLLMDropIn(t *testing.T) {
	sandbox := newSandboxProxy(t)
	_ = newStubSuite(t, sandbox)

	const (
		masterKey     = "ogem-master-or-litellm-e2e"
		openaiKey     = "sk-openai-or-test"
		openrouterKey = "sk-or-sandbox-1"
		cohereKey     = "cohere-sandbox-1"
	)

	cfgYAML := `
allow_unauthenticated: false
enable_virtual_keys: true
ping_interval: "0"
presets:
  fast-summary:
    model: "openai/gpt-6.2-sol"
    system_prompt: "Be concise."
    temperature: 0.2
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-fail-503"
            rate_key: "gpt-6.2-fail-503"
            rpm: 1000
            tpm: 1000000
          - name: "gpt-6.2-sol"
            rate_key: "gpt-6.2-sol"
            rpm: 1000
            tpm: 1000000
  openrouter:
    regions:
      openrouter:
        models:
          - name: "openai/gpt-6.2-sol"
            rate_key: "or-gpt-6.2-sol"
            rpm: 1000
            tpm: 1000000
          - name: "meta-llama/llama-4-scout:free"
            rate_key: "or-llama-free"
            rpm: 1000
            tpm: 1000000
  cohere:
    regions:
      cohere:
        models:
          - name: "rerank-v4.0-pro"
            rate_key: "rerank-v4.0-pro"
            rpm: 1000
            tpm: 1000000
          - name: "command-a-03-2025"
            rate_key: "command-a-03-2025"
            rpm: 1000
            tpm: 1000000
`

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"MASTER_API_KEY=" + masterKey,
		"OPENAI_API_KEY=" + openaiKey,
		"OPENROUTER_API_KEY=" + openrouterKey,
		"COHERE_API_KEY=" + cohereKey,
	})

	// --- OpenRouter drop-in endpoints ---
	status, _, raw := inst.doRequest(t, http.MethodGet, "/api/v1/models", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	orModels := decodeJSONMap(t, raw)["data"].([]any)
	require.NotEmpty(t, orModels)
	firstPricing := orModels[0].(map[string]any)["pricing"].(map[string]any)
	_, promptIsStr := firstPricing["prompt"].(string)
	_, compIsStr := firstPricing["completion"].(string)
	assert.True(t, promptIsStr && compIsStr, "OpenRouter /api/v1/models pricing must be string per-token USD")

	status, _, raw = inst.doRequest(t, http.MethodGet, "/api/v1/models?zdr=true", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, decodeJSONMap(t, raw), "data")

	status, _, raw = inst.doRequest(t, http.MethodGet, "/api/v1/models/count", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Greater(t, decodeJSONMap(t, raw)["data"].(map[string]any)["count"].(float64), float64(0))

	status, _, raw = inst.doRequest(t, http.MethodGet, "/api/v1/models/openai/gpt-6.2-sol/endpoints", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	epList := decodeJSONMap(t, raw)["data"].(map[string]any)["endpoints"].([]any)
	assert.NotEmpty(t, epList)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/api/v1/endpoints/zdr", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, decodeJSONMap(t, raw), "data")

	status, _, raw = inst.doRequest(t, http.MethodGet, "/api/v1/key", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, decodeJSONMap(t, raw), "data")

	status, _, raw = inst.doRequest(t, http.MethodGet, "/api/v1/credits", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, decodeJSONMap(t, raw), "data")

	// Attribution header forwarding to openrouter.ai + GET /api/v1/generation?id=...
	status, _, raw = inst.doJSON(t, http.MethodPost, "/api/v1/chat/completions", map[string]string{
		"Authorization":           "Bearer " + masterKey,
		"HTTP-Referer":            "https://sandbox-app.example",
		"X-OpenRouter-Title":      "Sandbox App",
		"X-OpenRouter-Categories": "testing",
	}, map[string]any{
		"model":    "openai/gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "attribution check"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	genID := decodeJSONMap(t, raw)["id"].(string)
	require.NotEmpty(t, genID)

	orReqs := sandbox.RequestsForHost("openrouter.ai")
	require.NotEmpty(t, orReqs)
	lastOR := orReqs[len(orReqs)-1]
	assert.Equal(t, "https://sandbox-app.example", lastOR.Headers.Get("HTTP-Referer"))
	assert.Equal(t, "Sandbox App", lastOR.Headers.Get("X-OpenRouter-Title"))
	assert.Equal(t, "Sandbox App", lastOR.Headers.Get("X-Title"))
	assert.Equal(t, "testing", lastOR.Headers.Get("X-OpenRouter-Categories"))

	status, _, raw = inst.doRequest(t, http.MethodGet, "/api/v1/generation?id="+url.QueryEscape(genID), bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, genID, decodeJSONMap(t, raw)["data"].(map[string]any)["id"])

	// Cross-provider models[] fallback on 503
	status, _, raw = inst.doJSON(t, http.MethodPost, "/api/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"models":   []string{"gpt-6.2-fail-503", "openai/gpt-6.2-sol"},
		"messages": []map[string]any{{"role": "user", "content": "fallback on 503"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "openrouter-ok:openai/gpt-6.2-sol")

	// provider.sort object form
	status, _, raw = inst.doJSON(t, http.MethodPost, "/api/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "gpt-6.2-sol",
		"provider": map[string]any{"sort": map[string]any{"by": "price", "partition": "model"}},
		"messages": []map[string]any{{"role": "user", "content": "sort object"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	// @preset/<slug>
	status, _, raw = inst.doJSON(t, http.MethodPost, "/api/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "@preset/fast-summary",
		"messages": []map[string]any{{"role": "user", "content": "summarize"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	orReqs = sandbox.RequestsForHost("openrouter.ai")
	assert.Contains(t, string(orReqs[len(orReqs)-1].Body), "Be concise.")

	// openrouter/auto
	status, _, raw = inst.doJSON(t, http.MethodPost, "/api/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "openrouter/auto",
		"messages": []map[string]any{{"role": "user", "content": "quick greeting"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	// openrouter/free
	status, _, raw = inst.doJSON(t, http.MethodPost, "/api/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "openrouter/free",
		"messages": []map[string]any{{"role": "user", "content": "free tier prompt"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "meta-llama/llama-4-scout:free")

	// :exacto suffix
	status, _, raw = inst.doJSON(t, http.MethodPost, "/api/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "gpt-6.2-sol:exacto",
		"messages": []map[string]any{{"role": "user", "content": "exacto test"}},
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{"name": "noop", "parameters": map[string]any{"type": "object"}}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	// --- LiteLLM drop-in endpoints with x-litellm-api-key auth ---
	litellmMasterHdr := map[string]string{"x-litellm-api-key": masterKey}

	status, _, raw = inst.doRequest(t, http.MethodGet, "/health/liveliness", nil, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	status, _, raw = inst.doRequest(t, http.MethodGet, "/health/readiness", nil, nil)
	require.Equal(t, http.StatusOK, status, string(raw))

	// POST /rerank -> api.cohere.com/v2/rerank with max_tokens_per_doc
	status, _, raw = inst.doJSON(t, http.MethodPost, "/rerank", litellmMasterHdr, map[string]any{
		"model":              "rerank-v4.0-pro",
		"query":              "golang gateway",
		"documents":          []string{"python flask", "go ai gateway"},
		"top_n":              2,
		"max_tokens_per_doc": 512,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	cohereReqs := sandbox.RequestsForHost("api.cohere.com")
	require.NotEmpty(t, cohereReqs)
	assert.Contains(t, string(cohereReqs[len(cohereReqs)-1].Body), `"max_tokens_per_doc":512`)
	assert.Contains(t, string(raw), "0.96")

	// GET /model/info
	status, _, raw = inst.doRequest(t, http.MethodGet, "/model/info", litellmMasterHdr, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.NotEmpty(t, decodeJSONMap(t, raw)["data"].([]any))

	// POST /key/generate is master control-plane (rejects x-litellm-api-key, requires Bearer master key) ->
	// then GET /key/info authenticates with generated virtual key via x-litellm-api-key.
	status, _, _ = inst.doJSON(t, http.MethodPost, "/key/generate", litellmMasterHdr, map[string]any{
		"key_alias": "should-fail-closed",
	})
	require.Equal(t, http.StatusUnauthorized, status, "control-plane /key/generate must reject x-litellm-api-key")

	status, _, raw = inst.doJSON(t, http.MethodPost, "/key/generate", bearerHdr(masterKey), map[string]any{
		"key_alias":  "litellm-dropin-key",
		"max_budget": 10.0,
		"models":     []string{"gpt-6.2-sol"},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	genKey := decodeJSONMap(t, raw)["key"].(string)
	require.NotEmpty(t, genKey)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/key/info", map[string]string{"x-litellm-api-key": genKey}, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, "litellm-dropin-key", decodeJSONMap(t, raw)["info"].(map[string]any)["key_alias"])

	// POST /spend/calculate
	status, _, raw = inst.doJSON(t, http.MethodPost, "/spend/calculate", litellmMasterHdr, map[string]any{
		"model":             "gpt-6.2-sol",
		"prompt_tokens":     1000,
		"completion_tokens": 500,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	spendObj := decodeJSONMap(t, raw)
	assert.Greater(t, spendObj["cost"].(float64), float64(0))
	assert.Equal(t, spendObj["cost"], spendObj["response_cost"])

	// POST /utils/token_counter
	status, _, raw = inst.doJSON(t, http.MethodPost, "/utils/token_counter", litellmMasterHdr, map[string]any{
		"model":  "gpt-6.2-sol",
		"prompt": "count these tokens via litellm drop-in",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Greater(t, decodeJSONMap(t, raw)["input_tokens"].(float64), float64(0))

	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 5. Multi-Account Failover + All Specialized Native & Compat Providers
// =============================================================================

func TestSandboxE2E_MultiAccountAndAllSpecializedProviders(t *testing.T) {
	sandbox := newSandboxProxy(t)
	stubs := newStubSuite(t, sandbox)

	const masterKey = "ogem-master-providers-e2e"

	cfgYAML := `
allow_unauthenticated: false
ping_interval: "0"
azure_base_url: "https://sandbox-res.openai.azure.com"
azure_api_version: "v1"
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-sol"
            rate_key: "gpt-6.2-sol"
            rpm: 1000
            tpm: 1000000
  mistral:
    regions:
      mistral:
        models:
          - name: "magistral-medium-latest"
            rate_key: "magistral"
            rpm: 1000
            tpm: 1000000
          - name: "mistral-moderation-latest"
            rate_key: "mistral-mod"
            rpm: 1000
            tpm: 1000000
  groq:
    regions:
      groq:
        models:
          - name: "openai/gpt-oss-120b"
            rate_key: "groq-oss"
            rpm: 1000
            tpm: 1000000
          - name: "canopylabs/orpheus-v1-english"
            rate_key: "groq-tts"
            rpm: 1000
            tpm: 1000000
  xai:
    regions:
      xai:
        models:
          - name: "grok-4.7"
            rate_key: "grok-4.7"
            rpm: 1000
            tpm: 1000000
          - name: "grok-imagine-image"
            rate_key: "grok-image"
            rpm: 500
            tpm: 1000000
  huggingface:
    regions:
      huggingface:
        models:
          - name: "meta-llama/Llama-4-Scout-17B-16E-Instruct"
            rate_key: "hf-llama"
            rpm: 1000
            tpm: 1000000
          - name: "BAAI/bge-m3"
            rate_key: "hf-embed"
            rpm: 1000
            tpm: 1000000
  bfl:
    regions:
      bfl:
        models:
          - name: "flux-2-pro"
            rate_key: "bfl-flux-2-pro"
            rpm: 200
            tpm: 1000000
  elevenlabs:
    regions:
      elevenlabs:
        models:
          - name: "eleven_multilingual_v2"
            rate_key: "el-tts"
            rpm: 500
            tpm: 1000000
          - name: "scribe_v2"
            rate_key: "el-stt"
            rpm: 500
            tpm: 1000000
  deepgram:
    regions:
      deepgram:
        models:
          - name: "whisper-1"
            rate_key: "dg-stt"
            rpm: 500
            tpm: 1000000
          - name: "aura-2-thalia-en"
            rate_key: "dg-tts"
            rpm: 500
            tpm: 1000000
  watsonx:
    regions:
      us-south:
        models:
          - name: "ibm/granite-4-h-small"
            rate_key: "wx-granite"
            rpm: 500
            tpm: 1000000
  azure:
    regions:
      eastus:
        models:
          - name: "azure-v1-gpt"
            rate_key: "azure-v1-gpt"
            rpm: 500
            tpm: 1000000
  deepseek:
    regions:
      deepseek:
        models:
          - name: "deepseek-chat"
            rate_key: "deepseek-chat"
            rpm: 1000
            tpm: 1000000
  cohere:
    regions:
      cohere:
        models:
          - name: "command-a-03-2025"
            rate_key: "cohere-chat"
            rpm: 500
            tpm: 1000000
          - name: "embed-v4.0"
            rate_key: "cohere-embed"
            rpm: 500
            tpm: 1000000
`

	inst := startSandboxedOgem(t, sandbox, cfgYAML, []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"OPENAI_API_KEYS=sk-openai-rate-limited,sk-openai-healthy",
		"MISTRAL_API_KEY=sk-mistral-sandbox",
		"GROQ_API_KEY=gsk-groq-sandbox",
		"XAI_API_KEY=xai-sandbox",
		"HUGGINGFACE_API_KEY=hf-sandbox",
		"BFL_API_KEY=bfl-sandbox",
		"ELEVENLABS_API_KEY=el-sandbox",
		"DEEPGRAM_API_KEY=dg-sandbox",
		"WATSONX_API_KEY=wx-sandbox",
		"WATSONX_PROJECT_ID=proj-sandbox-1",
		"AZURE_OPENAI_API_KEY=Bearer entra-sandbox-token-xyz",
		"DEEPSEEK_API_KEY=sk-deepseek-sandbox",
		"COHERE_API_KEY=cohere-sandbox",
	})

	// 1. Multi-account KeyPool failover (429 Retry-After: 30 on account 1 -> transparent failover to account 2)
	// Send two requests so regardless of initial round-robin slot, both accounts are exercised and
	// sk-openai-rate-limited triggers failover to sk-openai-healthy.
	for i := range 2 {
		status, _, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
			"model":    "gpt-6.2-sol",
			"messages": []map[string]any{{"role": "user", "content": fmt.Sprintf("failover check %d", i)}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.Contains(t, string(raw), "openai-ok:gpt-6.2-sol")
	}
	var sawRateLimited, sawHealthy bool
	for _, req := range sandbox.RequestsForHost("api.openai.com") {
		switch req.Headers.Get("Authorization") {
		case "Bearer sk-openai-rate-limited":
			sawRateLimited = true
		case "Bearer sk-openai-healthy":
			sawHealthy = true
		}
	}
	assert.True(t, sawRateLimited && sawHealthy, "expected both rate-limited and healthy OpenAI accounts to be exercised")

	// 2. Mistral: 9-char tool_call_id normalization + max_completion_tokens -> max_tokens + Magistral array decode + /moderations
	status, _, raw := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":                 "magistral-medium-latest",
		"max_completion_tokens": 64,
		"messages": []map[string]any{
			{"role": "user", "content": "check weather"},
			{
				"role":    "assistant",
				"content": "",
				"tool_calls": []map[string]any{
					{
						"id":       "call_non_mistral_long_identifier_999",
						"type":     "function",
						"function": map[string]any{"name": "weather", "arguments": `{}`},
					},
				},
			},
			{"role": "tool", "tool_call_id": "call_non_mistral_long_identifier_999", "content": "sunny"},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	mistralMsg := decodeJSONMap(t, raw)["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	assert.Equal(t, "mistral-magistral-ok", mistralMsg["content"])
	assert.Equal(t, "magistral reasoning step", mistralMsg["reasoning_content"])

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/moderations", bearerHdr(masterKey), map[string]any{
		"model": "mistral-moderation-latest",
		"input": "check mistral moderation",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, true, decodeJSONMap(t, raw)["results"].([]any)[0].(map[string]any)["flagged"])

	// 3. Groq: reasoning field normalization + Orpheus TTS
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "openai/gpt-oss-120b",
		"messages": []map[string]any{{"role": "user", "content": "groq reasoning test"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	groqMsg := decodeJSONMap(t, raw)["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	assert.Equal(t, "groq-ok", groqMsg["content"])
	assert.Equal(t, "groq chain of thought", groqMsg["reasoning_content"])

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/audio/speech", bearerHdr(masterKey), map[string]any{
		"model": "canopylabs/orpheus-v1-english",
		"voice": "troy",
		"input": "hello orpheus",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "groq-orpheus-tts")

	// 4. xAI: penalty stripping + Grok image gen
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":             "grok-4.7",
		"presence_penalty":  0.5,
		"frequency_penalty": 0.4,
		"messages":          []map[string]any{{"role": "user", "content": "xai test"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "xai-ok")

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/images/generations", bearerHdr(masterKey), map[string]any{
		"model":  "grok-imagine-image",
		"prompt": "a cybernetic falcon",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), minimalPNGBase64)

	// 5. Hugging Face Inference Providers router
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "meta-llama/Llama-4-Scout-17B-16E-Instruct",
		"messages": []map[string]any{{"role": "user", "content": "hf chat"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "huggingface-ok")

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/embeddings", bearerHdr(masterKey), map[string]any{
		"model": "BAAI/bge-m3",
		"input": "hf embed",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.NotEmpty(t, decodeJSONMap(t, raw)["data"].([]any))

	// 6. Black Forest Labs (api.bfl.ai -> api.us1.bfl.ai regional polling + "Generating" -> "Ready" + sample download)
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/images/generations", bearerHdr(masterKey), map[string]any{
		"model":           "flux-2-pro",
		"prompt":          "alpine sunrise",
		"response_format": "b64_json",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	bflData := decodeJSONMap(t, raw)["data"].([]any)[0].(map[string]any)
	bflBytes, err := base64.StdEncoding.DecodeString(bflData["b64_json"].(string))
	require.NoError(t, err)
	assert.Equal(t, minimalPNGBytes, bflBytes)
	assert.GreaterOrEqual(t, stubs.BFLPollCount("job-1"), 2, "BFL must poll until Ready after Generating")
	assert.False(t, stubs.BFLSampleHadXKey(), "BFL sample download must not leak x-key header")

	// 7. ElevenLabs TTS & STT
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/audio/speech", bearerHdr(masterKey), map[string]any{
		"model": "eleven_multilingual_v2",
		"voice": "alloy",
		"input": "hello elevenlabs",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "elevenlabs-tts-audio")

	elBuf, elCT := buildMultipartBody(t,
		map[string]string{"model": "scribe_v2"},
		[]struct {
			fieldName string
			fileName  string
			data      []byte
		}{{fieldName: "file", fileName: "voice.wav", data: []byte("RIFF\x00\x00\x00\x00WAVE")}},
	)
	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/audio/transcriptions", map[string]string{
		"Authorization": "Bearer " + masterKey,
		"Content-Type":  elCT,
	}, elBuf)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "elevenlabs scribe transcript")

	// 8. Deepgram STT (whisper-1 -> nova-3 aliasing + keyterm) & Aura-2 TTS
	dgBuf, dgCT := buildMultipartBody(t,
		map[string]string{"model": "whisper-1", "prompt": "Ogem, Kubernetes"},
		[]struct {
			fieldName string
			fileName  string
			data      []byte
		}{{fieldName: "file", fileName: "clip.wav", data: []byte("RIFF\x00\x00\x00\x00WAVE")}},
	)
	status, _, raw = inst.doRequest(t, http.MethodPost, "/v1/audio/transcriptions", map[string]string{
		"Authorization": "Bearer " + masterKey,
		"Content-Type":  dgCT,
	}, dgBuf)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "deepgram nova3 transcript")
	dgReqs := sandbox.RequestsForHost("api.deepgram.com")
	require.NotEmpty(t, dgReqs)
	dgQuery, err := url.ParseQuery(dgReqs[0].RawQuery)
	require.NoError(t, err)
	assert.Equal(t, "nova-3", dgQuery.Get("model"), "whisper-1 must alias to nova-3 on Deepgram")
	assert.ElementsMatch(t, []string{"Ogem", "Kubernetes"}, dgQuery["keyterm"])

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/audio/speech", bearerHdr(masterKey), map[string]any{
		"model": "aura-2-thalia-en",
		"voice": "thalia",
		"input": "hello deepgram",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "deepgram-aura2-audio")

	// 9. IBM watsonx (IAM token fetch + 401 refresh retry)
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "ibm/granite-4-h-small",
		"messages": []map[string]any{{"role": "user", "content": "watsonx iam retry"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "watsonx-ok")
	assert.Equal(t, int64(2), stubs.watsonxIAMCount.Load(), "IAM token must be fetched initially and refreshed on 401")
	assert.Equal(t, int64(1), stubs.watsonxAuthRetryCount.Load())

	// 10. Azure OpenAI v1 + Entra ID Bearer auth
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "azure-v1-gpt",
		"messages": []map[string]any{{"role": "user", "content": "azure v1 entra"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "azure-v1-entra-ok")
	azReqs := sandbox.RequestsForHost("sandbox-res.openai.azure.com")
	require.NotEmpty(t, azReqs)
	assert.Equal(t, "/openai/v1/chat/completions", azReqs[0].Path)
	assert.Equal(t, "Bearer entra-sandbox-token-xyz", azReqs[0].Headers.Get("Authorization"))
	assert.Empty(t, azReqs[0].Headers.Get("api-key"))

	// 11. DeepSeek compat preset
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "deepseek-chat",
		"messages": []map[string]any{{"role": "user", "content": "deepseek compat"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "deepseek-compat-ok")

	// 12. Cohere v2 chat + embed
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "command-a-03-2025",
		"messages": []map[string]any{{"role": "user", "content": "cohere chat"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "cohere-v2-ok")

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/embeddings", bearerHdr(masterKey), map[string]any{
		"model": "embed-v4.0",
		"input": "cohere embed",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.NotEmpty(t, decodeJSONMap(t, raw)["data"].([]any))

	sandbox.AssertNoUnexpectedEgress(t)
}

// =============================================================================
// 6. Zero-Config Auto-Discovery + Virtual Keys + MCP + Admin + Metrics + SIGHUP Hot-Reload
// =============================================================================

func TestSandboxE2E_ZeroConfigMCPAdminVirtualKeysAndReload(t *testing.T) {
	sandbox := newSandboxProxy(t)
	stubs := newStubSuite(t, sandbox)

	// --- Part A: Zero-Config Boot (NO config.yaml; auto-discovers OpenAI + DeepSeek from env) ---
	const zeroKey = "ogem-master-zeroconf-e2e"
	zeroInst := startSandboxedOgem(t, sandbox, "", []string{
		"OPEN_GEMINI_API_KEY=" + zeroKey,
		"OPENAI_API_KEY=sk-openai-zero",
		"DEEPSEEK_API_KEY=sk-deepseek-zero",
	})

	status, _, raw := zeroInst.doRequest(t, http.MethodGet, "/v1/models", bearerHdr(zeroKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "gpt-6.2-sol")
	assert.Contains(t, string(raw), "deepseek-chat")

	status, _, raw = zeroInst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(zeroKey), map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "zero-config openai"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "openai-ok:gpt-6.2-sol")

	status, _, raw = zeroInst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(zeroKey), map[string]any{
		"model":    "deepseek-chat",
		"messages": []map[string]any{{"role": "user", "content": "zero-config deepseek"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "deepseek-compat-ok")

	zeroInst.Stop(t)

	// --- Part B: Virtual Keys + MCP Streamable HTTP + Admin Console + Metrics + SIGHUP Hot-Reload ---
	const masterKey = "ogem-master-platform-e2e"
	makeCfg := func(extraAlias string) string {
		aliases := `  alias-v1: gpt-6.2-sol`
		if extraAlias != "" {
			aliases += "\n  " + extraAlias
		}
		return fmt.Sprintf(`
allow_unauthenticated: false
enable_virtual_keys: true
enable_metrics: true
ping_interval: "0"
model_aliases:
%s
mcp_servers:
  - name: "local"
    url: %q
    timeout: "10s"
    enabled: true
    allow_private_networks: true
providers:
  openai:
    regions:
      openai:
        models:
          - name: "gpt-6.2-sol"
            rate_key: "gpt-6.2-sol"
            rpm: 1000
            tpm: 1000000
          - name: "gpt-5.4-mini"
            rate_key: "gpt-5.4-mini"
            rpm: 1000
            tpm: 1000000
`, aliases, stubs.MCPURL())
	}

	inst := startSandboxedOgem(t, sandbox, makeCfg(""), []string{
		"OPEN_GEMINI_API_KEY=" + masterKey,
		"MASTER_API_KEY=" + masterKey,
		"OPENAI_API_KEY=sk-openai-platform",
	})

	// 1. Virtual Key lifecycle: 401 missing key, 403 disallowed model, 200 allowed model
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", nil, map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "unauth"}},
	})
	require.Equal(t, http.StatusUnauthorized, status, string(raw))

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/keys", bearerHdr(masterKey), map[string]any{
		"name":   "scoped-sandbox-vk",
		"models": []string{"gpt-6.2-sol"},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	vkValue := decodeJSONMap(t, raw)["key"].(string)
	require.NotEmpty(t, vkValue)

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(vkValue), map[string]any{
		"model":    "gpt-5.4-mini",
		"messages": []map[string]any{{"role": "user", "content": "disallowed model"}},
	})
	require.Equal(t, http.StatusForbidden, status, string(raw))

	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(vkValue), map[string]any{
		"model":    "gpt-6.2-sol",
		"messages": []map[string]any{{"role": "user", "content": "allowed model"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	// 2. MCP Streamable HTTP /v1/mcp
	mcpBaseHdr := func(extra map[string]string) map[string]string {
		h := map[string]string{
			"Authorization":        "Bearer " + masterKey,
			"Accept":               "application/json, text/event-stream",
			"Content-Type":         "application/json",
			"MCP-Protocol-Version": "2025-11-25",
		}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}

	// Origin 403
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/mcp", mcpBaseHdr(map[string]string{
		"Origin": "https://evil.example",
	}), map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25"}})
	require.Equal(t, http.StatusForbidden, status, string(raw))

	// Unsupported MCP-Protocol-Version 400
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/mcp", mcpBaseHdr(map[string]string{
		"MCP-Protocol-Version": "1999-01-01",
	}), map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	require.Equal(t, http.StatusBadRequest, status, string(raw))

	// initialize -> Mcp-Session-Id
	status, hdrs, raw := inst.doJSON(t, http.MethodPost, "/v1/mcp", mcpBaseHdr(nil), map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "sandbox-client", "version": "1.0"},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	mcpSessionID := hdrs.Get("Mcp-Session-Id")
	require.NotEmpty(t, mcpSessionID)

	sessHdr := mcpBaseHdr(map[string]string{"Mcp-Session-Id": mcpSessionID})

	// notifications/initialized -> 202
	status, _, _ = inst.doJSON(t, http.MethodPost, "/v1/mcp", sessHdr, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	require.Equal(t, http.StatusAccepted, status)

	// tools/list
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/mcp", sessHdr, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "local.echo_tool")

	// tools/call
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/mcp", sessHdr, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "local.echo_tool", "arguments": map[string]any{"text": "mcp-e2e"}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "mcp-echo:mcp-e2e")

	// resources/list
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/mcp", sessHdr, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "resources/list",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "file:///sandbox/readme.txt")

	// prompts/list
	status, _, raw = inst.doJSON(t, http.MethodPost, "/v1/mcp", sessHdr, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "prompts/list",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, string(raw), "local.summarize")

	// DELETE /v1/mcp -> 204
	status, _, raw = inst.doRequest(t, http.MethodDelete, "/v1/mcp", map[string]string{
		"Authorization":        "Bearer " + masterKey,
		"Mcp-Session-Id":       mcpSessionID,
		"MCP-Protocol-Version": "2025-11-25",
	}, nil)
	require.Equal(t, http.StatusNoContent, status, string(raw))

	// 3. Admin console HTML + /admin/api/providers (137) + /admin/api/accounts + /metrics
	status, hdrs, raw = inst.doRequest(t, http.MethodGet, "/admin", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Contains(t, hdrs.Get("Content-Type"), "text/html")
	assert.Contains(t, strings.ToLower(string(raw)), "ogem")

	status, _, raw = inst.doRequest(t, http.MethodGet, "/admin/api/providers", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	provObj := decodeJSONMap(t, raw)
	assert.Equal(t, float64(137), provObj["total"], "Ogem must expose all 137 built-in providers")

	status, _, raw = inst.doRequest(t, http.MethodGet, "/admin/api/accounts", bearerHdr(masterKey), nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	accts := decodeJSONMap(t, raw)["accounts"].([]any)
	require.NotEmpty(t, accts)

	status, _, raw = inst.doRequest(t, http.MethodGet, "/metrics", nil, nil)
	require.Equal(t, http.StatusOK, status)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	foundMetric := false
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "go_goroutines ") || strings.HasPrefix(scanner.Text(), "ogem_") {
			foundMetric = true
			break
		}
	}
	assert.True(t, foundMetric, "expected Prometheus metrics output on /metrics")

	// 4. Live SIGHUP hot-reload: alias-v2 initially missing, becomes routable after SIGHUP
	status, _, _ = inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
		"model":    "alias-v2",
		"messages": []map[string]any{{"role": "user", "content": "before reload"}},
	})
	require.NotEqual(t, http.StatusOK, status, "alias-v2 must not exist before SIGHUP")

	require.NoError(t, os.WriteFile(inst.configPath, []byte(makeCfg("alias-v2: gpt-5.4-mini")), 0o600))
	require.NoError(t, inst.cmd.Process.Signal(syscall.SIGHUP))

	var reloadedBody string
	require.Eventually(t, func() bool {
		st, _, b := inst.doJSON(t, http.MethodPost, "/v1/chat/completions", bearerHdr(masterKey), map[string]any{
			"model":    "alias-v2",
			"messages": []map[string]any{{"role": "user", "content": "after SIGHUP"}},
		})
		if st == http.StatusOK {
			reloadedBody = string(b)
			return true
		}
		return false
	}, 5*time.Second, 50*time.Millisecond, "alias-v2 should route after live SIGHUP hot-reload")
	assert.Contains(t, reloadedBody, "openai-ok:gpt-5.4-mini")

	sandbox.AssertNoUnexpectedEgress(t)
}
