package oauthpool

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHandlersZeroSecretLeakageAndFullLifecycle(t *testing.T) {
	const (
		secretAccessImport  = "SUPER_SECRET_ACCESS_IMPORT_999"
		secretRefreshImport = "SUPER_SECRET_REFRESH_IMPORT_888"
		secretIDImport      = "SUPER_SECRET_ID_TOKEN_777"
		secretCopilotImport = "SUPER_SECRET_COPILOT_JWT_666"
		secretProxyPass     = "SUPER_SECRET_PROXY_PASS_555"
		secretPKCEAccess    = "SUPER_SECRET_PKCE_ACCESS_444"
		secretPKCERefresh   = "SUPER_SECRET_PKCE_REFRESH_333"
		secretDeviceCode    = "SUPER_SECRET_DEVICE_CODE_222"
		secretDeviceAccess  = "SUPER_SECRET_DEVICE_GH_ACCESS_111"
		secretDeviceCopilot = "SUPER_SECRET_DEVICE_COPILOT_000"
		secretRefreshedAcc  = "SUPER_SECRET_REFRESHED_ACCESS_AAA"
		secretRefreshedRef  = "SUPER_SECRET_REFRESHED_REFRESH_BBB"
	)

	allSecrets := []string{
		secretAccessImport,
		secretRefreshImport,
		secretIDImport,
		secretCopilotImport,
		secretProxyPass,
		secretPKCEAccess,
		secretPKCERefresh,
		secretDeviceCode,
		secretDeviceAccess,
		secretDeviceCopilot,
		secretRefreshedAcc,
		secretRefreshedRef,
	}

	assertNoSecretLeak := func(t *testing.T, label string, body string) {
		t.Helper()
		for _, s := range allSecrets {
			if strings.Contains(body, s) {
				t.Fatalf("%s leaked secret %q in HTTP response body: %s", label, s, body)
			}
		}
		for _, forbiddenKey := range []string{`"access_token"`, `"refresh_token"`, `"id_token"`, `"copilot_token"`, `"code_verifier"`, `"device_code"`} {
			if strings.Contains(body, forbiddenKey) {
				t.Fatalf("%s exposed secret JSON key %s in response body: %s", label, forbiddenKey, body)
			}
		}
	}

	var devicePollCount atomic.Int32
	mockOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/claude/token":
			_ = r.ParseForm()
			if r.FormValue("grant_type") == "refresh_token" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  secretRefreshedAcc,
					"refresh_token": secretRefreshedRef,
					"expires_in":    3600,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  secretPKCEAccess,
				"refresh_token": secretPKCERefresh,
				"expires_in":    3600,
			})
		case "/copilot/device":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      secretDeviceCode,
				"user_code":        "DEV-9876",
				"verification_uri": "https://github.com/login/device",
				"expires_in":       600,
				"interval":         5,
			})
		case "/copilot/token":
			if devicePollCount.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": secretDeviceAccess,
			})
		case "/copilot/jwt":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      secretDeviceCopilot,
				"expires_at": time.Now().Add(30 * time.Minute).Unix(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockOAuth.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = t.TempDir()
	cfg.EncryptionKey = "handlers-test-key"
	cfg.Providers[ProviderClaude] = ProviderOAuthConfig{
		ClientID:     "claude-client",
		AuthorizeURL: mockOAuth.URL + "/claude/authorize",
		TokenURL:     mockOAuth.URL + "/claude/token",
		RedirectURI:  "http://127.0.0.1:1455/callback",
	}
	cfg.Providers[ProviderCopilot] = ProviderOAuthConfig{
		ClientID:        "copilot-client",
		DeviceCodeURL:   mockOAuth.URL + "/copilot/device",
		TokenURL:        mockOAuth.URL + "/copilot/token",
		CopilotTokenURL: mockOAuth.URL + "/copilot/jwt",
	}

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	h := NewHandler(pool, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, "/v1/oauth-pool", nil)

	doReq := func(method, path string, payload any) *httptest.ResponseRecorder {
		var body bytes.Buffer
		if payload != nil {
			_ = json.NewEncoder(&body).Encode(payload)
		}
		req := httptest.NewRequest(method, path, &body)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. HandleAddToken (import existing tokens with proxy credentials)
	recImport := doReq(http.MethodPost, "/v1/oauth-pool/accounts/import", map[string]any{
		"id":            "imported-claude",
		"provider":      "claude",
		"email":         "imp@example.com",
		"label":         "migrated",
		"access_token":  secretAccessImport,
		"refresh_token": secretRefreshImport,
		"id_token":      secretIDImport,
		"copilot_token": secretCopilotImport,
		"proxy_url":     "http://user:" + secretProxyPass + "@127.0.0.1:8888",
		"expires_in":    3600,
		"priority":      1,
	})
	if recImport.Code != http.StatusCreated {
		t.Fatalf("HandleAddToken expected 201, got %d: %s", recImport.Code, recImport.Body.String())
	}
	assertNoSecretLeak(t, "HandleAddToken", recImport.Body.String())

	// 2. HandleStartLogin + HandleCompleteLogin (PKCE flow)
	recStartPKCE := doReq(http.MethodPost, "/v1/oauth-pool/login/start", map[string]any{
		"provider": "claude",
		"flow":     "pkce",
		"label":    "pkce-acct",
	})
	if recStartPKCE.Code != http.StatusOK {
		t.Fatalf("HandleStartLogin(PKCE) expected 200, got %d: %s", recStartPKCE.Code, recStartPKCE.Body.String())
	}
	assertNoSecretLeak(t, "HandleStartLogin(PKCE)", recStartPKCE.Body.String())

	var pkceSess AuthSession
	_ = json.Unmarshal(recStartPKCE.Body.Bytes(), &pkceSess)
	if pkceSess.SessionID == "" || pkceSess.AuthorizeURL == "" || pkceSess.State == "" {
		t.Fatalf("incomplete PKCE session response: %+v", pkceSess)
	}

	recCompletePKCE := doReq(http.MethodPost, "/v1/oauth-pool/login/complete", map[string]any{
		"session_id": pkceSess.SessionID,
		"code":       "demo-auth-code",
		"state":      pkceSess.State,
	})
	if recCompletePKCE.Code != http.StatusOK {
		t.Fatalf("HandleCompleteLogin(PKCE) expected 200, got %d: %s", recCompletePKCE.Code, recCompletePKCE.Body.String())
	}
	assertNoSecretLeak(t, "HandleCompleteLogin(PKCE)", recCompletePKCE.Body.String())
	var pkceCompleteBody struct {
		Status  string        `json:"status"`
		Account PublicAccount `json:"account"`
	}
	_ = json.Unmarshal(recCompletePKCE.Body.Bytes(), &pkceCompleteBody)
	if pkceCompleteBody.Account.ID == "" {
		t.Fatalf("expected PKCE completed account ID, got %s", recCompletePKCE.Body.String())
	}

	// 3. HandleStartLogin + HandleCompleteLogin (Device Code flow: pending -> completed)
	recStartDev := doReq(http.MethodPost, "/v1/oauth-pool/login/start", map[string]any{
		"provider": "copilot",
	})
	if recStartDev.Code != http.StatusOK {
		t.Fatalf("HandleStartLogin(Device) expected 200, got %d: %s", recStartDev.Code, recStartDev.Body.String())
	}
	assertNoSecretLeak(t, "HandleStartLogin(Device)", recStartDev.Body.String())

	var devSess DeviceAuthSession
	_ = json.Unmarshal(recStartDev.Body.Bytes(), &devSess)
	if devSess.UserCode != "DEV-9876" {
		t.Fatalf("unexpected device session: %+v", devSess)
	}

	recPoll1 := doReq(http.MethodPost, "/v1/oauth-pool/login/complete", map[string]any{
		"session_id": devSess.SessionID,
	})
	if recPoll1.Code != http.StatusAccepted {
		t.Fatalf("expected 202 authorization_pending, got %d: %s", recPoll1.Code, recPoll1.Body.String())
	}
	assertNoSecretLeak(t, "HandleCompleteLogin(Device pending)", recPoll1.Body.String())

	recPoll2 := doReq(http.MethodPost, "/v1/oauth-pool/login/complete", map[string]any{
		"session_id": devSess.SessionID,
	})
	if recPoll2.Code != http.StatusOK {
		t.Fatalf("expected 200 device completed, got %d: %s", recPoll2.Code, recPoll2.Body.String())
	}
	assertNoSecretLeak(t, "HandleCompleteLogin(Device completed)", recPoll2.Body.String())

	// 4. HandleRefreshAccount (on PKCE account without fake proxy URL)
	recRefresh := doReq(http.MethodPost, "/v1/oauth-pool/accounts/"+pkceCompleteBody.Account.ID+"/refresh", nil)
	if recRefresh.Code != http.StatusOK {
		t.Fatalf("HandleRefreshAccount expected 200, got %d: %s", recRefresh.Code, recRefresh.Body.String())
	}
	assertNoSecretLeak(t, "HandleRefreshAccount", recRefresh.Body.String())

	// 5. HandleToggleAccount (PATCH enabled=false, priority=9, label)
	recToggle := doReq(http.MethodPatch, "/v1/oauth-pool/accounts/imported-claude", map[string]any{
		"enabled":  false,
		"priority": 9,
		"label":    "paused-account",
	})
	if recToggle.Code != http.StatusOK {
		t.Fatalf("HandleToggleAccount expected 200, got %d: %s", recToggle.Code, recToggle.Body.String())
	}
	assertNoSecretLeak(t, "HandleToggleAccount", recToggle.Body.String())
	if !strings.Contains(recToggle.Body.String(), `"status":"disabled"`) || !strings.Contains(recToggle.Body.String(), `"paused-account"`) {
		t.Fatalf("unexpected toggle response: %s", recToggle.Body.String())
	}

	// 6. HandleListAccounts & HandleStatus
	recList := doReq(http.MethodGet, "/v1/oauth-pool/accounts", nil)
	if recList.Code != http.StatusOK {
		t.Fatalf("HandleListAccounts expected 200, got %d", recList.Code)
	}
	assertNoSecretLeak(t, "HandleListAccounts", recList.Body.String())
	var listBody struct {
		Total    int             `json:"total"`
		Accounts []PublicAccount `json:"accounts"`
	}
	_ = json.Unmarshal(recList.Body.Bytes(), &listBody)
	if listBody.Total != 3 || len(listBody.Accounts) != 3 {
		t.Fatalf("expected 3 accounts listed, got %d", listBody.Total)
	}

	recStatus := doReq(http.MethodGet, "/v1/oauth-pool/status", nil)
	if recStatus.Code != http.StatusOK {
		t.Fatalf("HandleStatus expected 200, got %d", recStatus.Code)
	}
	assertNoSecretLeak(t, "HandleStatus", recStatus.Body.String())
	var statusResp PoolStatus
	_ = json.Unmarshal(recStatus.Body.Bytes(), &statusResp)
	if !statusResp.Enabled || statusResp.TotalAccounts != 3 || statusResp.DisabledAccounts != 1 || statusResp.ActiveAccounts != 2 {
		t.Fatalf("unexpected PoolStatus: %+v", statusResp)
	}

	// 7. HandleDeleteAccount
	recDel := doReq(http.MethodDelete, "/v1/oauth-pool/accounts/imported-claude", nil)
	if recDel.Code != http.StatusOK {
		t.Fatalf("HandleDeleteAccount expected 200, got %d: %s", recDel.Code, recDel.Body.String())
	}
	assertNoSecretLeak(t, "HandleDeleteAccount", recDel.Body.String())

	// Verify ServeHTTP stripped-prefix mounting also works.
	reqDirect := httptest.NewRequest(http.MethodGet, "/status", nil)
	recDirect := httptest.NewRecorder()
	h.ServeHTTP(recDirect, reqDirect)
	if recDirect.Code != http.StatusOK {
		t.Fatalf("ServeHTTP(/status) expected 200, got %d", recDirect.Code)
	}
	assertNoSecretLeak(t, "ServeHTTP(/status)", recDirect.Body.String())
}

func TestHandlersDisabledPoolBehavior(t *testing.T) {
	pool, err := NewPool(DefaultConfig())
	if err != nil {
		t.Fatalf("NewPool(disabled) failed: %v", err)
	}
	h := NewHandler(pool, nil)

	recStatus := httptest.NewRecorder()
	h.HandleStatus(recStatus, httptest.NewRequest(http.MethodGet, "/status", nil))
	if recStatus.Code != http.StatusOK {
		t.Fatalf("HandleStatus(disabled) expected 200, got %d", recStatus.Code)
	}
	if !strings.Contains(recStatus.Body.String(), `"enabled":false`) {
		t.Fatalf("expected enabled:false, got %s", recStatus.Body.String())
	}

	recList := httptest.NewRecorder()
	h.HandleListAccounts(recList, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	if recList.Code != http.StatusOK {
		t.Fatalf("HandleListAccounts(disabled) expected 200, got %d", recList.Code)
	}

	recStart := httptest.NewRecorder()
	h.HandleStartLogin(recStart, httptest.NewRequest(http.MethodPost, "/login/start", strings.NewReader(`{"provider":"claude"}`)))
	if recStart.Code != http.StatusServiceUnavailable {
		t.Fatalf("HandleStartLogin(disabled) expected 503, got %d", recStart.Code)
	}
}
