package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/auth"
)

// TestStdioMCPHelperProcess is invoked as a subprocess by StdioClient tests when
// GO_WANT_STDIO_MCP_HELPER=1 is set in the environment. It implements a real
// newline-delimited JSON-RPC 2.0 MCP server over stdin/stdout.
func TestStdioMCPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_STDIO_MCP_HELPER") != "1" {
		return
	}

	var writeMu sync.Mutex
	writeResp := func(resp JSONRPCResponse) {
		data, err := json.Marshal(resp)
		if err != nil {
			return
		}
		writeMu.Lock()
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", data)
		writeMu.Unlock()
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)

	var wg sync.WaitGroup
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req JSONRPCRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			// Notification (e.g. notifications/initialized)
			continue
		}

		wg.Add(1)
		go func(r JSONRPCRequest) {
			defer wg.Done()
			switch r.Method {
			case "initialize":
				writeResp(JSONRPCResponse{
					JSONRPC: JSONRPCVersion,
					ID:      r.ID,
					Result: InitializeResult{
						ProtocolVersion: ProtocolVersion,
						ServerInfo:      ServerInfo{Name: "helper-stdio", Version: "1.0.0"},
						Capabilities: ServerCapabilities{
							Tools:     &ToolsCapability{},
							Resources: &ResourcesCapability{},
							Prompts:   &PromptsCapability{},
						},
					},
				})
			case "tools/list":
				writeResp(JSONRPCResponse{
					JSONRPC: JSONRPCVersion,
					ID:      r.ID,
					Result: ToolsListResult{
						Tools: []ToolDefinition{
							{
								Name:        "echo",
								Description: "Echo input text from local stdio subprocess",
								InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"delay_ms":{"type":"integer"}}}`),
							},
							{
								Name:        "env_check",
								Description: "Return configured custom env var",
							},
						},
					},
				})
			case "tools/call":
				var params ToolCallParams
				_ = json.Unmarshal(r.Params, &params)
				var args struct {
					Text    string `json:"text"`
					DelayMS int    `json:"delay_ms"`
				}
				_ = json.Unmarshal(params.Arguments, &args)
				if args.DelayMS > 0 {
					time.Sleep(time.Duration(args.DelayMS) * time.Millisecond)
				}
				out := args.Text
				if params.Name == "env_check" {
					out = os.Getenv("MCP_TEST_ENV_VAL")
				}
				writeResp(JSONRPCResponse{
					JSONRPC: JSONRPCVersion,
					ID:      r.ID,
					Result: ToolCallResult{
						Content: []ContentItem{{Type: "text", Text: out}},
					},
				})
			case "resources/list":
				writeResp(JSONRPCResponse{
					JSONRPC: JSONRPCVersion,
					ID:      r.ID,
					Result: ResourcesListResult{
						Resources: []ResourceDefinition{
							{URI: "stdio://readme", Name: "README"},
						},
					},
				})
			case "resources/read":
				var params ResourceReadParams
				_ = json.Unmarshal(r.Params, &params)
				writeResp(JSONRPCResponse{
					JSONRPC: JSONRPCVersion,
					ID:      r.ID,
					Result: ResourceReadResult{
						Contents: []ResourceContent{{URI: params.URI, Text: "stdio resource content"}},
					},
				})
			case "prompts/list":
				writeResp(JSONRPCResponse{
					JSONRPC: JSONRPCVersion,
					ID:      r.ID,
					Result: PromptsListResult{
						Prompts: []PromptDefinition{{Name: "greet", Description: "Greeting prompt"}},
					},
				})
			case "prompts/get":
				var params PromptGetParams
				_ = json.Unmarshal(r.Params, &params)
				writeResp(JSONRPCResponse{
					JSONRPC: JSONRPCVersion,
					ID:      r.ID,
					Result: PromptGetResult{
						Messages: []PromptMessage{
							{Role: "user", Content: ContentItem{Type: "text", Text: "Hello " + params.Arguments["name"]}},
						},
					},
				})
			default:
				writeResp(JSONRPCResponse{
					JSONRPC: JSONRPCVersion,
					ID:      r.ID,
					Error:   &JSONRPCError{Code: ErrCodeMethodNotFound, Message: "method not found"},
				})
			}
		}(req)
	}
	wg.Wait()
	os.Exit(0)
}

func helperStdioServerConfig(name string, timeout time.Duration) ServerConfig {
	return ServerConfig{
		Name:      name,
		Transport: TransportStdio,
		Command:   os.Args[0],
		Args:      []string{"-test.run=^TestStdioMCPHelperProcess$"},
		Env: []string{
			"GO_WANT_STDIO_MCP_HELPER=1",
			"MCP_TEST_ENV_VAL=stdio-env-ok",
		},
		Timeout: timeout,
		Enabled: true,
	}
}

func TestStdioClientLifecycleConcurrencyAndTimeout(t *testing.T) {
	client, err := NewStdioClient(helperStdioServerConfig("local", 3*time.Second))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	ctx := context.Background()

	// Tools list & env check.
	tools, err := client.ListTools(ctx)
	require.NoError(t, err)
	require.Len(t, tools, 2)

	envRes, err := client.CallTool(ctx, "env_check", json.RawMessage(`{}`))
	require.NoError(t, err)
	require.Len(t, envRes.Content, 1)
	assert.Equal(t, "stdio-env-ok", envRes.Content[0].Text)

	// Resources & prompts.
	resources, err := client.ListResources(ctx)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	readRes, err := client.ReadResource(ctx, "stdio://readme")
	require.NoError(t, err)
	assert.Equal(t, "stdio resource content", readRes.Contents[0].Text)

	prompts, err := client.ListPrompts(ctx)
	require.NoError(t, err)
	require.Len(t, prompts, 1)
	promptRes, err := client.GetPrompt(ctx, "greet", map[string]string{"name": "ogem"})
	require.NoError(t, err)
	assert.Equal(t, "Hello ogem", promptRes.Messages[0].Content.Text)

	// Concurrent out-of-order request-ID correlation.
	const workers = 16
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			delay := ((workers - idx) % 5) * 15
			want := fmt.Sprintf("msg-%02d", idx)
			args := fmt.Sprintf(`{"text":%q,"delay_ms":%d}`, want, delay)
			res, callErr := client.CallTool(ctx, "echo", json.RawMessage(args))
			require.NoError(t, callErr)
			require.Len(t, res.Content, 1)
			assert.Equal(t, want, res.Content[0].Text)
		}(i)
	}
	wg.Wait()

	// Per-request timeout.
	shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = client.CallTool(shortCtx, "echo", json.RawMessage(`{"text":"slow","delay_ms":400}`))
	assert.Error(t, err)

	// Close is idempotent and cleanly terminates subprocess.
	require.NoError(t, client.Close())
	require.NoError(t, client.Close())
	_, err = client.CallTool(ctx, "echo", json.RawMessage(`{"text":"after-close"}`))
	assert.ErrorIs(t, err, ErrGatewayClosed)
}

func TestGatewayMixedHTTPAndStdioFederation(t *testing.T) {
	httpUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  InitializeResult{ProtocolVersion: ProtocolVersion},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result: ToolsListResult{
					Tools: []ToolDefinition{{Name: "remote_ping", Description: "Ping remote HTTP server"}},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  ToolCallResult{Content: []ContentItem{{Type: "text", Text: "pong"}}},
			})
		}
	}))
	defer httpUpstream.Close()

	gw, err := NewGateway([]ServerConfig{
		{
			Name:                 "remote",
			URL:                  httpUpstream.URL,
			Enabled:              true,
			AllowPrivateNetworks: true,
		},
		helperStdioServerConfig("local", 5*time.Second),
	}, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	tools, err := gw.ListTools(context.Background())
	require.NoError(t, err)
	names := make([]string, 0, len(tools))
	for _, td := range tools {
		names = append(names, td.Name)
	}
	assert.Contains(t, names, "remote.remote_ping")
	assert.Contains(t, names, "local.echo")

	res, err := gw.CallTool(context.Background(), "local.echo", json.RawMessage(`{"text":"hello-stdio"}`))
	require.NoError(t, err)
	assert.Equal(t, "hello-stdio", res.Content[0].Text)
}

func TestLegacyHTTPAndSSETransport(t *testing.T) {
	gw, err := NewGateway([]ServerConfig{
		helperStdioServerConfig("local", 5*time.Second),
	}, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/mcp/sse", gw.HandleLegacySSE)
	mux.HandleFunc("/v1/mcp/messages", gw.HandleLegacyMessages)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()

	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/mcp/sse", nil)
	require.NoError(t, err)
	sseResp, err := http.DefaultClient.Do(sseReq)
	require.NoError(t, err)
	defer func() { _ = sseResp.Body.Close() }()
	require.Equal(t, http.StatusOK, sseResp.StatusCode)
	assert.Contains(t, sseResp.Header.Get("Content-Type"), "text/event-stream")

	type sseFrame struct {
		event string
		data  string
	}
	frames := make(chan sseFrame, 16)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		var ev, data string
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if ev != "" || data != "" {
					frames <- sseFrame{event: ev, data: data}
					ev, data = "", ""
				}
				continue
			}
			if strings.HasPrefix(line, "event:") {
				ev = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
		close(frames)
	}()

	// 1. Expect initial endpoint event with sessionId.
	var epFrame sseFrame
	select {
	case epFrame = <-frames:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE endpoint event")
	}
	assert.Equal(t, "endpoint", epFrame.event)
	require.True(t, strings.HasPrefix(epFrame.data, "/v1/mcp/messages?sessionId="))

	msgURL := ts.URL + epFrame.data

	// 2. POST initialize -> 202 Accepted, response arrives on SSE stream.
	postRPC := func(body string) *http.Response {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost, msgURL, strings.NewReader(body))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		return resp
	}

	initResp := postRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	assert.Equal(t, http.StatusAccepted, initResp.StatusCode)
	_ = initResp.Body.Close()

	select {
	case frame := <-frames:
		assert.Equal(t, "message", frame.event)
		assert.Contains(t, frame.data, GatewayServerName)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initialize response on SSE")
	}

	// 3. POST tools/call -> 202 Accepted, tool output arrives on SSE stream.
	callResp := postRPC(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"local.echo","arguments":{"text":"via-sse"}}}`)
	assert.Equal(t, http.StatusAccepted, callResp.StatusCode)
	_ = callResp.Body.Close()

	select {
	case frame := <-frames:
		assert.Equal(t, "message", frame.event)
		assert.Contains(t, frame.data, "via-sse")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tools/call response on SSE")
	}

	// 4. Cross-caller isolation: another VirtualKey identity cannot post to this SSE session.
	otherReq := httptest.NewRequest(http.MethodPost, epFrame.data, strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"ping"}`))
	otherReq.Header.Set("Content-Type", "application/json")
	otherReq = otherReq.WithContext(auth.WithIdentity(otherReq.Context(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "vk-other"})))
	otherRec := httptest.NewRecorder()
	gw.HandleLegacyMessages(otherRec, otherReq)
	assert.Equal(t, http.StatusNotFound, otherRec.Code)

	// 5. Missing sessionId returns 400.
	noSidReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/messages", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"ping"}`))
	noSidReq.Header.Set("Content-Type", "application/json")
	noSidRec := httptest.NewRecorder()
	gw.HandleLegacyMessages(noSidRec, noSidReq)
	assert.Equal(t, http.StatusBadRequest, noSidRec.Code)

	sseCancel()
}
