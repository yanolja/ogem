package mcp

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/auth"
)

func TestGateway_OriginAndContentTypeValidation(t *testing.T) {
	mock := newMockMCPServer(t, []ToolDefinition{{Name: "echo"}}, "")
	gw, err := NewGateway([]ServerConfig{{
		Name:                 "svc",
		URL:                  mock.server.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	}}, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	// Nil gateway SetAllowedOrigins is a safe no-op.
	var nilGW *Gateway
	nilGW.SetAllowedOrigins([]string{"https://example.com"})

	// Cross-origin POST/GET/DELETE rejected with 403 Forbidden BEFORE executing JSON-RPC.
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"svc.echo"}}`)
		}
		req := httptest.NewRequest(method, "http://api.example.com/v1/mcp", body)
		req.Header.Set("Origin", "https://evil.attacker.test")
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		gw.HandleMCP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, "method=%s", method)
	}
	assert.Equal(t, int64(0), mock.callCount.Load(), "rejected cross-origin request must never invoke upstream")

	// Malformed Origin headers rejected with 403 Forbidden.
	malformedOrigins := []string{
		"null",
		"",
		"   ",
		"not-a-url",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"https://",
		"https://user:pass@api.example.com",
		"https://api.example.com/path",
		"https://api.example.com?query=1",
		"https://api.example.com#frag",
		"https://api.example.com:99999",
	}
	for _, origin := range malformedOrigins {
		req := httptest.NewRequest(http.MethodPost, "http://api.example.com/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header["Origin"] = []string{origin}
		rec := httptest.NewRecorder()
		gw.HandleMCP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, "origin=%q", origin)
	}

	// Multiple Origin headers rejected with 403 Forbidden.
	multiOriginReq := httptest.NewRequest(http.MethodPost, "http://api.example.com/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	multiOriginReq.Header.Set("Content-Type", "application/json")
	multiOriginReq.Header["Origin"] = []string{"https://api.example.com", "https://evil.com"}
	rec := httptest.NewRecorder()
	gw.HandleMCP(rec, multiOriginReq)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Same-host match (exact, case-insensitive, effective default port) allowed.
	sameHostCases := []struct {
		host   string
		origin string
		want   int
	}{
		{"api.example.com", "https://api.example.com", http.StatusOK},
		{"api.example.com", "HTTPS://API.EXAMPLE.COM", http.StatusOK},
		{"api.example.com:443", "https://api.example.com", http.StatusOK},
		{"api.example.com:80", "http://api.example.com", http.StatusOK},
		{"api.example.com:80", "https://api.example.com", http.StatusForbidden},
		{"api.example.com:8443", "https://api.example.com:8443", http.StatusOK},
		{"api.example.com:8443", "https://api.example.com:9443", http.StatusForbidden},
		{"api.example.com", "http://localhost:3000", http.StatusForbidden},
		// Loopback equivalence when AllowedOrigins is empty and Host is loopback.
		{"127.0.0.1:8080", "http://localhost:3000", http.StatusOK},
		{"localhost:8080", "http://127.0.0.1:5173", http.StatusOK},
		{"[::1]:8080", "http://localhost:3000", http.StatusOK},
		{"127.0.0.1:8080", "https://evil.com", http.StatusForbidden},
	}
	for _, tc := range sameHostCases {
		req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Host = tc.host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		gw.HandleMCP(rec, req)
		assert.Equal(t, tc.want, rec.Code, "host=%q origin=%q", tc.host, tc.origin)
	}

	// Explicit AllowedOrigins configuration.
	gw.SetAllowedOrigins([]string{"https://app.trusted.io", "https://ADMIN.trusted.io:8443", "not-valid-ignored"})

	allowedCases := []struct {
		host   string
		origin string
		want   int
	}{
		{"api.example.com", "https://app.trusted.io", http.StatusOK},
		{"api.example.com", "HTTPS://APP.TRUSTED.IO", http.StatusOK},
		{"api.example.com", "https://admin.trusted.io:8443", http.StatusOK},
		{"api.example.com", "https://admin.trusted.io", http.StatusForbidden},
		{"api.example.com", "http://app.trusted.io", http.StatusForbidden},
		// Same-host still permitted.
		{"api.example.com", "https://api.example.com", http.StatusOK},
		// Loopback equivalence disabled when AllowedOrigins is non-empty.
		{"127.0.0.1:8080", "http://localhost:3000", http.StatusForbidden},
		{"127.0.0.1:8080", "http://127.0.0.1:8080", http.StatusOK},
	}
	for _, tc := range allowedCases {
		req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Host = tc.host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		gw.HandleMCP(rec, req)
		assert.Equal(t, tc.want, rec.Code, "host=%q origin=%q", tc.host, tc.origin)
	}

	// Clearing AllowedOrigins restores loopback equivalence.
	gw.SetAllowedOrigins(nil)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://localhost:3000")
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	// Content-Type validation on POST (415 Unsupported Media Type for non-JSON).
	ctCases := []struct {
		ct   []string
		want int
	}{
		{nil, http.StatusOK},
		{[]string{"application/json"}, http.StatusOK},
		{[]string{"application/json; charset=utf-8"}, http.StatusOK},
		{[]string{"APPLICATION/JSON"}, http.StatusOK},
		{[]string{"text/plain"}, http.StatusUnsupportedMediaType},
		{[]string{"application/x-www-form-urlencoded"}, http.StatusUnsupportedMediaType},
		{[]string{"multipart/form-data; boundary=abc"}, http.StatusUnsupportedMediaType},
		{[]string{"text/html"}, http.StatusUnsupportedMediaType},
		{[]string{";;;invalid"}, http.StatusUnsupportedMediaType},
		{[]string{"application/json", "text/plain"}, http.StatusUnsupportedMediaType},
	}
	for _, tc := range ctCases {
		req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if tc.ct != nil {
			req.Header["Content-Type"] = tc.ct
		}
		rec := httptest.NewRecorder()
		gw.HandleMCP(rec, req)
		assert.Equal(t, tc.want, rec.Code, "ct=%v", tc.ct)
	}

	// Helper unit edge cases for splitHostMaybePort / hostMatchesOrigin.
	_, _, ok := splitHostMaybePort("")
	assert.False(t, ok)
	_, _, ok = splitHostMaybePort("[]")
	assert.False(t, ok)
	_, _, ok = splitHostMaybePort("bad:host:no:brackets")
	assert.False(t, ok)
	h, p, ok := splitHostMaybePort("[::1]")
	assert.True(t, ok)
	assert.Equal(t, "::1", h)
	assert.Empty(t, p)
	assert.False(t, hostMatchesOrigin(nil, "example.com"))
}

func TestGateway_ProtocolVersionValidationAndNegotiation(t *testing.T) {
	gw, err := NewGateway(nil, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	// Unsupported MCP-Protocol-Version header returns 400 Bad Request across POST, GET, DELETE.
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		for _, badVer := range [][]string{{"2024-11-05"}, {"1999-01-01"}, {""}, {ProtocolVersion20250618, ProtocolVersion20251125}} {
			var body io.Reader
			if method == http.MethodPost {
				body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
			}
			req := httptest.NewRequest(method, "/v1/mcp", body)
			req.Header[http.CanonicalHeaderKey(headerMCPProtocolVersion)] = badVer
			rec := httptest.NewRecorder()
			gw.HandleMCP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "method=%s ver=%v", method, badVer)
		}
	}

	// Supported MCP-Protocol-Version headers accepted and echoed.
	for _, ver := range []string{ProtocolVersion20251125, ProtocolVersion20250618, ProtocolVersion20250326} {
		req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(headerMCPProtocolVersion, ver)
		rec := httptest.NewRecorder()
		gw.HandleMCP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, ver, rec.Header().Get(headerMCPProtocolVersion))
	}

	// Initialize version negotiation echoes supported client versions or falls back to latest.
	initCases := []struct {
		requested string
		want      string
	}{
		{ProtocolVersion20251125, ProtocolVersion20251125},
		{ProtocolVersion20250618, ProtocolVersion20250618},
		{ProtocolVersion20250326, ProtocolVersion20250326},
		{"2024-11-05", ProtocolVersion},
		{"", ProtocolVersion},
	}
	for _, tc := range initCases {
		payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q,"capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`, tc.requested)
		rec := postMCP(t, gw, context.Background(), payload)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, tc.want, rec.Header().Get(headerMCPProtocolVersion))
		sid := rec.Header().Get(headerMCPSessionID)
		require.Len(t, sid, 32, "session ID must be 128-bit hex token")
		_, hexErr := hex.DecodeString(sid)
		assert.NoError(t, hexErr)

		var resp struct {
			Result InitializeResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, tc.want, resp.Result.ProtocolVersion)
		assert.NotNil(t, resp.Result.Capabilities.Tools)
		assert.NotNil(t, resp.Result.Capabilities.Resources)
		assert.NotNil(t, resp.Result.Capabilities.Prompts)

		// Subsequent request using the minted session without MCP-Protocol-Version echoes negotiated version.
		pingReq := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
		pingReq.Header.Set("Content-Type", "application/json")
		pingReq.Header.Set(headerMCPSessionID, sid)
		pingRec := httptest.NewRecorder()
		gw.HandleMCP(pingRec, pingReq)
		require.Equal(t, http.StatusOK, pingRec.Code)
		assert.Equal(t, tc.want, pingRec.Header().Get(headerMCPProtocolVersion))
	}

	// Malformed initialize params returns JSON-RPC -32602.
	rec := postMCP(t, gw, context.Background(), `{"jsonrpc":"2.0","id":9,"method":"initialize","params":"bad"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var errResp JSONRPCResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeInvalidParams, errResp.Error.Code)
}

func TestClient_NegotiatesUpstreamProtocolVersion(t *testing.T) {
	var (
		mu             sync.Mutex
		seenMethods    []string
		seenVersions   []string
		deleteVersions []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if r.Method == http.MethodDelete {
			deleteVersions = append(deleteVersions, r.Header.Get(headerMCPProtocolVersion))
			w.WriteHeader(http.StatusNoContent)
			return
		}

		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		seenMethods = append(seenMethods, req.Method)
		seenVersions = append(seenVersions, r.Header.Get(headerMCPProtocolVersion))

		switch req.Method {
		case "initialize":
			w.Header().Set(headerMCPSessionID, "neg-sess-1")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result: InitializeResult{
					ProtocolVersion: ProtocolVersion20250618,
					ServerInfo:      ServerInfo{Name: "older-server", Version: "1.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  ToolsListResult{Tools: []ToolDefinition{{Name: "hello"}}},
			})
		}
	}))
	defer srv.Close()

	client, err := NewClient(ServerConfig{
		Name:                 "legacy_proto",
		URL:                  srv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)

	tools, err := client.ListTools(context.Background())
	require.NoError(t, err)
	require.Len(t, tools, 1)

	require.NoError(t, client.Close())

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"initialize", "notifications/initialized", "tools/list"}, seenMethods)
	assert.Equal(t, []string{ProtocolVersion, ProtocolVersion20250618, ProtocolVersion20250618}, seenVersions)
	assert.Equal(t, []string{ProtocolVersion20250618}, deleteVersions)
}

func TestGateway_NotificationsAndClientResponsesReturn202(t *testing.T) {
	gw, err := NewGateway(nil, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	// Notifications (method != "" and no id / null id) MUST return 202 Accepted with empty body (never -32601).
	notifications := []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"r1"}}`,
		`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"p1","progress":50}}`,
		`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`,
		`{"jsonrpc":"2.0","method":"notifications/custom_event","params":{"ok":true}}`,
		`{"jsonrpc":"2.0","id":null,"method":"notifications/initialized"}`,
	}
	for _, payload := range notifications {
		rec := postMCP(t, gw, context.Background(), payload)
		assert.Equal(t, http.StatusAccepted, rec.Code, "payload=%s", payload)
		assert.Empty(t, rec.Body.Bytes(), "payload=%s must return empty body", payload)
		assert.Equal(t, ProtocolVersion, rec.Header().Get(headerMCPProtocolVersion))
	}

	// Client JSON-RPC responses (method == "" && (result != nil || error != nil)) MUST return 202 Accepted with empty body.
	clientResponses := []string{
		`{"jsonrpc":"2.0","id":42,"result":{"roots":[]}}`,
		`{"jsonrpc":"2.0","id":"req-1","result":null}`,
		`{"jsonrpc":"2.0","id":43,"error":{"code":-32000,"message":"user declined"}}`,
	}
	for _, payload := range clientResponses {
		rec := postMCP(t, gw, context.Background(), payload)
		assert.Equal(t, http.StatusAccepted, rec.Code, "payload=%s", payload)
		assert.Empty(t, rec.Body.Bytes(), "payload=%s must return empty body", payload)
		assert.Equal(t, ProtocolVersion, rec.Header().Get(headerMCPProtocolVersion))
	}

	// Malformed envelopes (neither method nor result/error, OR both method and result) -> 400 Bad Request.
	for _, bad := range []string{
		`{"jsonrpc":"2.0","id":1}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","result":{}}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","error":{"code":-32000,"message":"nope"}}`,
	} {
		rec := postMCP(t, gw, context.Background(), bad)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "payload=%s", bad)
	}
}

func TestGateway_StreamableHTTPSessionsGETDELETEAndAccept(t *testing.T) {
	gw, err := NewGateway(nil, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	gw.sseKeepaliveInterval = 20 * time.Millisecond
	defer func() { _ = gw.Close() }()

	ctxA := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "tenant-a"}))
	ctxB := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "tenant-b"}))

	// Initialize as Tenant A -> mints Mcp-Session-Id.
	initRec := postMCP(t, gw, ctxA, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	require.Equal(t, http.StatusOK, initRec.Code)
	sidA := initRec.Header().Get(headerMCPSessionID)
	require.NotEmpty(t, sidA)

	// Valid session ID for Tenant A works on POST.
	reqA := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)).WithContext(ctxA)
	reqA.Header.Set("Content-Type", "application/json")
	reqA.Header.Set(headerMCPSessionID, sidA)
	rec := httptest.NewRecorder()
	gw.HandleMCP(rec, reqA)
	assert.Equal(t, http.StatusOK, rec.Code)

	// Tenant B attempting to use Tenant A's session ID -> 404 Not Found on POST, GET, DELETE.
	postB := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)).WithContext(ctxB)
	postB.Header.Set("Content-Type", "application/json")
	postB.Header.Set(headerMCPSessionID, sidA)
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, postB)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	getB := httptest.NewRequest(http.MethodGet, "/v1/mcp", nil).WithContext(ctxB)
	getB.Header.Set("Accept", "text/event-stream")
	getB.Header.Set(headerMCPSessionID, sidA)
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, getB)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	delB := httptest.NewRequest(http.MethodDelete, "/v1/mcp", nil).WithContext(ctxB)
	delB.Header.Set(headerMCPSessionID, sidA)
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, delB)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Unknown session ID -> 404 Not Found; multiple Mcp-Session-Id headers -> 400.
	unknownPost := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)).WithContext(ctxA)
	unknownPost.Header.Set("Content-Type", "application/json")
	unknownPost.Header.Set(headerMCPSessionID, "nonexistent-session")
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, unknownPost)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	multiSidPost := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)).WithContext(ctxA)
	multiSidPost.Header.Set("Content-Type", "application/json")
	multiSidPost.Header[http.CanonicalHeaderKey(headerMCPSessionID)] = []string{sidA, "other"}
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, multiSidPost)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// DELETE validation: missing, empty, multiple -> 400; unknown -> 404.
	for _, hdrs := range [][]string{nil, {""}, {sidA, "dup"}} {
		delReq := httptest.NewRequest(http.MethodDelete, "/v1/mcp", nil).WithContext(ctxA)
		if hdrs != nil {
			delReq.Header[http.CanonicalHeaderKey(headerMCPSessionID)] = hdrs
		}
		rec = httptest.NewRecorder()
		gw.HandleMCP(rec, delReq)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "hdrs=%v", hdrs)
	}

	// POST Accept header validation (406 when incompatible).
	postAcceptCases := []struct {
		accept string
		want   int
	}{
		{"", http.StatusOK},
		{"application/json", http.StatusOK},
		{"application/json, text/event-stream", http.StatusOK},
		{"text/event-stream", http.StatusOK},
		{"*/*", http.StatusOK},
		{"application/*", http.StatusOK},
		{"application/json; q=0.8", http.StatusOK},
		{"text/html, application/xhtml+xml", http.StatusNotAcceptable},
		{"text/plain", http.StatusNotAcceptable},
		{"application/json; q=0", http.StatusNotAcceptable},
		{"text/event-stream; q=0", http.StatusNotAcceptable},
	}
	for _, tc := range postAcceptCases {
		req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)).WithContext(ctxA)
		req.Header.Set("Content-Type", "application/json")
		if tc.accept != "" {
			req.Header.Set("Accept", tc.accept)
		}
		rec = httptest.NewRecorder()
		gw.HandleMCP(rec, req)
		assert.Equal(t, tc.want, rec.Code, "accept=%q", tc.accept)
	}

	// GET Accept header validation: requires text/event-stream explicitly (not */* or application/json).
	for _, badAccept := range []string{"", "application/json", "*/*", "text/event-stream; q=0"} {
		getReq := httptest.NewRequest(http.MethodGet, "/v1/mcp", nil).WithContext(ctxA)
		if badAccept != "" {
			getReq.Header.Set("Accept", badAccept)
		}
		rec = httptest.NewRecorder()
		gw.HandleMCP(rec, getReq)
		assert.Equal(t, http.StatusNotAcceptable, rec.Code, "accept=%q", badAccept)
	}

	// Unsupported HTTP methods return 405 with Allow: GET, POST, DELETE.
	for _, m := range []string{http.MethodPut, http.MethodPatch, http.MethodOptions} {
		req := httptest.NewRequest(m, "/v1/mcp", nil)
		rec = httptest.NewRecorder()
		gw.HandleMCP(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "method=%s", m)
		assert.Equal(t, "GET, POST, DELETE", rec.Header().Get("Allow"))
	}

	// Live HTTP SSE stream test: GET /v1/mcp streams `: ok\n\n` + `: keepalive\n\n` and closes immediately upon DELETE!
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gw.HandleMCP(w, r.WithContext(auth.WithIdentity(r.Context(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "tenant-a"}))))
	}))
	defer httpSrv.Close()

	getHTTPReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, httpSrv.URL+"/v1/mcp", nil)
	require.NoError(t, err)
	getHTTPReq.Header.Set("Accept", "text/event-stream")
	getHTTPReq.Header.Set(headerMCPSessionID, sidA)

	sseResp, err := http.DefaultClient.Do(getHTTPReq)
	require.NoError(t, err)
	defer func() { _ = sseResp.Body.Close() }()
	require.Equal(t, http.StatusOK, sseResp.StatusCode)
	assert.Equal(t, "text/event-stream", sseResp.Header.Get("Content-Type"))
	assert.Equal(t, "no-cache", sseResp.Header.Get("Cache-Control"))
	assert.Equal(t, ProtocolVersion20250618, sseResp.Header.Get(headerMCPProtocolVersion))

	reader := bufio.NewReader(sseResp.Body)
	line1, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, ": ok\n", line1)
	line2, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "\n", line2)

	// Wait for at least one periodic keepalive comment.
	line3, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, ": keepalive\n", line3)

	// Now issue DELETE /v1/mcp for sidA -> returns 204 No Content AND closes the open GET SSE stream!
	delHTTPReq, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, httpSrv.URL+"/v1/mcp", nil)
	require.NoError(t, err)
	delHTTPReq.Header.Set(headerMCPSessionID, sidA)
	delResp, err := http.DefaultClient.Do(delHTTPReq)
	require.NoError(t, err)
	delBody, _ := io.ReadAll(delResp.Body)
	_ = delResp.Body.Close()
	assert.Equal(t, http.StatusNoContent, delResp.StatusCode)
	assert.Empty(t, delBody)
	assert.Equal(t, ProtocolVersion20250618, delResp.Header.Get(headerMCPProtocolVersion))

	// Drain remaining buffered keepalives; stream MUST reach EOF promptly.
	eofCh := make(chan error, 1)
	go func() {
		_, readErr := io.Copy(io.Discard, reader)
		eofCh <- readErr
	}()
	select {
	case readErr := <-eofCh:
		assert.NoError(t, readErr)
	case <-time.After(2 * time.Second):
		t.Fatal("GET SSE stream did not close after DELETE /v1/mcp")
	}

	// Deleted session is now 404 on subsequent POST/DELETE.
	afterDelReq := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)).WithContext(ctxA)
	afterDelReq.Header.Set("Content-Type", "application/json")
	afterDelReq.Header.Set(headerMCPSessionID, sidA)
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, afterDelReq)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Stateless GET SSE closes cleanly when Gateway.Close() is called.
	statelessGetReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, httpSrv.URL+"/v1/mcp", nil)
	require.NoError(t, err)
	statelessGetReq.Header.Set("Accept", "text/event-stream")
	statelessResp, err := http.DefaultClient.Do(statelessGetReq)
	require.NoError(t, err)
	defer func() { _ = statelessResp.Body.Close() }()
	sr := bufio.NewReader(statelessResp.Body)
	firstLine, err := sr.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, ": ok\n", firstLine)

	require.NoError(t, gw.Close())
	closedCh := make(chan error, 1)
	go func() {
		_, readErr := io.Copy(io.Discard, sr)
		closedCh <- readErr
	}()
	select {
	case readErr := <-closedCh:
		assert.NoError(t, readErr)
	case <-time.After(2 * time.Second):
		t.Fatal("stateless GET SSE stream did not close after Gateway.Close()")
	}
}

func TestGateway_InboundSessionLRUAndTTLExpiry(t *testing.T) {
	gw, err := NewGateway(nil, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	gw.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	gw.maxInboundSessions = 2
	gw.inboundSessionTTL = 10 * time.Minute

	ctx := auth.WithIdentity(context.Background(), auth.MasterIdentity())

	initSession := func() string {
		rec := postMCP(t, gw, ctx, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Header().Get(headerMCPSessionID)
	}

	s1 := initSession()
	s2 := initSession()

	// Touch s1 so s2 becomes LRU.
	touch := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)).WithContext(ctx)
	touch.Header.Set("Content-Type", "application/json")
	touch.Header.Set(headerMCPSessionID, s1)
	rec := httptest.NewRecorder()
	gw.HandleMCP(rec, touch)
	require.Equal(t, http.StatusOK, rec.Code)

	// Minting s3 evicts s2 (LRU), while s1 stays valid.
	s3 := initSession()
	require.NotEmpty(t, s3)

	checkSession := func(sid string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(headerMCPSessionID, sid)
		r := httptest.NewRecorder()
		gw.HandleMCP(r, req)
		return r.Code
	}
	assert.Equal(t, http.StatusNotFound, checkSession(s2))
	assert.Equal(t, http.StatusOK, checkSession(s1))
	assert.Equal(t, http.StatusOK, checkSession(s3))

	// Advance clock past TTL -> first call initialize so pruneExpiredSessionsLocked actively prunes expired sessions.
	clockMu.Lock()
	now = now.Add(11 * time.Minute)
	clockMu.Unlock()

	s4 := initSession()
	assert.Equal(t, http.StatusNotFound, checkSession(s1))
	assert.Equal(t, http.StatusNotFound, checkSession(s3))
	assert.Equal(t, http.StatusOK, checkSession(s4))

	// Expire s4 and verify direct lookup & DELETE both prune and return 404.
	s5 := initSession()
	clockMu.Lock()
	now = now.Add(11 * time.Minute)
	clockMu.Unlock()
	assert.Equal(t, http.StatusNotFound, checkSession(s4))

	delExpired := httptest.NewRequest(http.MethodDelete, "/v1/mcp", nil).WithContext(ctx)
	delExpired.Header.Set(headerMCPSessionID, s5)
	rec = httptest.NewRecorder()
	gw.HandleMCP(rec, delExpired)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestClient_SessionEvictionDeleteAndBoundedClose(t *testing.T) {
	deletedCh := make(chan string, 4)
	var seq atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletedCh <- r.Header.Get(headerMCPSessionID)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		switch req.Method {
		case "initialize":
			sid := fmt.Sprintf("evict-sess-%d", seq.Add(1))
			w.Header().Set(headerMCPSessionID, sid)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  InitializeResult{ProtocolVersion: ProtocolVersion},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  ToolsListResult{Tools: []ToolDefinition{{Name: "ok"}}},
			})
		}
	}))
	defer srv.Close()

	client, err := NewClient(ServerConfig{
		Name:                 "evict_srv",
		URL:                  srv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	client.maxSessions = 2

	ctx1 := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "u1"}))
	ctx2 := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "u2"}))
	ctx3 := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{ID: "u3"}))

	_, err = client.ListTools(ctx1)
	require.NoError(t, err)
	_, err = client.ListTools(ctx2)
	require.NoError(t, err)
	// 3rd user evicts u1 (evict-sess-1) and triggers best-effort async DELETE.
	_, err = client.ListTools(ctx3)
	require.NoError(t, err)

	select {
	case got := <-deletedCh:
		assert.Equal(t, "evict-sess-1", got)
	case <-time.After(2 * time.Second):
		t.Fatal("expected evicted session DELETE to reach upstream")
	}

	require.NoError(t, client.Close())

	// Bounded Close against a blackhole DELETE server must never hang shutdown.
	hangRelease := make(chan struct{})
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			select {
			case <-r.Context().Done():
			case <-hangRelease:
			}
			return
		}
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			w.Header().Set(headerMCPSessionID, "hang-sess-1")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  InitializeResult{ProtocolVersion: ProtocolVersion},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  ToolsListResult{Tools: []ToolDefinition{}},
			})
		}
	}))
	defer func() {
		close(hangRelease)
		hangSrv.Close()
	}()

	hangClient, err := NewClient(ServerConfig{
		Name:                 "hang_srv",
		URL:                  hangSrv.URL,
		Timeout:              5 * time.Second,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	hangClient.deleteTimeout = 80 * time.Millisecond

	_, err = hangClient.ListTools(context.Background())
	require.NoError(t, err)

	start := time.Now()
	require.NoError(t, hangClient.Close())
	assert.Less(t, time.Since(start), time.Second, "Close() must remain bounded even when upstream DELETE hangs")
}

func TestGateway_ResourcesPromptsPaginationAnd20250618Fields(t *testing.T) {
	var slackReadCalls atomic.Int64
	var slackPromptCalls atomic.Int64

	// Server 1 ("github"): paginated tools/resources/templates/prompts + full 2025-06-18 schema fields.
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")

		var resp JSONRPCResponse
		resp.JSONRPC = JSONRPCVersion
		resp.ID = req.ID

		var cursorParam struct {
			Cursor string `json:"cursor"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &cursorParam)
		}

		switch req.Method {
		case "initialize":
			resp.Result = InitializeResult{ProtocolVersion: ProtocolVersion}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			if cursorParam.Cursor == "" {
				resp.Result = ToolsListResult{
					Tools: []ToolDefinition{{
						Name:         "search_code",
						Title:        "Search Repository Code",
						Description:  "Search code in GitHub",
						InputSchema:  json.RawMessage(`{"type":"object"}`),
						OutputSchema: json.RawMessage(`{"type":"object","properties":{"matches":{"type":"integer"}}}`),
						Annotations:  json.RawMessage(`{"readOnlyHint":true,"openWorldHint":false}`),
					}},
					NextCursor: "page2",
				}
			} else {
				resp.Result = ToolsListResult{
					Tools: []ToolDefinition{{
						Name:        "get_repo",
						Title:       "Get Repository",
						Description: "Fetch repository metadata",
					}},
				}
			}
		case "tools/call":
			resp.Result = &ToolCallResult{
				Content: []ContentItem{
					{
						Type:        "resource_link",
						URI:         "github://yanolja/ogem/README.md",
						Name:        "README.md",
						Title:       "Project README",
						Description: "Main readme file",
						MimeType:    "text/markdown",
						Annotations: json.RawMessage(`{"audience":["user"],"priority":0.9}`),
					},
					{
						Type:     "resource",
						Resource: json.RawMessage(`{"uri":"github://yanolja/ogem/go.mod","mimeType":"text/plain","text":"module ogem"}`),
					},
				},
				StructuredContent: json.RawMessage(`{"matches":42,"truncated":false}`),
			}
		case "resources/list":
			if cursorParam.Cursor == "" {
				resp.Result = ResourcesListResult{
					Resources: []ResourceDefinition{{
						URI:         "file:///gh/readme.md",
						Name:        "GH README",
						Title:       "GitHub README",
						Description: "Repository readme",
						MimeType:    "text/markdown",
						Annotations: json.RawMessage(`{"priority":1.0}`),
					}},
					NextCursor: "r-page2",
				}
			} else {
				resp.Result = ResourcesListResult{
					Resources: []ResourceDefinition{{
						URI:      "file:///gh/license.txt",
						Name:     "LICENSE",
						MimeType: "text/plain",
					}},
				}
			}
		case "resources/templates/list":
			if cursorParam.Cursor == "" {
				resp.Result = ResourceTemplatesListResult{
					ResourceTemplates: []ResourceTemplate{{
						URITemplate: "github://{owner}/{repo}/issues/{number}",
						Name:        "GitHub Issue",
						Title:       "Issue Template",
						Description: "Read a GitHub issue by number",
						MimeType:    "application/json",
					}},
					NextCursor: "t-page2",
				}
			} else {
				resp.Result = ResourceTemplatesListResult{
					ResourceTemplates: []ResourceTemplate{{
						URITemplate: "github://{owner}/{repo}/pulls/{number}",
						Name:        "GitHub PR",
					}},
				}
			}
		case "resources/read":
			var p ResourceReadParams
			require.NoError(t, json.Unmarshal(req.Params, &p))
			resp.Result = &ResourceReadResult{
				Contents: []ResourceContent{{
					URI:      p.URI,
					MimeType: "text/plain",
					Text:     "github-content:" + p.URI,
				}},
			}
		case "prompts/list":
			if cursorParam.Cursor == "" {
				resp.Result = PromptsListResult{
					Prompts: []PromptDefinition{{
						Name:        "review_pr",
						Title:       "Review Pull Request",
						Description: "Review PR diff",
						Arguments:   []PromptArgument{{Name: "pr", Required: true}},
					}},
					NextCursor: "p-page2",
				}
			} else {
				resp.Result = PromptsListResult{
					Prompts: []PromptDefinition{{
						Name:        "release_notes",
						Description: "Draft release notes",
					}},
				}
			}
		case "prompts/get":
			var p PromptGetParams
			require.NoError(t, json.Unmarshal(req.Params, &p))
			resp.Result = &PromptGetResult{
				Description: "Rendered " + p.Name,
				Messages: []PromptMessage{{
					Role: "user",
					Content: ContentItem{
						Type: "text",
						Text: fmt.Sprintf("reviewing pr=%s", p.Arguments["pr"]),
					},
				}},
			}
		default:
			resp.Error = &JSONRPCError{Code: ErrCodeMethodNotFound, Message: "not found"}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ghSrv.Close()

	// Server 2 ("slack"): private resource and prompt to verify strict cross-server ToolPolicy isolation.
	slackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		var resp JSONRPCResponse
		resp.JSONRPC = JSONRPCVersion
		resp.ID = req.ID

		switch req.Method {
		case "initialize":
			resp.Result = InitializeResult{ProtocolVersion: ProtocolVersion}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			resp.Result = ToolsListResult{Tools: []ToolDefinition{{Name: "post_message"}}}
		case "resources/list":
			resp.Result = ResourcesListResult{
				Resources: []ResourceDefinition{{URI: "slack://channels/secret", Name: "Secret Channel"}},
			}
		case "resources/templates/list":
			resp.Result = ResourceTemplatesListResult{
				ResourceTemplates: []ResourceTemplate{{URITemplate: "slack://channels/{id}", Name: "Channel"}},
			}
		case "resources/read":
			slackReadCalls.Add(1)
			var p ResourceReadParams
			_ = json.Unmarshal(req.Params, &p)
			resp.Result = &ResourceReadResult{
				Contents: []ResourceContent{{URI: p.URI, Text: "slack-secret-data"}},
			}
		case "prompts/list":
			resp.Result = PromptsListResult{
				Prompts: []PromptDefinition{{Name: "digest", Description: "Channel digest"}},
			}
		case "prompts/get":
			slackPromptCalls.Add(1)
			resp.Result = &PromptGetResult{
				Messages: []PromptMessage{{Role: "user", Content: ContentItem{Type: "text", Text: "digest"}}},
			}
		default:
			resp.Error = &JSONRPCError{Code: ErrCodeMethodNotFound, Message: "not found"}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer slackSrv.Close()

	// Server 3 ("tools_only"): returns -32601 for resources/* and prompts/* to ensure graceful skip.
	toolsOnlySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		var resp JSONRPCResponse
		resp.JSONRPC = JSONRPCVersion
		resp.ID = req.ID
		switch req.Method {
		case "tools/list":
			resp.Result = ToolsListResult{Tools: []ToolDefinition{{Name: "ping"}}}
		default:
			resp.Error = &JSONRPCError{Code: ErrCodeMethodNotFound, Message: "unsupported"}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer toolsOnlySrv.Close()

	gw, err := NewGateway([]ServerConfig{
		{Name: "github", URL: ghSrv.URL, Enabled: true, AllowPrivateNetworks: true},
		{Name: "slack", URL: slackSrv.URL, Enabled: true, AllowPrivateNetworks: true},
		{Name: "tools_only", URL: toolsOnlySrv.URL, Enabled: true, AllowPrivateNetworks: true},
	}, NewToolPolicy(ToolPolicyConfig{}), nil)
	require.NoError(t, err)
	defer func() { _ = gw.Close() }()

	masterCtx := auth.WithIdentity(context.Background(), auth.MasterIdentity())
	ghOnlyCtx := auth.WithIdentity(context.Background(), auth.VirtualKeyIdentity(&auth.VirtualKey{
		ID:       "vk-gh",
		Metadata: map[string]string{MetadataAllowedToolsKey: "github.*"},
	}))
	anonCtx := context.Background()

	// 1. tools/list follows cursor pagination AND preserves 2025-06-18 fields (title, outputSchema, annotations).
	rec := postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var toolsResp struct {
		Result ToolsListResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &toolsResp))
	require.Len(t, toolsResp.Result.Tools, 2)
	assert.Equal(t, "github.get_repo", toolsResp.Result.Tools[0].Name)
	assert.Equal(t, "Get Repository", toolsResp.Result.Tools[0].Title)
	assert.Equal(t, "github.search_code", toolsResp.Result.Tools[1].Name)
	assert.Equal(t, "Search Repository Code", toolsResp.Result.Tools[1].Title)
	assert.JSONEq(t, `{"type":"object","properties":{"matches":{"type":"integer"}}}`, string(toolsResp.Result.Tools[1].OutputSchema))
	assert.JSONEq(t, `{"readOnlyHint":true,"openWorldHint":false}`, string(toolsResp.Result.Tools[1].Annotations))

	// 2. tools/call preserves structuredContent and extended ContentItem fields (resource, uri, name, title, description, annotations).
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"github.search_code","arguments":{}}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var callResp struct {
		Result ToolCallResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &callResp))
	assert.JSONEq(t, `{"matches":42,"truncated":false}`, string(callResp.Result.StructuredContent))
	require.Len(t, callResp.Result.Content, 2)
	assert.Equal(t, "resource_link", callResp.Result.Content[0].Type)
	assert.Equal(t, "github://yanolja/ogem/README.md", callResp.Result.Content[0].URI)
	assert.Equal(t, "README.md", callResp.Result.Content[0].Name)
	assert.Equal(t, "Project README", callResp.Result.Content[0].Title)
	assert.Equal(t, "Main readme file", callResp.Result.Content[0].Description)
	assert.JSONEq(t, `{"audience":["user"],"priority":0.9}`, string(callResp.Result.Content[0].Annotations))
	assert.Equal(t, "resource", callResp.Result.Content[1].Type)
	assert.Contains(t, string(callResp.Result.Content[1].Resource), "module ogem")

	// 3. Lazy resources/read BEFORE resources/list resolves URI from authorized server.
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"file:///gh/readme.md"}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var readResp struct {
		Result ResourceReadResult `json:"result"`
		Error  *JSONRPCError      `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &readResp))
	require.Nil(t, readResp.Error)
	require.Len(t, readResp.Result.Contents, 1)
	assert.Equal(t, "github-content:file:///gh/readme.md", readResp.Result.Contents[0].Text)

	// 4. Lazy resources/read for a templated URI resolves via resources/templates/list.
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"github://yanolja/ogem/issues/99"}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &readResp))
	require.Nil(t, readResp.Error)
	require.Len(t, readResp.Result.Contents, 1)
	assert.Equal(t, "github-content:github://yanolja/ogem/issues/99", readResp.Result.Contents[0].Text)

	// 5. resources/list & resources/templates/list follow pagination and filter per-caller via ToolPolicy.
	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":5,"method":"resources/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var resListResp struct {
		Result ResourcesListResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resListResp))
	require.Len(t, resListResp.Result.Resources, 3)

	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":6,"method":"resources/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resListResp))
	require.Len(t, resListResp.Result.Resources, 2)
	for _, r := range resListResp.Result.Resources {
		assert.Equal(t, "github", r.Server)
	}

	rec = postMCP(t, gw, anonCtx, `{"jsonrpc":"2.0","id":7,"method":"resources/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resListResp))
	assert.Empty(t, resListResp.Result.Resources)

	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":8,"method":"resources/templates/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var tmplResp struct {
		Result ResourceTemplatesListResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tmplResp))
	require.Len(t, tmplResp.Result.ResourceTemplates, 2)

	// 6. Unauthorized resources/read (github-only trying slack URI, or anonymous) -> -32003 Forbidden without hitting slack!
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":9,"method":"resources/read","params":{"uri":"slack://channels/secret"}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var errResp JSONRPCResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeForbidden, errResp.Error.Code)
	assert.Equal(t, int64(0), slackReadCalls.Load())

	rec = postMCP(t, gw, anonCtx, `{"jsonrpc":"2.0","id":10,"method":"resources/read","params":{"uri":"file:///gh/readme.md"}}`)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeForbidden, errResp.Error.Code)

	// Unknown resource -> -32002 Resource Not Found; missing/empty/bad params -> -32602 Invalid Params.
	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":11,"method":"resources/read","params":{"uri":"unknown://nope"}}`)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeResourceNotFound, errResp.Error.Code)

	for _, bad := range []string{
		`{"jsonrpc":"2.0","id":12,"method":"resources/read"}`,
		`{"jsonrpc":"2.0","id":12,"method":"resources/read","params":"bad"}`,
		`{"jsonrpc":"2.0","id":12,"method":"resources/read","params":{"uri":"   "}}`,
	} {
		rec = postMCP(t, gw, masterCtx, bad)
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		require.NotNil(t, errResp.Error)
		assert.Equal(t, ErrCodeInvalidParams, errResp.Error.Code)
	}

	// Scheme-fallback resources/read (github://arbitrary/path matches server name "github").
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":13,"method":"resources/read","params":{"uri":"github://custom/doc"}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &readResp))
	require.Nil(t, readResp.Error)
	assert.Equal(t, "github-content:github://custom/doc", readResp.Result.Contents[0].Text)

	// 7. prompts/list & prompts/get with <server>.<prompt> namespacing and fail-closed authorization.
	rec = postMCP(t, gw, masterCtx, `{"jsonrpc":"2.0","id":14,"method":"prompts/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var promptsResp struct {
		Result PromptsListResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &promptsResp))
	require.Len(t, promptsResp.Result.Prompts, 3)

	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":15,"method":"prompts/list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &promptsResp))
	require.Len(t, promptsResp.Result.Prompts, 2)
	assert.Equal(t, "github.release_notes", promptsResp.Result.Prompts[0].Name)
	assert.Equal(t, "github.review_pr", promptsResp.Result.Prompts[1].Name)
	assert.Equal(t, "Review Pull Request", promptsResp.Result.Prompts[1].Title)
	require.Len(t, promptsResp.Result.Prompts[1].Arguments, 1)

	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":16,"method":"prompts/get","params":{"name":"github.review_pr","arguments":{"pr":"42"}}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var getPromptResp struct {
		Result PromptGetResult `json:"result"`
		Error  *JSONRPCError   `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getPromptResp))
	require.Nil(t, getPromptResp.Error)
	assert.Equal(t, "Rendered review_pr", getPromptResp.Result.Description)
	require.Len(t, getPromptResp.Result.Messages, 1)
	assert.Equal(t, "reviewing pr=42", getPromptResp.Result.Messages[0].Content.Text)

	// Unauthorized prompts/get -> -32003 Forbidden without contacting slack.
	rec = postMCP(t, gw, ghOnlyCtx, `{"jsonrpc":"2.0","id":17,"method":"prompts/get","params":{"name":"slack.digest"}}`)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeForbidden, errResp.Error.Code)
	assert.Equal(t, int64(0), slackPromptCalls.Load())

	// Malformed/unknown prompts/get -> -32602.
	for _, bad := range []string{
		`{"jsonrpc":"2.0","id":18,"method":"prompts/get"}`,
		`{"jsonrpc":"2.0","id":18,"method":"prompts/get","params":"bad"}`,
		`{"jsonrpc":"2.0","id":18,"method":"prompts/get","params":{"name":"no_server"}}`,
		`{"jsonrpc":"2.0","id":18,"method":"prompts/get","params":{"name":"nonexistent.prompt"}}`,
	} {
		rec = postMCP(t, gw, masterCtx, bad)
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		require.NotNil(t, errResp.Error)
		assert.Equal(t, ErrCodeInvalidParams, errResp.Error.Code)
	}
}

func TestClient_PaginationBoundedMax20PagesAndCycleProtection(t *testing.T) {
	var pageCalls atomic.Int64
	infiniteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "initialize" {
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: JSONRPCVersion, ID: req.ID, Result: InitializeResult{ProtocolVersion: ProtocolVersion}})
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		n := pageCalls.Add(1)
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Result: ToolsListResult{
				Tools:      []ToolDefinition{{Name: fmt.Sprintf("tool_%d", n)}},
				NextCursor: fmt.Sprintf("cursor_%d", n),
			},
		})
	}))
	defer infiniteSrv.Close()

	client, err := NewClient(ServerConfig{
		Name:                 "infinite",
		URL:                  infiniteSrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	tools, err := client.ListTools(context.Background())
	require.NoError(t, err)
	assert.Len(t, tools, maxPaginationPages)
	assert.Equal(t, int64(maxPaginationPages), pageCalls.Load())

	// Repeating cursor stops immediately after detecting cycle.
	var cycleCalls atomic.Int64
	cycleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "initialize" {
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: JSONRPCVersion, ID: req.ID, Result: InitializeResult{ProtocolVersion: ProtocolVersion}})
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		cycleCalls.Add(1)
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Result: ResourcesListResult{
				Resources:  []ResourceDefinition{{URI: "file:///a", Name: "a"}},
				NextCursor: "same-cursor",
			},
		})
	}))
	defer cycleSrv.Close()

	cycleClient, err := NewClient(ServerConfig{
		Name:                 "cycle",
		URL:                  cycleSrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	defer func() { _ = cycleClient.Close() }()

	resources, err := cycleClient.ListResources(context.Background())
	require.NoError(t, err)
	assert.Len(t, resources, 2)
	assert.Equal(t, int64(2), cycleCalls.Load())

	// Direct validation errors for empty URI / prompt name.
	_, err = cycleClient.ReadResource(context.Background(), "  ")
	assert.ErrorIs(t, err, ErrResourceNotFound)
	_, err = cycleClient.GetPrompt(context.Background(), "  ", nil)
	assert.ErrorIs(t, err, ErrPromptNotFound)
}

func TestClient_IncrementalSSEScannerReturnsBeforeEOF(t *testing.T) {
	streamDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		flusher, ok := w.(http.Flusher)
		require.True(t, ok)

		switch req.Method {
		case "initialize":
			// Also test SSE response on initialize!
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set(headerMCPSessionID, "sse-init-1")
			w.WriteHeader(http.StatusOK)
			encoded, _ := json.Marshal(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  InitializeResult{ProtocolVersion: ProtocolVersion},
			})
			_, _ = w.Write([]byte("event: message\ndata: " + string(encoded) + "\n\n"))
			flusher.Flush()
			// Hold the HTTP stream open until client closes it (proves incremental scan returns before EOF!).
			select {
			case <-r.Context().Done():
			case <-streamDone:
			}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			// Flush a progress notification, a mismatched ID, then the matching ID, then keep stream open!
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n"))
			flusher.Flush()
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":999999,\"result\":{\"tools\":[{\"name\":\"wrong\"}]}}\n\n"))
			flusher.Flush()
			encoded, _ := json.Marshal(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  ToolsListResult{Tools: []ToolDefinition{{Name: "instant_tool"}}},
			})
			_, _ = w.Write([]byte("event: message\ndata: " + string(encoded) + "\n\n"))
			flusher.Flush()
			select {
			case <-r.Context().Done():
			case <-streamDone:
			}
		}
	}))
	defer func() {
		close(streamDone)
		srv.Close()
	}()

	client, err := NewClient(ServerConfig{
		Name:                 "streaming_sse",
		URL:                  srv.URL,
		Timeout:              5 * time.Second,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	start := time.Now()
	tools, err := client.ListTools(context.Background())
	require.NoError(t, err)
	assert.Less(t, time.Since(start), time.Second, "incremental SSE scanner must return immediately on matching ID without waiting for EOF")
	require.Len(t, tools, 1)
	assert.Equal(t, "instant_tool", tools[0].Name)

	// SSE exceeding maxResponseBytes before matching frame fails closed with ErrResponseTooLarge.
	bigSSESrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: JSONRPCVersion, ID: req.ID, Result: InitializeResult{ProtocolVersion: ProtocolVersion}})
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + strings.Repeat("x", 2048) + "\n\n"))
	}))
	defer bigSSESrv.Close()

	bigSSEClient, err := NewClient(ServerConfig{
		Name:                 "big_sse",
		URL:                  bigSSESrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	})
	require.NoError(t, err)
	bigSSEClient.maxResponseBytes = 512
	_, err = bigSSEClient.ListTools(context.Background())
	assert.ErrorIs(t, err, ErrResponseTooLarge)
	_ = bigSSEClient.Close()
}

func TestMatchURITemplateEdgeCases(t *testing.T) {
	assert.True(t, matchURITemplate("file:///exact.txt", "file:///exact.txt"))
	assert.False(t, matchURITemplate("file:///exact.txt", "file:///other.txt"))
	assert.True(t, matchURITemplate("docs://articles/{cat}/{slug}", "docs://articles/mcp/spec"))
	assert.False(t, matchURITemplate("docs://articles/{cat}/{slug}", "docs://articles/mcp/"))
	assert.False(t, matchURITemplate("docs://articles/{cat}/{slug}", "docs://other/mcp/spec"))
	assert.False(t, matchURITemplate("docs://articles/{cat}/tail", "docs://articles/other"))
	assert.False(t, matchURITemplate("docs://articles/{cat}/tail", "docs://articles/tail"))
	assert.True(t, matchURITemplate("docs://{a}{b}", "docs://xy"))
	assert.False(t, matchURITemplate("docs://{a}{b}", "docs://x"))
	assert.False(t, matchURITemplate("docs://{unclosed", "docs://x"))
	assert.False(t, matchURITemplate("", "docs://x"))
	assert.False(t, matchURITemplate("docs://{a}", ""))
}

func TestGateway_ResourcesPromptsErrorAndLifecyclePaths(t *testing.T) {
	// Empty gateway returns empty slices cleanly.
	emptyGW, err := NewGateway(nil, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	resList, err := emptyGW.ListResources(context.Background())
	require.NoError(t, err)
	assert.Empty(t, resList)
	tmplList, err := emptyGW.ListResourceTemplates(context.Background())
	require.NoError(t, err)
	assert.Empty(t, tmplList)
	promptList, err := emptyGW.ListPrompts(context.Background())
	require.NoError(t, err)
	assert.Empty(t, promptList)
	require.NoError(t, emptyGW.Close())

	// Closed gateway fails closed across all resource and prompt methods.
	_, err = emptyGW.ListResources(context.Background())
	assert.ErrorIs(t, err, ErrGatewayClosed)
	_, err = emptyGW.ListResourceTemplates(context.Background())
	assert.ErrorIs(t, err, ErrGatewayClosed)
	_, err = emptyGW.ListPrompts(context.Background())
	assert.ErrorIs(t, err, ErrGatewayClosed)
	_, err = emptyGW.ReadResource(context.Background(), "file:///a")
	assert.ErrorIs(t, err, ErrGatewayClosed)
	_, err = emptyGW.GetPrompt(context.Background(), "srv.p", nil)
	assert.ErrorIs(t, err, ErrGatewayClosed)

	// Nil gateway fails closed.
	var nilGW *Gateway
	_, err = nilGW.ReadResource(context.Background(), "file:///a")
	assert.ErrorIs(t, err, ErrGatewayClosed)
	_, err = nilGW.GetPrompt(context.Background(), "srv.p", nil)
	assert.ErrorIs(t, err, ErrGatewayClosed)
	assert.Equal(t, GatewayStats{}, nilGW.Stats())
	assert.NoError(t, nilGW.Close())

	// Upstream errors (both JSON-RPC error and HTTP 500) on resources/read, prompts/get, and list operations.
	var mode atomic.Value
	mode.Store("rpc-err")
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: JSONRPCVersion, ID: req.ID, Result: InitializeResult{ProtocolVersion: ProtocolVersion}})
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if mode.Load() == "http-500" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "resources/list" {
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  ResourcesListResult{Resources: []ResourceDefinition{{URI: "err://item", Name: "item"}}},
			})
			return
		}
		if req.Method == "resources/read" && mode.Load() == "nil-contents" {
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: JSONRPCVersion, ID: req.ID, Result: map[string]any{}})
			return
		}
		if req.Method == "prompts/get" && mode.Load() == "nil-contents" {
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: JSONRPCVersion, ID: req.ID, Result: map[string]any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   &JSONRPCError{Code: -32044, Message: "upstream failure\nwith newline"},
		})
	}))
	defer errSrv.Close()

	errGW, err := NewGateway([]ServerConfig{{
		Name:                 "err",
		URL:                  errSrv.URL,
		Enabled:              true,
		AllowPrivateNetworks: true,
	}}, AllowAllAuthorizer(), nil)
	require.NoError(t, err)
	defer func() { _ = errGW.Close() }()

	// Populate resource registry first.
	_, err = errGW.ListResources(context.Background())
	require.NoError(t, err)

	// Upstream JSON-RPC error propagates code on resources/read & prompts/get.
	rec := postMCP(t, errGW, context.Background(), `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"err://item"}}`)
	var errResp JSONRPCResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, -32044, errResp.Error.Code)

	rec = postMCP(t, errGW, context.Background(), `{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"err.p1"}}`)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, -32044, errResp.Error.Code)

	// Nil contents/messages normalized to empty non-nil slices.
	mode.Store("nil-contents")
	readRes, err := errGW.ReadResource(context.Background(), "err://item")
	require.NoError(t, err)
	assert.NotNil(t, readRes.Contents)
	promptRes, err := errGW.GetPrompt(context.Background(), "err.p1", nil)
	require.NoError(t, err)
	assert.NotNil(t, promptRes.Messages)

	// HTTP 500 on resources/read, prompts/get, and list endpoints.
	mode.Store("http-500")
	rec = postMCP(t, errGW, context.Background(), `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"err://item"}}`)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeServerError, errResp.Error.Code)

	rec = postMCP(t, errGW, context.Background(), `{"jsonrpc":"2.0","id":4,"method":"prompts/get","params":{"name":"err.p1"}}`)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	require.NotNil(t, errResp.Error)
	assert.Equal(t, ErrCodeServerError, errResp.Error.Code)

	// Partial failure during list returns empty list cleanly while logging error.
	resList, err = errGW.ListResources(context.Background())
	require.NoError(t, err)
	assert.Empty(t, resList)
	tmplList, err = errGW.ListResourceTemplates(context.Background())
	require.NoError(t, err)
	assert.Empty(t, tmplList)
	promptList, err = errGW.ListPrompts(context.Background())
	require.NoError(t, err)
	assert.Empty(t, promptList)

	// Helper edge cases: sanitizeErrorMessage, jsonRPCIDEqual, scanSSERPCResponse, isEventStream.
	assert.Equal(t, "upstream error", sanitizeErrorMessage("   \r\n "))
	assert.True(t, strings.HasSuffix(sanitizeErrorMessage(strings.Repeat("a", maxErrorMessageLen+20)), "..."))
	assert.True(t, jsonRPCIDEqual(json.RawMessage(`"id-1"`), json.RawMessage(` "id-1" `)))
	assert.False(t, jsonRPCIDEqual(json.RawMessage(`1`), json.RawMessage(`null`)))
	assert.False(t, isEventStream(""))
	assert.True(t, isEventStream("text/event-stream; charset=utf-8"))
	_, err = scanSSERPCResponse(nil, 1024, json.RawMessage(`1`))
	require.Error(t, err)
	wire, err := scanSSERPCResponse(strings.NewReader(`data: {"jsonrpc":"2.0","id":7,"result":{"ok":true}}`), 1024, json.RawMessage(`7`))
	require.NoError(t, err)
	assert.NotNil(t, wire)
	wire, err = decodeRPCResponse("text/event-stream", []byte("data: {\"jsonrpc\":\"2.0\",\"id\":8,\"result\":{}}\n\n"), json.RawMessage(`8`))
	require.NoError(t, err)
	assert.NotNil(t, wire)
}
