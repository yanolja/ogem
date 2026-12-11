package oauthpool

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeUnsignedTestJWT(claims map[string]any) string {
	hdr, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	pld, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(pld) + ".sig"
}

func TestGeneratePKCES256(t *testing.T) {
	v, c, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE failed: %v", err)
	}
	if len(v) < 43 || len(v) > 128 {
		t.Fatalf("verifier length %d outside RFC 7636 [43,128]", len(v))
	}
	sum := sha256.Sum256([]byte(v))
	expected := base64.RawURLEncoding.EncodeToString(sum[:])
	if c != expected {
		t.Fatalf("challenge mismatch: got %q want %q", c, expected)
	}
}

func TestPKCEAuthFlowManualAndCallbackURL(t *testing.T) {
	var seenChallenge string
	mockOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.FormValue("grant_type") != "authorization_code" {
			http.Error(w, "bad grant_type", http.StatusBadRequest)
			return
		}
		verifier := r.FormValue("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if gotChallenge != seenChallenge {
			http.Error(w, "PKCE S256 mismatch", http.StatusBadRequest)
			return
		}
		if r.FormValue("code") != "auth-code-xyz" {
			http.Error(w, "unexpected code", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		// #nosec G101 -- synthetic OAuth test response fixture
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "pkce_access_token_1",
			"refresh_token": "pkce_refresh_token_1",
			"id_token":      makeUnsignedTestJWT(map[string]any{"email": "codex-user@example.com"}),
			"expires_in":    3600,
			"scope":         "openid email offline_access",
		})
	}))
	defer mockOAuth.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Providers[ProviderCodex] = ProviderOAuthConfig{
		ClientID:     "test-codex-client",
		AuthorizeURL: mockOAuth.URL + "/oauth/authorize",
		TokenURL:     mockOAuth.URL + "/oauth/token",
		RedirectURI:  "http://127.0.0.1:1455/callback",
		Scopes:       []string{"openid", "email", "offline_access"},
	}

	fm := NewFlowManager(cfg)
	defer func() { _ = fm.Close() }()

	// 1. Complete using pasted full callback URL.
	sess, err := fm.StartAuth(context.Background(), ProviderCodex, AuthStartOptions{
		Label:    "codex-primary",
		Priority: 1,
	})
	if err != nil {
		t.Fatalf("StartAuth failed: %v", err)
	}
	parsedAuth, err := url.Parse(sess.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse AuthorizeURL: %v", err)
	}
	if parsedAuth.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("expected S256 challenge method, got %q", parsedAuth.Query().Get("code_challenge_method"))
	}
	seenChallenge = parsedAuth.Query().Get("code_challenge")
	if seenChallenge == "" {
		t.Fatal("missing code_challenge in AuthorizeURL")
	}

	// Ensure AuthSession JSON never includes a code_verifier field.
	sessJSON, _ := json.Marshal(sess)
	if strings.Contains(string(sessJSON), "code_verifier") {
		t.Fatalf("AuthSession JSON must not expose code_verifier: %s", string(sessJSON))
	}

	// Wrong state must be rejected with ErrInvalidState.
	if _, err := fm.CompleteAuth(context.Background(), sess.SessionID, "auth-code-xyz", "wrong-state"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("expected ErrInvalidState, got %v", err)
	}

	// Pasted full callback URL succeeds.
	callbackURL := fmt.Sprintf("http://127.0.0.1:1455/callback?code=auth-code-xyz&state=%s", url.QueryEscape(sess.State))
	acct, err := fm.CompleteAuth(context.Background(), sess.SessionID, callbackURL, "")
	if err != nil {
		t.Fatalf("CompleteAuth(callbackURL) failed: %v", err)
	}
	if acct.AccessToken != "pkce_access_token_1" || acct.RefreshToken != "pkce_refresh_token_1" {
		t.Fatalf("unexpected account tokens: %+v", acct)
	}
	if acct.Email != "codex-user@example.com" {
		t.Fatalf("expected email extracted from JWT, got %q", acct.Email)
	}
	if acct.Label != "codex-primary" {
		t.Fatalf("expected label codex-primary, got %q", acct.Label)
	}

	// 2. Complete using Claude-style "code#state" format.
	sess2, err := fm.StartAuth(context.Background(), ProviderCodex, AuthStartOptions{})
	if err != nil {
		t.Fatalf("StartAuth #2 failed: %v", err)
	}
	parsed2, _ := url.Parse(sess2.AuthorizeURL)
	seenChallenge = parsed2.Query().Get("code_challenge")
	acct2, err := fm.CompleteAuth(context.Background(), sess2.SessionID, "auth-code-xyz#"+sess2.State, "")
	if err != nil {
		t.Fatalf("CompleteAuth(code#state) failed: %v", err)
	}
	if acct2.AccessToken != "pkce_access_token_1" {
		t.Fatalf("unexpected account2 token: %+v", acct2)
	}
}

func TestPKCELoopbackCallbackListener(t *testing.T) {
	mockOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "loopback_access_token",
			"refresh_token": "loopback_refresh_token",
			"expires_in":    1800,
		})
	}))
	defer mockOAuth.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Providers[ProviderGemini] = ProviderOAuthConfig{
		ClientID:     "gemini-test-client",
		AuthorizeURL: mockOAuth.URL + "/authorize",
		TokenURL:     mockOAuth.URL + "/token",
	}

	fm := NewFlowManager(cfg)
	defer func() { _ = fm.Close() }()

	var hookedID atomic.Value
	fm.SetOnAccountReady(func(a *Account) error {
		hookedID.Store(a.ID)
		return nil
	})

	sess, err := fm.StartAuth(context.Background(), ProviderGemini, AuthStartOptions{
		StartLoopback: true,
		CallbackPort:  0, // ephemeral loopback port
		Label:         "gemini-loopback",
	})
	if err != nil {
		t.Fatalf("StartAuth(loopback) failed: %v", err)
	}
	if !sess.LoopbackActive {
		t.Fatal("expected LoopbackActive=true")
	}

	// Simulate browser redirect hitting the local loopback listener.
	cbURL := fmt.Sprintf("%s?code=loopback-code&state=%s", sess.RedirectURI, url.QueryEscape(sess.State))
	cbReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, cbURL, nil)
	if err != nil {
		t.Fatalf("create loopback callback request: %v", err)
	}
	cbReq.Close = true
	cbClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := cbClient.Do(cbReq)
	if err != nil {
		t.Fatalf("GET loopback callback failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected loopback HTTP 200, got %d", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	acct, err := fm.WaitLoopback(ctx, sess.SessionID)
	if err != nil && !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("WaitLoopback unexpected error: %v", err)
	}
	if acct != nil && acct.AccessToken != "loopback_access_token" {
		t.Fatalf("unexpected loopback token: %+v", acct)
	}
	if gotID, _ := hookedID.Load().(string); gotID == "" {
		t.Fatal("expected onAccountReady hook to be invoked by loopback handler")
	}
}

func TestCopilotDeviceCodeFlowAndTwoStepRefresh(t *testing.T) {
	var pollStep atomic.Int32
	var copilotExchangeCalls atomic.Int32
	var failFirstCopilotExchange atomic.Bool

	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "secret-device-code-999",
				"user_code":        "ABCD-1234",
				"verification_uri": "https://github.com/login/device",
				"expires_in":       900,
				"interval":         5,
			})
		case "/login/oauth/access_token":
			_ = r.ParseForm()
			if r.FormValue("grant_type") == "refresh_token" {
				// #nosec G101 -- synthetic OAuth test response fixture
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "ghu_refreshed_oauth_token",
					"refresh_token": "ghr_rotated_refresh_token",
					"expires_in":    28800,
				})
				return
			}
			step := pollStep.Add(1)
			switch step {
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "slow_down"})
			default:
				// #nosec G101 -- synthetic OAuth test response fixture
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "ghu_initial_oauth_token",
					"refresh_token": "ghr_initial_refresh_token",
					"token_type":    "bearer",
					"scope":         "read:user",
				})
			}
		case "/copilot_internal/v2/token":
			callNum := copilotExchangeCalls.Add(1)
			if failFirstCopilotExchange.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "bad credentials"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      fmt.Sprintf("copilot-jwt-v%d", callNum),
				"expires_at": time.Now().Add(30 * time.Minute).Unix(),
			})
		case "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"login": "octocat",
				"email": "octocat@github.com",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGH.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Providers[ProviderCopilot] = ProviderOAuthConfig{
		ClientID:        "Iv1.testcopilot",
		DeviceCodeURL:   mockGH.URL + "/login/device/code",
		TokenURL:        mockGH.URL + "/login/oauth/access_token",
		CopilotTokenURL: mockGH.URL + "/copilot_internal/v2/token",
		UserInfoURL:     mockGH.URL + "/user",
	}

	fm := NewFlowManager(cfg)
	defer func() { _ = fm.Close() }()

	sess, err := fm.StartDeviceAuth(context.Background(), ProviderCopilot)
	if err != nil {
		t.Fatalf("StartDeviceAuth failed: %v", err)
	}
	if sess.UserCode != "ABCD-1234" || sess.VerificationURI != "https://github.com/login/device" || sess.Interval != 5 {
		t.Fatalf("unexpected device session: %+v", sess)
	}
	sessJSON, _ := json.Marshal(sess)
	if strings.Contains(string(sessJSON), "secret-device-code-999") {
		t.Fatalf("DeviceAuthSession leaked secret device_code: %s", string(sessJSON))
	}

	// Poll 1 -> authorization_pending
	if _, err := fm.PollDeviceAuth(context.Background(), sess.SessionID); !errors.Is(err, ErrAuthorizationPending) {
		t.Fatalf("expected ErrAuthorizationPending, got %v", err)
	}
	// Poll 2 -> slow_down (bumps interval by +5s)
	if _, err := fm.PollDeviceAuth(context.Background(), sess.SessionID); !errors.Is(err, ErrSlowDown) {
		t.Fatalf("expected ErrSlowDown, got %v", err)
	}
	if gotInterval := fm.DeviceSessionInterval(sess.SessionID); gotInterval != 10 {
		t.Fatalf("expected interval bumped to 10 after slow_down, got %d", gotInterval)
	}

	// Poll 3 -> succeeds & runs step-2 Copilot token exchange!
	acct, err := fm.PollDeviceAuth(context.Background(), sess.SessionID)
	if err != nil {
		t.Fatalf("PollDeviceAuth final poll failed: %v", err)
	}
	if acct.AccessToken != "ghu_initial_oauth_token" {
		t.Fatalf("unexpected github access_token: %q", acct.AccessToken)
	}
	if acct.CopilotToken != "copilot-jwt-v1" || acct.CopilotExpiresAt.IsZero() {
		t.Fatalf("expected short-lived CopilotToken populated, got %+v", acct)
	}
	if acct.Email != "octocat@github.com" {
		t.Fatalf("expected GitHub user email, got %q", acct.Email)
	}

	// RefreshAccount: simulate expired GitHub token (401 on CopilotTokenURL) -> refreshes GitHub token -> retries Copilot JWT!
	failFirstCopilotExchange.Store(true)
	refreshed, err := fm.RefreshAccount(context.Background(), acct)
	if err != nil {
		t.Fatalf("RefreshAccount(copilot 2-step) failed: %v", err)
	}
	if refreshed.AccessToken != "ghu_refreshed_oauth_token" || refreshed.RefreshToken != "ghr_rotated_refresh_token" {
		t.Fatalf("expected GitHub token refreshed, got %+v", refreshed)
	}
	if refreshed.CopilotToken != "copilot-jwt-v3" {
		t.Fatalf("expected fresh Copilot JWT after fallback refresh, got %q", refreshed.CopilotToken)
	}
}

func TestDeviceFlowExpiredAndAccessDenied(t *testing.T) {
	var errToReturn atomic.Value
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/device":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dc-err-test",
				"user_code":        "ERR-0001",
				"verification_uri": "https://example.com/device",
				"expires_in":       600,
				"interval":         5,
			})
		case "/token":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": errToReturn.Load().(string)})
		}
	}))
	defer mockServer.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Providers[ProviderCodex] = ProviderOAuthConfig{
		ClientID:      "codex-device-test",
		DeviceCodeURL: mockServer.URL + "/device",
		TokenURL:      mockServer.URL + "/token",
	}
	fm := NewFlowManager(cfg)
	defer func() { _ = fm.Close() }()

	errToReturn.Store("expired_token")
	s1, err := fm.StartDeviceAuth(context.Background(), ProviderCodex)
	if err != nil {
		t.Fatalf("StartDeviceAuth s1 failed: %v", err)
	}
	if _, err := fm.PollDeviceAuth(context.Background(), s1.SessionID); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expected ErrSessionExpired, got %v", err)
	}

	errToReturn.Store("access_denied")
	s2, err := fm.StartDeviceAuth(context.Background(), ProviderCodex)
	if err != nil {
		t.Fatalf("StartDeviceAuth s2 failed: %v", err)
	}
	if _, err := fm.PollDeviceAuth(context.Background(), s2.SessionID); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied, got %v", err)
	}
}
