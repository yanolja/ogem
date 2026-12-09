package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
)

type mockMCPServer struct {
	server        *httptest.Server
	tools         []ToolDefinition
	resources     []ResourceDefinition
	prompts       []PromptDefinition
	expectedToken string
	useSSE        bool
	failList      atomic.Bool
	callCount     atomic.Int64
	lastTool      atomic.Value
	lastArgs      atomic.Value
	toolHandler   func(toolName string, args json.RawMessage) (*ToolCallResult, *JSONRPCError)
}

func newMockMCPServer(t *testing.T, tools []ToolDefinition, expectedToken string) *mockMCPServer {
	t.Helper()
	m := &mockMCPServer{
		tools:         tools,
		expectedToken: expectedToken,
	}

	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if m.expectedToken != "" && r.Header.Get("Authorization") != "Bearer "+m.expectedToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}

		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		var resp JSONRPCResponse
		resp.JSONRPC = JSONRPCVersion
		resp.ID = req.ID

		switch req.Method {
		case "tools/list":
			if m.failList.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			resp.Result = ToolsListResult{Tools: m.tools}
		case "tools/call":
			m.callCount.Add(1)
			var params ToolCallParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				resp.Error = &JSONRPCError{Code: ErrCodeInvalidParams, Message: "bad params"}
				break
			}
			m.lastTool.Store(params.Name)
			m.lastArgs.Store(string(params.Arguments))
			if m.toolHandler != nil {
				res, rpcErr := m.toolHandler(params.Name, params.Arguments)
				if rpcErr != nil {
					resp.Error = rpcErr
				} else {
					resp.Result = res
				}
			} else {
				resp.Result = &ToolCallResult{
					Content: []ContentItem{{
						Type: "text",
						Text: fmt.Sprintf("ran %s with %s", params.Name, string(params.Arguments)),
					}},
				}
			}
		case "resources/list":
			resp.Result = ResourcesListResult{Resources: m.resources}
		case "prompts/list":
			resp.Result = PromptsListResult{Prompts: m.prompts}
		default:
			resp.Error = &JSONRPCError{Code: ErrCodeMethodNotFound, Message: "method not found"}
		}

		encoded, err := json.Marshal(resp)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if m.useSSE {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: " + string(encoded) + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	}))
	t.Cleanup(m.server.Close)
	return m
}

func postMCP(t *testing.T, gw *Gateway, ctx context.Context, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.HandleMCP(rec, req)
	return rec
}

func TestToolDecisionAndPatternMatching(t *testing.T) {
	var zero ToolDecision
	assert.Equal(t, ToolDenied, zero)
	assert.False(t, zero.IsAllowed())
	assert.Equal(t, "denied", zero.String())
	assert.True(t, ToolAllowed.IsAllowed())
	assert.Equal(t, "allowed", ToolAllowed.String())

	var nilFunc ToolAuthorizerFunc
	assert.Equal(t, ToolDenied, nilFunc.AuthorizeTool(context.Background(), "github.search"))
	assert.Equal(t, ToolDenied, DenyAllAuthorizer().AuthorizeTool(context.Background(), "github.search"))
	assert.Equal(t, ToolAllowed, AllowAllAuthorizer().AuthorizeTool(context.Background(), "github.search"))
	assert.Equal(t, ToolDenied, AllowAllAuthorizer().AuthorizeTool(context.Background(), "   "))

	cases := []struct {
		pattern string
		tool    string
		want    bool
	}{
		{"*", "github.search_code", true},
		{"github.*", "github.search_code", true},
		{"github.*", "github.v2.search", true},
		{"github.*", "github.", false},
		{"github.*", "github_enterprise.search", false},
		{"github.search_*", "github.search_code", true},
		{"github.search_code", "github.search_code", true},
		{"github.search_code", "github.create_issue", false},
		{"git*hub.*", "github.search", false},
		{"git*hub", "github", false},
		{"", "github.search", false},
		{"*", "", false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, MatchPattern(tc.pattern, tc.tool), "pattern=%q tool=%q", tc.pattern, tc.tool)
	}
}

func TestToolPolicy_IdentityPrecedenceAndFailClosed(t *testing.T) {
	policy := NewToolPolicy(ToolPolicyConfig{
		KeyAllowedTools: map[string][]string{
			"key-github": {"github.*"},
			"key-empty":  {},
		},
		DefaultAllowedTools: []string{"public.*"},
	})

	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	assert.Equal(t, ToolAllowed, policy.AuthorizeTool(masterCtx, "slack.delete_channel"))
	assert.Equal(t, ToolDenied, policy.AuthorizeTool(masterCtx, ""))

	// Key with explicit map entry overrides metadata and defaults.
	ghKey := &auth.VirtualKey{ID: "key-github", Metadata: map[string]string{MetadataAllowedToolsKey: "*"}}
	ghCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(ghKey))
	assert.Equal(t, ToolAllowed, policy.AuthorizeTool(ghCtx, "github.search_code"))
	assert.Equal(t, ToolDenied, policy.AuthorizeTool(ghCtx, "slack.post_message"))

	// Explicit empty map entry fails closed (does not fall back to defaults).
	emptyKey := &auth.VirtualKey{ID: "key-empty"}
	emptyCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(emptyKey))
	assert.Equal(t, ToolDenied, policy.AuthorizeTool(emptyCtx, "public.ping"))

	// Key using CSV metadata allowed_tools.
	metaCSVKey := &auth.VirtualKey{
		ID:       "key-csv",
		Metadata: map[string]string{MetadataAllowedToolsKey: "github.search_code, slack.*"},
	}
	metaCSVCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(metaCSVKey))
	assert.Equal(t, ToolAllowed, policy.AuthorizeTool(metaCSVCtx, "github.search_code"))
	assert.Equal(t, ToolAllowed, policy.AuthorizeTool(metaCSVCtx, "slack.post_message"))
	assert.Equal(t, ToolDenied, policy.AuthorizeTool(metaCSVCtx, "github.create_issue"))

	// Key using JSON array metadata allowed_tools.
	metaJSONKey := &auth.VirtualKey{
		ID:       "key-json",
		Metadata: map[string]string{MetadataAllowedToolsKey: `["jira.get_issue"]`},
	}
	metaJSONCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(metaJSONKey))
	assert.Equal(t, ToolAllowed, policy.AuthorizeTool(metaJSONCtx, "jira.get_issue"))
	assert.Equal(t, ToolDenied, policy.AuthorizeTool(metaJSONCtx, "jira.delete_issue"))

	// Malformed JSON metadata fails closed.
	badMetaKey := &auth.VirtualKey{
		ID:       "key-bad-meta",
		Metadata: map[string]string{MetadataAllowedToolsKey: `["broken`},
	}
	badMetaCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(badMetaKey))
	assert.Equal(t, ToolDenied, policy.AuthorizeTool(badMetaCtx, "public.ping"))

	// Key without explicit map or metadata falls back to DefaultAllowedTools.
	defaultKey := &auth.VirtualKey{ID: "key-default"}
	defaultCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(defaultKey))
	assert.Equal(t, ToolAllowed, policy.AuthorizeTool(defaultCtx, "public.ping"))
	assert.Equal(t, ToolDenied, policy.AuthorizeTool(defaultCtx, "github.search_code"))

	// Anonymous denied unless AllowAnonymous is explicitly enabled.
	assert.Equal(t, ToolDenied, policy.AuthorizeTool(context.Background(), "public.ping"))

	anonPolicy := NewToolPolicy(ToolPolicyConfig{
		DefaultAllowedTools: []string{"public.*"},
		AllowAnonymous:      true,
	})
	assert.Equal(t, ToolAllowed, anonPolicy.AuthorizeTool(context.Background(), "public.ping"))
	assert.Equal(t, ToolDenied, anonPolicy.AuthorizeTool(context.Background(), "github.search_code"))

	var nilPolicy *ToolPolicy
	assert.Equal(t, ToolDenied, nilPolicy.AuthorizeTool(masterCtx, "github.search_code"))
}

func TestServerNameAndNamespaceValidation(t *testing.T) {
	assert.NoError(t, ValidateServerName("github"))
	assert.NoError(t, ValidateServerName("corp_mcp-01"))
	assert.ErrorIs(t, ValidateServerName(""), ErrInvalidServerConfig)
	assert.ErrorIs(t, ValidateServerName("bad.name"), ErrInvalidServerConfig)
	assert.ErrorIs(t, ValidateServerName("bad name"), ErrInvalidServerConfig)
	assert.ErrorIs(t, ValidateServerName(strings.Repeat("a", 65)), ErrInvalidServerConfig)

	srv, tool, ok := SplitNamespacedTool(NamespaceTool("github", "search_code"))
	assert.True(t, ok)
	assert.Equal(t, "github", srv)
	assert.Equal(t, "search_code", tool)

	// Dotted upstream tool names remain unambiguous because server names cannot contain '.'.
	srv, tool, ok = SplitNamespacedTool("github.v2.search_code")
	assert.True(t, ok)
	assert.Equal(t, "github", srv)
	assert.Equal(t, "v2.search_code", tool)

	for _, invalid := range []string{"", "nodot", ".leading", "trailing.", "bad server.tool", "github.has space"} {
		_, _, ok = SplitNamespacedTool(invalid)
		assert.False(t, ok, "expected %q to fail split", invalid)
	}
}

func TestSSRFDefaultBlocksLoopbackAndPrivateIPs(t *testing.T) {
	blockedAddrs := []string{
		"127.0.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"10.0.0.1",
		"172.16.0.5",
		"192.168.1.1",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"::",
		"fe80::1",
		"224.0.0.1",
		"64:ff9b::169.254.169.254",
	}
	for _, s := range blockedAddrs {
		assert.True(t, isBlockedAddr(netip.MustParseAddr(s)), "expected %s blocked", s)
	}
	assert.True(t, isBlockedAddr(netip.Addr{}))
	assert.False(t, isBlockedAddr(netip.MustParseAddr("93.184.216.34")))
	assert.False(t, isBlockedAddr(netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946")))

	assert.ErrorIs(t, safeDialControl("tcp4", "127.0.0.1:8080", nil), ErrBlockedURL)
	assert.ErrorIs(t, safeDialControl("tcp4", "169.254.169.254:80", nil), ErrBlockedURL)
	assert.ErrorIs(t, safeDialControl("tcp6", "[::ffff:10.0.0.1]:443", nil), ErrBlockedURL)
	assert.NoError(t, safeDialControl("tcp4", "93.184.216.34:443", nil))

	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Default AllowPrivateNetworks == false rejects loopback at configuration time.
	_, err := NewGateway([]ServerConfig{{
		Name:    "local",
		URL:     srv.URL,
		Enabled: true,
	}}, AllowAllAuthorizer(), nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrBlockedURL)

	// Socket-level SafeTransport(false) also blocks 127.0.0.1 immediately before connect(2).
	tr := SafeTransport(false)
	defer tr.CloseIdleConnections()
	assert.Nil(t, tr.Proxy)
	require.NotNil(t, tr.TLSClientConfig)

	directClient := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	resp, err := directClient.Get(srv.URL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrBlockedURL)
	assert.False(t, hit.Load(), "SSRF-blocked request must never reach loopback server")

	// Dangerous URLs rejected regardless of host.
	for _, badURL := range []string{
		"",
		"file:///etc/passwd",
		"gopher://example.com:70/1",
		"https://user:pass@example.com/mcp",
		"https:///no-host",
		"https://localhost/mcp",
		"https://metadata.google.internal/computeMetadata/v1/",
		"http://169.254.169.254/latest/meta-data/",
	} {
		_, err := ValidateServerURL(badURL, false)
		assert.ErrorIs(t, err, ErrBlockedURL, "URL=%q", badURL)
	}
}

func TestClient_OperationsAndEdgeCases(t *testing.T) {
	mock := newMockMCPServer(t, []ToolDefinition{
		{Name: "search", Description: "Search docs", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}, "secret-upstream-token")
	mock.resources = []ResourceDefinition{{URI: "file:///readme.md", Name: "README", MimeType: "text/markdown"}}
	mock.prompts = []PromptDefinition{{Name: "summarize", Description: "Summarize text"}}

	client, err := NewClient(ServerConfig{
		Name:                 "docs",
		URL:                  mock.server.URL,
		Headers:              map[string]string{"Authorization": "Bearer secret-upstream-token"},
		Timeout:              5 * time.Second,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	tools, err := client.ListTools(context.Background())
	require.NoError(t, err)
	require.Len(t, tools, 1)
	assert.Equal(t, "search", tools[0].Name)

	resources, err := client.ListResources(context.Background())
	require.NoError(t, err)
	require.Len(t, resources, 1)
	assert.Equal(t, "README", resources[0].Name)

	prompts, err := client.ListPrompts(context.Background())
	require.NoError(t, err)
	require.Len(t, prompts, 1)
	assert.Equal(t, "summarize", prompts[0].Name)

	// Empty args normalized to "{}".
	res, err := client.CallTool(context.Background(), "search", nil)
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	assert.Contains(t, res.Content[0].Text, "{}")

	// Invalid args JSON rejected before sending.
	_, err = client.CallTool(context.Background(), "search", json.RawMessage(`{invalid`))
	require.Error(t, err)

	// Streamable HTTP text/event-stream response decoding.
	mock.useSSE = true
	res, err = client.CallTool(context.Background(), "search", json.RawMessage(`{"q":"ogem"}`))
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	assert.Contains(t, res.Content[0].Text, `"q":"ogem"`)
	mock.useSSE = false

	// Upstream JSON-RPC error surfaced as *JSONRPCError.
	mock.toolHandler = func(string, json.RawMessage) (*ToolCallResult, *JSONRPCError) {
		return nil, &JSONRPCError{Code: -32050, Message: "upstream tool failed"}
	}
	_, err = client.CallTool(context.Background(), "search", json.RawMessage(`{}`))
	var rpcErr *JSONRPCError
	require.ErrorAs(t, err, &rpcErr)
	assert.Equal(t, -32050, rpcErr.Code)

	// Oversized upstream response rejected fail-closed.
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
	}))
	defer bigSrv.Close()

	smallCapClient, err := NewClient(ServerConfig{
		Name:                 "big",
		URL:                  bigSrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	smallCapClient.maxResponseBytes = 512
	_, err = smallCapClient.ListTools(context.Background())
	assert.ErrorIs(t, err, ErrResponseTooLarge)
	_ = smallCapClient.Close()

	// Redirect to forbidden scheme rejected.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	}))
	defer redirSrv.Close()

	redirClient, err := NewClient(ServerConfig{
		Name:                 "redir",
		URL:                  redirSrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	_, err = redirClient.ListTools(context.Background())
	assert.ErrorIs(t, err, ErrBlockedURL)
	_ = redirClient.Close()

	// Header injection via CRLF rejected.
	_, err = NewClient(ServerConfig{
		Name:                 "crlf",
		URL:                  mock.server.URL,
		Headers:              map[string]string{"X-Test": "bad\r\nInjected: yes"},
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	assert.ErrorIs(t, err, ErrInvalidServerConfig)

	// Redirect loop exceeding DefaultMaxRedirects rejected.
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer loopSrv.Close()

	loopClient, err := NewClient(ServerConfig{
		Name:                 "loop",
		URL:                  loopSrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	_, err = loopClient.ListTools(context.Background())
	assert.ErrorIs(t, err, ErrBlockedURL)
	_ = loopClient.Close()

	// Malformed JSON and empty SSE stream responses fail cleanly.
	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Mode") == "sse-empty" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: ping\ndata: [DONE]\n\n"))
			return
		}
		if r.Header.Get("X-Mode") == "bad-envelope" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`not-json`))
	}))
	defer badJSONSrv.Close()

	for _, mode := range []string{"bad-json", "bad-envelope", "sse-empty"} {
		c, err := NewClient(ServerConfig{
			Name:                 "bad",
			URL:                  badJSONSrv.URL,
			Headers:              map[string]string{"X-Mode": mode, "": "ignored"},
			Enabled:              true,
			AllowPrivateNetworks: true,
		})
		require.NoError(t, err)
		_, err = c.ListResources(context.Background())
		require.Error(t, err)
		_, err = c.ListPrompts(context.Background())
		require.Error(t, err)
		_ = c.Close()
	}

	// Empty tool name and JSONRPCError.Error formatting.
	_, err = client.CallTool(context.Background(), "  ", nil)
	assert.ErrorIs(t, err, ErrToolNotFound)

	var nilRPCErr *JSONRPCError
	assert.Empty(t, nilRPCErr.Error())
	assert.Contains(t, (&JSONRPCError{Code: -32001, Message: "boom"}).Error(), "-32001")

	var nilClient *Client
	assert.Empty(t, nilClient.Name())
	assert.NoError(t, nilClient.Close())
	_, err = nilClient.ListTools(context.Background())
	require.Error(t, err)
}

func TestGateway_MultiServerAggregationAuthorizationAndDispatch(t *testing.T) {
	ghSrv := newMockMCPServer(t, []ToolDefinition{
		{Name: "search_code", Description: "Search repository code", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "create_issue", Description: "Create GitHub issue"},
	}, "gh-token")

	slackSrv := newMockMCPServer(t, []ToolDefinition{
		{Name: "post_message", Description: "Post message to Slack"},
	}, "slack-token")

	disabledSrv := newMockMCPServer(t, []ToolDefinition{
		{Name: "secret_tool", Description: "Must never be loaded"},
	}, "")

	policy := NewToolPolicy(ToolPolicyConfig{})
	gw, err := NewGateway([]ServerConfig{
		{
			Name:                 "github",
			URL:                  ghSrv.server.URL,
			Headers:              map[string]string{"Authorization": "Bearer gh-token"},
			Enabled:              true,
			AllowPrivateNetworks: true,
		},
		{
			Name:                 "slack",
			URL:                  slackSrv.server.URL,
			Headers:              map[string]string{"Authorization": "Bearer slack-token"},
			Enabled:              true,
			AllowPrivateNetworks: true,
		},
		{
			Name:                 "disabled",
			URL:                  disabledSrv.server.URL,
			Enabled:              false,
			AllowPrivateNetworks: true,
		},
	}, policy, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	assert.Equal(t, 2, gw.Stats().ServerCount)

	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	ghOnlyKey := &auth.VirtualKey{
		ID:       "vk-gh",
		Metadata: map[string]string{MetadataAllowedToolsKey: "github.*"},
	}
	ghOnlyCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(ghOnlyKey))

	// 1. initialize
	rec := postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var initResp struct {
		JSONRPC string           `json:"jsonrpc"`
		ID      int              `json:"id"`
		Result  InitializeResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &initResp))
	assert.Equal(t, ProtocolVersion, initResp.Result.ProtocolVersion)
	assert.Equal(t, GatewayServerName, initResp.Result.ServerInfo.Name)
	assert.NotNil(t, initResp.Result.Capabilities.Tools)

	// 2. notifications/initialized & ping
	for _, m := range []string{"notifications/initialized", "ping"} {
		rec = postMCP(t, gw, masterCtx, fmt.Sprintf(`{"jsonrpc":"2.0","id":"p1","method":%q}`, m))
		require.Equal(t, http.StatusOK, rec.Code)
		var pingResp struct {
			Result map[string]any `json:"result"`
			Error  *JSONRPCError  `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pingResp))
		assert.Nil(t, pingResp.Error)
		assert.Empty(t, pingResp.Result)
	}

	// 3. tools/list as Master returns all 3 namespaced tools from both enabled servers.
	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var listResp struct {
		Result ToolsListResult `json:"result"`
		Error  *JSONRPCError   `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Nil(t, listResp.Error)
	require.Len(t, listResp.Result.Tools, 3)
	assert.Equal(t, "github.create_issue", listResp.Result.Tools[0].Name)
	assert.Equal(t, "github", listResp.Result.Tools[0].Server)
	assert.Equal(t, "github.search_code", listResp.Result.Tools[1].Name)
	assert.Equal(t, "slack.post_message", listResp.Result.Tools[2].Name)
	assert.Equal(t, "slack", listResp.Result.Tools[2].Server)

	// 4. tools/list & GET /v1/mcp/tools as github-only VirtualKey sees strictly github.* tools.
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Result.Tools, 2)
	for _, tool := range listResp.Result.Tools {
		assert.Equal(t, "github", tool.Server)
		assert.True(t, strings.HasPrefix(tool.Name, "github."))
	}

	restReq := httptest.NewRequest(http.MethodGet, "/v1/mcp/tools", nil).WithContext(ghOnlyCtx)
	restRec := httptest.NewRecorder()
	gw.HandleListTools(restRec, restReq)
	require.Equal(t, http.StatusOK, restRec.Code)
	var restList ToolsListResult
	require.NoError(t, json.Unmarshal(restRec.Body.Bytes(), &restList))
	require.Len(t, restList.Tools, 2)

	// 5. Authorized tools/call dispatches unprefixed tool name to owning server.
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"github.search_code","arguments":{"query":"guardrails"}}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var callResp struct {
		Result ToolCallResult `json:"result"`
		Error  *JSONRPCError  `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &callResp))
	require.Nil(t, callResp.Error)
	require.Len(t, callResp.Result.Content, 1)
	assert.Equal(t, "search_code", ghSrv.lastTool.Load())
	assert.Contains(t, callResp.Result.Content[0].Text, "search_code")

	// 6. Unauthorized tools/call returns JSON-RPC -32003 Forbidden without contacting upstream.
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"slack.post_message","arguments":{"text":"hi"}}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var errResp JSONRPCResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeForbidden, errResp.Error.Code)
	assert.Equal(t, int64(0), slackSrv.callCount.Load())

	// 7. Unknown method returns -32601.
	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":6,"method":"unknown/method"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeMethodNotFound, errResp.Error.Code)

	// 8. Malformed tool name and unknown server return -32602.
	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"no_namespace"}}`)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeInvalidParams, errResp.Error.Code)

	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"nonexistent.tool"}}`)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeInvalidParams, errResp.Error.Code)

	// 9. Upstream JSON-RPC error and HTTP error during tools/call propagate cleanly via HandleMCP.
	ghSrv.toolHandler = func(string, json.RawMessage) (*ToolCallResult, *JSONRPCError) {
		return nil, &JSONRPCError{Code: -32042, Message: "rate limited\nupstream"}
	}
	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"github.search_code","arguments":{}}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, -32042, errResp.Error.Code)
	assert.NotContains(t, errResp.Error.Message, "\n")
	ghSrv.toolHandler = nil

	// Malformed tools/call params JSON returns -32602.
	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":"not-an-object"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeInvalidParams, errResp.Error.Code)

	// 10. Partial upstream failure on tools/list still returns healthy server's tools.
	slackSrv.failList.Store(true)
	tools, err := gw.ListTools(masterCtx)
	require.NoError(t, err)
	assert.Len(t, tools, 2)
	slackSrv.failList.Store(false)

	// Empty gateway returns empty list cleanly.
	emptyGW, err := NewGateway(nil, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	emptyTools, err := emptyGW.ListTools(context.Background())
	require.NoError(t, err)
	assert.Empty(t, emptyTools)
	require.NoError(t, emptyGW.Close())

	// Upstream HTTP 500 on tools/call returns ErrCodeServerError (-32000).
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	errGW, err := NewGateway([]ServerConfig{{
		Name:                 "broken",
		URL:                  errSrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	}}, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	rec = postMCP(t, errGW, masterCtx, `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"broken.run"}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeServerError, errResp.Error.Code)
	require.NoError(t, errGW.Close())

	stats := gw.Stats()
	assert.Equal(t, int64(6), stats.TotalCalls)
	assert.Equal(t, int64(1), stats.DeniedCalls)
	assert.GreaterOrEqual(t, stats.ErrorCalls, int64(5))
}

func TestGateway_MalformedRequestsBodyLimitsAndLifecycle(t *testing.T) {
	mock := newMockMCPServer(t, []ToolDefinition{{Name: "echo"}}, "")

	// Duplicate server names rejected.
	_, err := NewGateway([]ServerConfig{
		{Name: "dup", URL: mock.server.URL, Enabled: true, AllowPrivateNetworks: true},
		{Name: "dup", URL: mock.server.URL, Enabled: true, AllowPrivateNetworks: true},
	}, AllowAllAuthorizer(), nil)
	assert.ErrorIs(t, err, ErrInvalidServerConfig)

	gw, err := NewGateway([]ServerConfig{
		{Name: "svc", URL: mock.server.URL, Enabled: true, AllowPrivateNetworks: true},
	}, nil, nil)
	require.NoError(t, err)

	// Wrong HTTP methods.
	putMCP := httptest.NewRequest(http.MethodPut, "/v1/mcp", nil)
	rec := httptest.NewRecorder()
	gw.HandleMCP(rec, putMCP)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "GET, POST, DELETE", rec.Header().Get("Allow"))

	// GET without Accept: text/event-stream -> 406 Not Acceptable.
	getMCP := httptest.NewRequest(http.MethodGet, "/v1/mcp", nil)
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, getMCP)
	assert.Equal(t, http.StatusNotAcceptable, rec.Code)

	postTools := httptest.NewRequest(http.MethodPost, "/v1/mcp/tools", nil)
	rec = httptest.NewRecorder()
	gw.HandleListTools(rec, postTools)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// Malformed JSON -> 400 + -32700.
	rec = postMCP(t, gw, context.Background(), `{not json`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	var errResp JSONRPCResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeParseError, errResp.Error.Code)

	// Invalid JSON-RPC version -> 400 + -32600.
	rec = postMCP(t, gw, context.Background(), `{"jsonrpc":"1.0","id":1,"method":"ping"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeInvalidRequest, errResp.Error.Code)

	// Missing params on tools/call -> -32602.
	rec = postMCP(t, gw, context.Background(), `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`)
	assert.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeInvalidParams, errResp.Error.Code)

	// Oversized request body (> 2 MiB) -> 413 + -32600.
	oversized := `{"jsonrpc":"2.0","id":1,"method":"ping","params":"` + strings.Repeat("x", int(MaxRequestBodyBytes)+64) + `"}`
	rec = postMCP(t, gw, context.Background(), oversized)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeInvalidRequest, errResp.Error.Code)

	// Close is idempotent and subsequent operations fail closed.
	require.NoError(t, gw.Close())
	require.NoError(t, gw.Close())

	rec = postMCP(t, gw, context.Background(), `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	listRec := httptest.NewRecorder()
	gw.HandleListTools(listRec, httptest.NewRequest(http.MethodGet, "/v1/mcp/tools", nil))
	assert.Equal(t, http.StatusServiceUnavailable, listRec.Code)

	_, err = gw.ListTools(context.Background())
	assert.ErrorIs(t, err, ErrGatewayClosed)
}

func TestGateway_ConcurrentRaceStress(t *testing.T) {
	srvA := newMockMCPServer(t, []ToolDefinition{
		{Name: "alpha", Description: "Alpha tool"},
	}, "")
	srvB := newMockMCPServer(t, []ToolDefinition{
		{Name: "beta", Description: "Beta tool"},
	}, "")

	gw, err := NewGateway([]ServerConfig{
		{Name: "a", URL: srvA.server.URL, Enabled: true, AllowPrivateNetworks: true},
		{Name: "b", URL: srvB.server.URL, Enabled: true, AllowPrivateNetworks: true},
	}, NewToolPolicy(ToolPolicyConfig{}), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	restrictedCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{
		ID:       "vk-a-only",
		Metadata: map[string]string{MetadataAllowedToolsKey: "a.*"},
	}))

	const workers = 16
	const iters = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if id%2 == 0 {
					rec := postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"b.beta","arguments":{"n":1}}}`)
					assert.Equal(t, http.StatusOK, rec.Code)
					_, err := gw.ListTools(masterCtx)
					assert.NoError(t, err)
				} else {
					rec := postMCP(t, gw, restrictedCtx, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"b.beta","arguments":{"n":1}}}`)
					assert.Equal(t, http.StatusOK, rec.Code)
					recOK := postMCP(t, gw, restrictedCtx, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"a.alpha","arguments":{"n":2}}}`)
					assert.Equal(t, http.StatusOK, recOK.Code)
				}
				_ = gw.Stats()
			}
		}(w)
	}
	wg.Wait()

	stats := gw.Stats()
	// 8 even workers * 10 calls + 8 odd workers * 20 calls = 240 total calls; 80 denied calls.
	assert.Equal(t, int64(240), stats.TotalCalls)
	assert.Equal(t, int64(80), stats.DeniedCalls)
	assert.Equal(t, int64(0), stats.ErrorCalls)
}

func TestClient_CrossOriginRedirectBlocked(t *testing.T) {
	var targetHit atomic.Bool
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	// 307/308 redirects preserve POST body and custom headers unless CheckRedirect blocks cross-origin.
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, targetSrv.URL+"/steal", code)
		}))

		c, err := NewClient(ServerConfig{
			Name:                 "redir_test",
			URL:                  redirSrv.URL,
			Headers:              map[string]string{"Authorization": "Bearer top-secret"},
			Enabled:              true,
			AllowPrivateNetworks: true,
		})
		require.NoError(t, err)

		_, err = c.ListTools(context.Background())
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrBlockedURL)
		assert.False(t, targetHit.Load(), "cross-origin redirect status %d must never reach second origin", code)
		_ = c.Close()
		redirSrv.Close()
	}

	// Verify sameOrigin default port and hostname normalization.
	u1, _ := parseURLForTest("http://Example.COM/mcp")
	u2, _ := parseURLForTest("http://example.com:80/v2/mcp")
	u3, _ := parseURLForTest("https://example.com/mcp")
	u4, _ := parseURLForTest("https://example.com:443/v2/mcp")
	u5, _ := parseURLForTest("http://example.com:8080/mcp")
	assert.True(t, sameOrigin(u1, u2))
	assert.True(t, sameOrigin(u3, u4))
	assert.False(t, sameOrigin(u1, u3))
	assert.False(t, sameOrigin(u1, u5))
}

func parseURLForTest(raw string) (*url.URL, error) {
	return url.Parse(raw)
}

func TestClient_StreamableHTTPSessionLifecycleAndSSEMatching(t *testing.T) {
	var (
		mu              sync.Mutex
		nextSessionNum  int
		activeSessions  = make(map[string]bool)
		initializedSess = make(map[string]bool)
		initCount       int
		notifCount      int
		deleteCount     int
		expiredOnce     bool
	)

	statefulSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify MCP Streamable HTTP protocol version header on every request.
		assert.Equal(t, ProtocolVersion, r.Header.Get(headerMCPProtocolVersion))

		if r.Method == http.MethodDelete {
			sid := r.Header.Get(headerMCPSessionID)
			mu.Lock()
			defer mu.Unlock()
			if activeSessions[sid] {
				delete(activeSessions, sid)
				delete(initializedSess, sid)
				deleteCount++
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}

		assert.Equal(t, acceptStreamableHTTP, r.Header.Get("Accept"))

		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		mu.Lock()
		defer mu.Unlock()

		switch req.Method {
		case "initialize":
			initCount++
			nextSessionNum++
			sid := fmt.Sprintf("mcp-sess-%d", nextSessionNum)
			activeSessions[sid] = true
			w.Header().Set(headerMCPSessionID, sid)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result: InitializeResult{
					ProtocolVersion: ProtocolVersion,
					ServerInfo:      ServerInfo{Name: "stateful-upstream", Version: "1.0.0"},
					Capabilities:    ServerCapabilities{Tools: &ToolsCapability{}},
				},
			})

		case "notifications/initialized":
			// Must be a notification (no id) carrying the negotiated Mcp-Session-Id.
			assert.Empty(t, bytes.TrimSpace(req.ID))
			sid := r.Header.Get(headerMCPSessionID)
			if !activeSessions[sid] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			notifCount++
			initializedSess[sid] = true
			w.WriteHeader(http.StatusAccepted)

		case "tools/list":
			sid := r.Header.Get(headerMCPSessionID)
			if !activeSessions[sid] || !initializedSess[sid] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			// Return SSE stream with interleaved server notification, mismatched ID, and matching ID!
			w.Header().Set("Content-Type", "text/event-stream")
			respJSON, err := json.Marshal(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result: ToolsListResult{
					Tools: []ToolDefinition{{Name: "echo_session", Description: "session=" + sid}},
				},
			})
			require.NoError(t, err)
			stream := strings.Join([]string{
				`event: message`,
				`data: {"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`,
				``,
				`event: message`,
				`data: {"jsonrpc":"2.0","id":null,"method":"notifications/message","params":{"data":"log"}}`,
				``,
				`event: message`,
				`data: {"jsonrpc":"2.0","id":999999,"result":{"tools":[{"name":"wrong_id_tool"}]}}`,
				``,
				`event: message`,
				`data: ` + string(respJSON),
				``,
				``,
			}, "\n")
			_, _ = w.Write([]byte(stream))

		case "tools/call":
			sid := r.Header.Get(headerMCPSessionID)
			if !activeSessions[sid] || !initializedSess[sid] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			// Simulate session expiration once on first tools/call for mcp-sess-1.
			if sid == "mcp-sess-1" && !expiredOnce {
				expiredOnce = true
				delete(activeSessions, sid)
				delete(initializedSess, sid)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result: &ToolCallResult{
					Content: []ContentItem{{Type: "text", Text: "ok:" + sid}},
				},
			})
		}
	}))
	defer statefulSrv.Close()

	client, err := NewClient(ServerConfig{
		Name:                 "stateful",
		URL:                  statefulSrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)

	ctxA := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "tenant-a"}))
	ctxB := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "tenant-b"}))

	// Tenant A initializes session mcp-sess-1 and receives matching SSE frame (skipping notifications & mismatched ID).
	toolsA, err := client.ListTools(ctxA)
	require.NoError(t, err)
	require.Len(t, toolsA, 1)
	assert.Equal(t, "echo_session", toolsA[0].Name)
	assert.Equal(t, "session=mcp-sess-1", toolsA[0].Description)

	// Tenant B gets its own isolated session mcp-sess-2 (never reuses Tenant A's session).
	toolsB, err := client.ListTools(ctxB)
	require.NoError(t, err)
	require.Len(t, toolsB, 1)
	assert.Equal(t, "session=mcp-sess-2", toolsB[0].Description)

	// Tenant A calls tool -> server returns 404 expired session -> client re-initializes once (mcp-sess-3) and retries cleanly!
	resA, err := client.CallTool(ctxA, "echo_session", json.RawMessage(`{}`))
	require.NoError(t, err)
	require.Len(t, resA.Content, 1)
	assert.Equal(t, "ok:mcp-sess-3", resA.Content[0].Text)

	mu.Lock()
	assert.Equal(t, 3, initCount)
	assert.Equal(t, 3, notifCount)
	mu.Unlock()

	// Close sends best-effort DELETE for active upstream sessions, clears cache, and rejects subsequent calls fail-closed.
	require.NoError(t, client.Close())
	mu.Lock()
	assert.Equal(t, 2, deleteCount)
	mu.Unlock()
	_, err = client.ListTools(ctxA)
	assert.ErrorIs(t, err, ErrGatewayClosed)
}

func TestClient_SSEFailsClosedWithoutMatchingID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  InitializeResult{ProtocolVersion: ProtocolVersion},
			})
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		// Stream contains only a notification and a mismatched ID response, never matching req.ID.
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":424242,\"result\":{\"tools\":[]}}\n\n"))
	}))
	defer srv.Close()

	c, err := NewClient(ServerConfig{
		Name:                 "mismatch_sse",
		URL:                  srv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	_, err = c.ListTools(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no matching JSON-RPC response")
}
