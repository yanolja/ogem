package oauthpool

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/yanolja/ogem/provider"
)

const (
	pkceVerifierBytes = 32
	oauthStateBytes   = 24
	sessionIDBytes    = 18

	defaultDeviceIntervalSec = 5
	defaultDeviceExpirySec   = 900
	defaultTokenExpirySec    = 3600
	copilotDefaultExpirySec  = 1800

	copilotEditorVersion       = "vscode/1.99.0"
	copilotEditorPluginVersion = "copilot-chat/0.26.0"
	copilotUserAgent           = "GithubCopilot/1.300.0"
)

// OAuthError represents a structured error returned by an upstream OAuth2 token
// or device authorization endpoint.
type OAuthError struct {
	StatusCode  int
	Code        string
	Description string
}

func (e *OAuthError) Error() string {
	if e == nil {
		return ""
	}
	parts := make([]string, 0, 3)
	if e.StatusCode > 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", e.StatusCode))
	}
	if e.Code != "" {
		parts = append(parts, e.Code)
	}
	if e.Description != "" {
		parts = append(parts, e.Description)
	}
	if len(parts) == 0 {
		return "oauth error"
	}
	return "oauth error: " + strings.Join(parts, ": ")
}

// IsPermanent reports whether the OAuth error indicates an unrecoverable credential
// failure (such as a revoked or already-consumed single-use refresh token).
func (e *OAuthError) IsPermanent() bool {
	if e == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(e.Code)) {
	case "invalid_grant", "invalid_client", "unauthorized_client", "access_denied", "invalid_scope", "unsupported_grant_type":
		return true
	}
	return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden
}

// IsTransient reports whether the OAuth error is likely temporary and safe to retry with backoff.
func (e *OAuthError) IsTransient() bool {
	if e == nil {
		return false
	}
	if e.IsPermanent() {
		return false
	}
	return e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode >= http.StatusInternalServerError ||
		e.StatusCode == 0
}

// GeneratePKCE generates an RFC 7636 PKCE S256 verifier and code_challenge pair
// using crypto/rand and SHA-256.
func GeneratePKCE() (verifier string, challenge string, err error) {
	verifier, err = generateRandomToken(pkceVerifierBytes)
	if err != nil {
		return "", "", fmt.Errorf("oauthpool: generate PKCE verifier: %w", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func generateRandomToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// AuthStartOptions configures optional metadata and loopback callback behavior
// when initiating a PKCE or Device Code login flow.
type AuthStartOptions struct {
	Label         string
	ProxyURL      string
	Priority      int
	Weight        int
	RedirectURI   string
	StartLoopback bool
	CallbackPort  int
	Scopes        []string
}

// AuthSession holds the public fields returned when starting a PKCE S256 login flow.
// The PKCE code_verifier is never included in this struct.
type AuthSession struct {
	SessionID      string       `json:"session_id"`
	Provider       ProviderType `json:"provider"`
	FlowType       string       `json:"flow_type"`
	AuthorizeURL   string       `json:"authorize_url"`
	State          string       `json:"state"`
	RedirectURI    string       `json:"redirect_uri"`
	ExpiresAt      time.Time    `json:"expires_at"`
	LoopbackActive bool         `json:"loopback_active,omitempty"`
}

// DeviceAuthSession holds the public fields returned when starting an RFC 8628
// Device Code login flow (GitHub Copilot or Codex). The secret device_code is
// kept server-side and never serialized.
type DeviceAuthSession struct {
	SessionID               string       `json:"session_id"`
	Provider                ProviderType `json:"provider"`
	FlowType                string       `json:"flow_type"`
	UserCode                string       `json:"user_code"`
	VerificationURI         string       `json:"verification_uri"`
	VerificationURIComplete string       `json:"verification_uri_complete,omitempty"`
	ExpiresAt               time.Time    `json:"expires_at"`
	Interval                int          `json:"interval"`
}

type pkceSessionState struct {
	session      AuthSession
	codeVerifier string
	opts         AuthStartOptions
	server       *http.Server
	expireTimer  *time.Timer

	doneOnce  sync.Once
	doneCh    chan struct{}
	result    *Account
	resultErr error
}

func (s *pkceSessionState) finish(acct *Account, err error) {
	s.doneOnce.Do(func() {
		s.result = acct
		s.resultErr = err
		if s.expireTimer != nil {
			s.expireTimer.Stop()
		}
		close(s.doneCh)
		if s.server != nil {
			srv := s.server
			go func() {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutdownCtx)
			}()
		}
	})
}

type deviceSessionState struct {
	session    DeviceAuthSession
	deviceCode string
	opts       AuthStartOptions
}

// FlowManager executes OAuth2 PKCE S256 flows, Device Code flows, and token
// refreshes using only the Go standard library.
type FlowManager struct {
	mu             sync.Mutex
	cfg            Config
	pkceSessions   map[string]*pkceSessionState
	deviceSessions map[string]*deviceSessionState
	defaultClient  *http.Client
	proxyClients   map[string]*http.Client
	sessionTTL     time.Duration
	nowFunc        func() time.Time
	onAccountReady func(*Account) error
}

// NewFlowManager creates a FlowManager configured with cfg.
func NewFlowManager(cfg Config) *FlowManager {
	return &FlowManager{
		cfg:            cfg.Normalized(),
		pkceSessions:   make(map[string]*pkceSessionState),
		deviceSessions: make(map[string]*deviceSessionState),
		defaultClient:  provider.NewHTTPClient(),
		proxyClients:   make(map[string]*http.Client),
		sessionTTL:     DefaultAuthSessionTTL,
		nowFunc:        time.Now,
	}
}

// SetOnAccountReady registers a hook invoked when a background loopback PKCE
// callback finishes creating an Account.
func (fm *FlowManager) SetOnAccountReady(fn func(*Account) error) {
	fm.mu.Lock()
	fm.onAccountReady = fn
	fm.mu.Unlock()
}

// Close shuts down any active loopback callback servers and closes idle HTTP connections.
func (fm *FlowManager) Close() error {
	fm.mu.Lock()
	sessions := make([]*pkceSessionState, 0, len(fm.pkceSessions))
	for _, s := range fm.pkceSessions {
		sessions = append(sessions, s)
	}
	fm.pkceSessions = make(map[string]*pkceSessionState)
	fm.deviceSessions = make(map[string]*deviceSessionState)
	defaultClient := fm.defaultClient
	proxyClients := fm.proxyClients
	fm.proxyClients = make(map[string]*http.Client)
	fm.mu.Unlock()

	for _, s := range sessions {
		s.finish(nil, ErrSessionExpired)
	}
	if defaultClient != nil {
		defaultClient.CloseIdleConnections()
	}
	for _, c := range proxyClients {
		if c != nil {
			c.CloseIdleConnections()
		}
	}
	return nil
}

func (fm *FlowManager) now() time.Time {
	fm.mu.Lock()
	fn := fm.nowFunc
	fm.mu.Unlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func (fm *FlowManager) nowLocked() time.Time {
	if fm.nowFunc != nil {
		return fm.nowFunc().UTC()
	}
	return time.Now().UTC()
}

// HasSession checks whether sessionID belongs to an active PKCE or Device flow.
func (fm *FlowManager) HasSession(sessionID string) (string, bool) {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if _, ok := fm.pkceSessions[sessionID]; ok {
		return FlowTypePKCE, true
	}
	if _, ok := fm.deviceSessions[sessionID]; ok {
		return FlowTypeDevice, true
	}
	return "", false
}

// DeviceSessionInterval returns the current polling interval (seconds) for an active device session.
func (fm *FlowManager) DeviceSessionInterval(sessionID string) int {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if ds, ok := fm.deviceSessions[sessionID]; ok {
		return ds.session.Interval
	}
	return defaultDeviceIntervalSec
}

// StartAuth initiates an OAuth2 Authorization Code + PKCE S256 login flow.
// When opts.StartLoopback is true, a temporary local callback listener is started
// on 127.0.0.1:<CallbackPort> (or ephemeral port 0) so browser redirects complete automatically;
// manual completion via CompleteAuth remains supported simultaneously for headless/web UIs.
func (fm *FlowManager) StartAuth(ctx context.Context, p ProviderType, opts AuthStartOptions) (*AuthSession, error) {
	pcfg, err := fm.cfg.ProviderConfig(p)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(pcfg.AuthorizeURL) == "" || strings.TrimSpace(pcfg.TokenURL) == "" {
		return nil, fmt.Errorf("oauthpool: provider %s does not support PKCE authorization code flow (use device flow)", p)
	}
	if strings.TrimSpace(opts.ProxyURL) != "" {
		if err := validateProxyURL(opts.ProxyURL); err != nil {
			return nil, fmt.Errorf("oauthpool: invalid proxy_url: %w", err)
		}
	}

	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		return nil, err
	}
	state, err := generateRandomToken(oauthStateBytes)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: generate oauth state: %w", err)
	}
	sessionID, err := generateRandomToken(sessionIDBytes)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: generate session id: %w", err)
	}

	redirectURI := strings.TrimSpace(opts.RedirectURI)
	if redirectURI == "" {
		redirectURI = strings.TrimSpace(pcfg.RedirectURI)
	}

	var (
		listener net.Listener
		cbPath   = "/callback"
	)
	if opts.StartLoopback {
		if redirectURI != "" {
			if parsed, parseErr := url.Parse(redirectURI); parseErr == nil && parsed.Path != "" {
				cbPath = parsed.Path
			}
		}
		port := opts.CallbackPort
		if port < 0 || port > 65535 {
			return nil, fmt.Errorf("oauthpool: invalid callback_port %d", port)
		}
		lc := net.ListenConfig{}
		listener, err = lc.Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return nil, fmt.Errorf("oauthpool: bind loopback callback listener: %w", err)
		}
		redirectURI = fmt.Sprintf("http://%s%s", listener.Addr().String(), cbPath)
	}
	if redirectURI == "" {
		redirectURI = "http://127.0.0.1:1455/callback"
	}

	scopes := pcfg.Scopes
	if len(opts.Scopes) > 0 {
		scopes = opts.Scopes
	}

	authURL, err := buildAuthorizeURL(pcfg, redirectURI, scopes, state, challenge)
	if err != nil {
		if listener != nil {
			_ = listener.Close()
		}
		return nil, err
	}

	now := fm.now()
	ttl := fm.sessionTTL
	if ttl <= 0 {
		ttl = DefaultAuthSessionTTL
	}

	sess := AuthSession{
		SessionID:      sessionID,
		Provider:       p,
		FlowType:       FlowTypePKCE,
		AuthorizeURL:   authURL,
		State:          state,
		RedirectURI:    redirectURI,
		ExpiresAt:      now.Add(ttl),
		LoopbackActive: listener != nil,
	}

	st := &pkceSessionState{
		session:      sess,
		codeVerifier: verifier,
		opts:         opts,
		doneCh:       make(chan struct{}),
	}

	if listener != nil {
		mux := http.NewServeMux()
		mux.HandleFunc(cbPath, fm.makeLoopbackHandler(sessionID))
		srv := &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		st.server = srv
		st.expireTimer = time.AfterFunc(ttl, func() {
			fm.expirePKCESession(sessionID)
		})
		go func() {
			_ = srv.Serve(listener)
		}()
	}

	fm.mu.Lock()
	fm.sweepExpiredLocked(now)
	fm.pkceSessions[sessionID] = st
	fm.mu.Unlock()

	cp := sess
	return &cp, nil
}

func (fm *FlowManager) makeLoopbackHandler(sessionID string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		q := r.URL.Query()
		if errCode := strings.TrimSpace(q.Get("error")); errCode != "" {
			desc := strings.TrimSpace(q.Get("error_description"))
			oauthErr := &OAuthError{Code: errCode, Description: desc}
			fm.failPKCESession(sessionID, oauthErr)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<html><body><h2>Authentication failed</h2><p>%s</p></body></html>", html.EscapeString(oauthErr.Error()))
			return
		}

		code := strings.TrimSpace(q.Get("code"))
		state := strings.TrimSpace(q.Get("state"))
		acct, err := fm.CompleteAuth(r.Context(), sessionID, code, state)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<html><body><h2>Authentication failed</h2><p>%s</p></body></html>", html.EscapeString(err.Error()))
			return
		}

		fm.mu.Lock()
		hook := fm.onAccountReady
		fm.mu.Unlock()
		if hook != nil {
			if hookErr := hook(acct); hookErr != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprintf(w, "<html><body><h2>Account save failed</h2><p>%s</p></body></html>", html.EscapeString(hookErr.Error()))
				return
			}
		}

		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "<html><body><h2>Authentication successful</h2><p>Account %s connected. You may close this window.</p></body></html>", html.EscapeString(acct.ID))
	}
}

func (fm *FlowManager) failPKCESession(sessionID string, err error) {
	fm.mu.Lock()
	st, ok := fm.pkceSessions[sessionID]
	if ok {
		delete(fm.pkceSessions, sessionID)
	}
	fm.mu.Unlock()
	if ok {
		st.finish(nil, err)
	}
}

func (fm *FlowManager) expirePKCESession(sessionID string) {
	fm.mu.Lock()
	st, ok := fm.pkceSessions[sessionID]
	if ok {
		delete(fm.pkceSessions, sessionID)
	}
	fm.mu.Unlock()
	if ok {
		st.finish(nil, ErrSessionExpired)
	}
}

// WaitLoopback blocks until the loopback callback completes for sessionID or ctx is cancelled.
func (fm *FlowManager) WaitLoopback(ctx context.Context, sessionID string) (*Account, error) {
	fm.mu.Lock()
	st, ok := fm.pkceSessions[sessionID]
	fm.mu.Unlock()
	if !ok {
		return nil, ErrSessionNotFound
	}
	select {
	case <-st.doneCh:
		return st.result.Clone(), st.resultErr
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// CompleteAuth completes a PKCE S256 login flow using either a raw authorization
// code, a "code#state" string, or a full pasted callback URL.
func (fm *FlowManager) CompleteAuth(ctx context.Context, sessionID string, codeOrURL string, state string) (*Account, error) {
	fm.mu.Lock()
	st, ok := fm.pkceSessions[sessionID]
	fm.mu.Unlock()
	if !ok {
		return nil, ErrSessionNotFound
	}

	// If the loopback server already finished this session, return its result.
	select {
	case <-st.doneCh:
		if st.resultErr != nil {
			return nil, st.resultErr
		}
		return st.result.Clone(), nil
	default:
	}

	if fm.now().After(st.session.ExpiresAt) {
		fm.expirePKCESession(sessionID)
		return nil, ErrSessionExpired
	}

	code, parsedState, err := parseCodeAndState(codeOrURL, state)
	if err != nil {
		return nil, err
	}
	if code == "" {
		return nil, fmt.Errorf("oauthpool: authorization code is required")
	}

	// Validate state in constant time whenever provided or expected.
	if parsedState == "" {
		return nil, ErrInvalidState
	}
	if subtle.ConstantTimeCompare([]byte(parsedState), []byte(st.session.State)) != 1 {
		return nil, ErrInvalidState
	}

	pcfg, err := fm.cfg.ProviderConfig(st.session.Provider)
	if err != nil {
		return nil, err
	}
	proxyURL := firstNonEmpty(st.opts.ProxyURL, pcfg.ProxyURL)

	params := map[string]string{
		"grant_type":    "authorization_code",
		"code":          code,
		"redirect_uri":  st.session.RedirectURI,
		"client_id":     pcfg.ClientID,
		"code_verifier": st.codeVerifier,
	}
	if pcfg.ClientSecret != "" {
		params["client_secret"] = pcfg.ClientSecret
	}
	if st.session.Provider == ProviderClaude && pcfg.TokenRequestFormat == "json" {
		params["state"] = st.session.State
	}

	tokResp, err := fm.postTokenEndpoint(ctx, pcfg, params, proxyURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return nil, fmt.Errorf("oauthpool: token endpoint returned empty access_token")
	}

	acct := fm.buildAccountFromToken(ctx, st.session.Provider, pcfg, tokResp, st.opts, proxyURL)

	fm.mu.Lock()
	delete(fm.pkceSessions, sessionID)
	fm.mu.Unlock()
	st.finish(acct, nil)

	return acct.Clone(), nil
}

// StartDeviceAuth initiates an RFC 8628 Device Authorization Grant flow
// (supported by GitHub Copilot, OpenAI Codex, or any provider with DeviceCodeURL configured).
func (fm *FlowManager) StartDeviceAuth(ctx context.Context, p ProviderType, opts ...AuthStartOptions) (*DeviceAuthSession, error) {
	var opt AuthStartOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	pcfg, err := fm.cfg.ProviderConfig(p)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(pcfg.DeviceCodeURL) == "" || strings.TrimSpace(pcfg.TokenURL) == "" {
		return nil, fmt.Errorf("oauthpool: provider %s does not have device_code_url configured", p)
	}
	if strings.TrimSpace(opt.ProxyURL) != "" {
		if err := validateProxyURL(opt.ProxyURL); err != nil {
			return nil, fmt.Errorf("oauthpool: invalid proxy_url: %w", err)
		}
	}

	scopes := pcfg.Scopes
	if len(opt.Scopes) > 0 {
		scopes = opt.Scopes
	}

	form := url.Values{}
	if pcfg.ClientID != "" {
		form.Set("client_id", pcfg.ClientID)
	}
	if len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}

	proxyURL := firstNonEmpty(opt.ProxyURL, pcfg.ProxyURL)
	client, err := fm.httpClientForProxy(proxyURL)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pcfg.DeviceCodeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("oauthpool: create device code request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	applyExtraHeaders(req, pcfg.ExtraHeaders)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: device code request failed: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxErrorBodyBytes*4)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: read device code response: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, parseOAuthErrorResponse(resp.StatusCode, body)
	}

	var raw struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURL         string `json:"verification_url"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
		Error                   string `json:"error"`
		ErrorDescription        string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("oauthpool: decode device code response: %w", err)
	}
	if raw.Error != "" {
		return nil, &OAuthError{StatusCode: resp.StatusCode, Code: raw.Error, Description: raw.ErrorDescription}
	}
	if strings.TrimSpace(raw.DeviceCode) == "" || strings.TrimSpace(raw.UserCode) == "" {
		return nil, fmt.Errorf("oauthpool: device code response missing device_code or user_code")
	}

	verificationURI := firstNonEmpty(raw.VerificationURI, raw.VerificationURL)
	expiresIn := raw.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = defaultDeviceExpirySec
	}
	interval := raw.Interval
	if interval <= 0 {
		interval = defaultDeviceIntervalSec
	}

	sessionID, err := generateRandomToken(sessionIDBytes)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: generate device session id: %w", err)
	}

	now := fm.now()
	sess := DeviceAuthSession{
		SessionID:               sessionID,
		Provider:                p,
		FlowType:                FlowTypeDevice,
		UserCode:                raw.UserCode,
		VerificationURI:         verificationURI,
		VerificationURIComplete: raw.VerificationURIComplete,
		ExpiresAt:               now.Add(time.Duration(expiresIn) * time.Second),
		Interval:                interval,
	}

	fm.mu.Lock()
	fm.sweepExpiredLocked(now)
	fm.deviceSessions[sessionID] = &deviceSessionState{
		session:    sess,
		deviceCode: raw.DeviceCode,
		opts:       opt,
	}
	fm.mu.Unlock()

	cp := sess
	return &cp, nil
}

// PollDeviceAuth polls the upstream token endpoint once for a pending Device Code session.
// It returns:
//   - (*Account, nil) when authorization succeeds
//   - (nil, ErrAuthorizationPending) while waiting for the user
//   - (nil, ErrSlowDown) if upstream requests slower polling (and bumps session Interval by 5s)
//   - (nil, ErrSessionExpired) if the device code expired
//   - (nil, ErrAccessDenied) if the user denied authorization
func (fm *FlowManager) PollDeviceAuth(ctx context.Context, sessionID string) (*Account, error) {
	fm.mu.Lock()
	ds, ok := fm.deviceSessions[sessionID]
	if !ok {
		fm.mu.Unlock()
		return nil, ErrSessionNotFound
	}
	if fm.nowLocked().After(ds.session.ExpiresAt) {
		delete(fm.deviceSessions, sessionID)
		fm.mu.Unlock()
		return nil, ErrSessionExpired
	}
	providerType := ds.session.Provider
	deviceCode := ds.deviceCode
	opts := ds.opts
	fm.mu.Unlock()

	pcfg, err := fm.cfg.ProviderConfig(providerType)
	if err != nil {
		return nil, err
	}
	proxyURL := firstNonEmpty(opts.ProxyURL, pcfg.ProxyURL)

	params := map[string]string{
		"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
		"device_code": deviceCode,
		"client_id":   pcfg.ClientID,
	}
	if pcfg.ClientSecret != "" {
		params["client_secret"] = pcfg.ClientSecret
	}

	tokResp, err := fm.postTokenEndpoint(ctx, pcfg, params, proxyURL)
	if err != nil {
		var oauthErr *OAuthError
		if errors.As(err, &oauthErr) {
			switch strings.ToLower(strings.TrimSpace(oauthErr.Code)) {
			case "authorization_pending":
				return nil, ErrAuthorizationPending
			case "slow_down":
				fm.mu.Lock()
				if cur, exists := fm.deviceSessions[sessionID]; exists {
					cur.session.Interval += defaultDeviceIntervalSec
				}
				fm.mu.Unlock()
				return nil, ErrSlowDown
			case "expired_token":
				fm.mu.Lock()
				delete(fm.deviceSessions, sessionID)
				fm.mu.Unlock()
				return nil, ErrSessionExpired
			case "access_denied":
				fm.mu.Lock()
				delete(fm.deviceSessions, sessionID)
				fm.mu.Unlock()
				return nil, ErrAccessDenied
			}
		}
		return nil, err
	}

	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return nil, fmt.Errorf("oauthpool: device token endpoint returned empty access_token")
	}

	acct := fm.buildAccountFromToken(ctx, providerType, pcfg, tokResp, opts, proxyURL)

	// GitHub Copilot 2-step flow: exchange GitHub OAuth access_token for short-lived Copilot JWT.
	if providerType == ProviderCopilot {
		copilotTok, copilotExp, err := fm.exchangeCopilotToken(ctx, pcfg, acct.AccessToken, proxyURL)
		if err != nil {
			return nil, fmt.Errorf("oauthpool: exchange GitHub token for Copilot token: %w", err)
		}
		acct.CopilotToken = copilotTok
		acct.CopilotExpiresAt = copilotExp
		if acct.ExpiresAt.IsZero() {
			acct.ExpiresAt = copilotExp
		}
	}

	fm.mu.Lock()
	delete(fm.deviceSessions, sessionID)
	fm.mu.Unlock()

	return acct.Clone(), nil
}

// RefreshAccount refreshes the credentials of acct using its provider's OAuth
// token endpoint (including GitHub Copilot's 2-step GitHub -> Copilot JWT exchange).
// It returns a new cloned Account with updated tokens without mutating the caller's pointer.
func (fm *FlowManager) RefreshAccount(ctx context.Context, acct *Account) (*Account, error) {
	if acct == nil {
		return nil, fmt.Errorf("oauthpool: account is nil")
	}
	pcfg, err := fm.cfg.ProviderConfig(acct.Provider)
	if err != nil {
		return nil, err
	}
	proxyURL := firstNonEmpty(acct.ProxyURL, pcfg.ProxyURL)
	updated := acct.Clone()
	now := fm.now()

	if acct.Provider == ProviderCopilot {
		return fm.refreshCopilotAccount(ctx, pcfg, updated, proxyURL, now)
	}

	if strings.TrimSpace(updated.RefreshToken) == "" {
		return nil, &OAuthError{
			StatusCode:  http.StatusBadRequest,
			Code:        "invalid_grant",
			Description: "account has no refresh_token",
		}
	}
	if strings.TrimSpace(pcfg.TokenURL) == "" {
		return nil, fmt.Errorf("oauthpool: provider %s missing token_url", acct.Provider)
	}

	params := map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": updated.RefreshToken,
		"client_id":     pcfg.ClientID,
	}
	if pcfg.ClientSecret != "" {
		params["client_secret"] = pcfg.ClientSecret
	}

	tokResp, err := fm.postTokenEndpoint(ctx, pcfg, params, proxyURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return nil, fmt.Errorf("oauthpool: refresh response missing access_token")
	}

	updated.AccessToken = tokResp.AccessToken
	// Preserve existing refresh token if upstream did not issue a rotated one.
	if strings.TrimSpace(tokResp.RefreshToken) != "" {
		updated.RefreshToken = tokResp.RefreshToken
	}
	if strings.TrimSpace(tokResp.IDToken) != "" {
		updated.IDToken = tokResp.IDToken
		if updated.Email == "" {
			updated.Email = ExtractEmailFromJWT(tokResp.IDToken)
		}
	}
	if tokResp.ExpiresIn > 0 {
		updated.ExpiresAt = now.Add(time.Duration(tokResp.ExpiresIn) * time.Second)
	} else {
		updated.ExpiresAt = now.Add(defaultTokenExpirySec * time.Second)
	}
	if tokResp.Scope != "" {
		updated.Scopes = strings.Fields(tokResp.Scope)
	}
	updated.LastRefreshedAt = now
	updated.UpdatedAt = now
	updated.Status = StatusActive
	updated.LastError = ""
	return updated, nil
}

func (fm *FlowManager) refreshCopilotAccount(
	ctx context.Context,
	pcfg ProviderOAuthConfig,
	updated *Account,
	proxyURL string,
	now time.Time,
) (*Account, error) {
	if updated.AccessToken == "" && updated.RefreshToken == "" {
		return nil, &OAuthError{
			StatusCode:  http.StatusBadRequest,
			Code:        "invalid_grant",
			Description: "copilot account has neither github access_token nor refresh_token",
		}
	}

	refreshGitHubToken := func() error {
		if strings.TrimSpace(updated.RefreshToken) == "" {
			return fmt.Errorf("no github refresh_token available")
		}
		params := map[string]string{
			"grant_type":    "refresh_token",
			"refresh_token": updated.RefreshToken,
			"client_id":     pcfg.ClientID,
		}
		if pcfg.ClientSecret != "" {
			params["client_secret"] = pcfg.ClientSecret
		}
		tokResp, err := fm.postTokenEndpoint(ctx, pcfg, params, proxyURL)
		if err != nil {
			return err
		}
		if strings.TrimSpace(tokResp.AccessToken) == "" {
			return fmt.Errorf("github refresh returned empty access_token")
		}
		updated.AccessToken = tokResp.AccessToken
		if strings.TrimSpace(tokResp.RefreshToken) != "" {
			updated.RefreshToken = tokResp.RefreshToken
		}
		if tokResp.ExpiresIn > 0 {
			updated.ExpiresAt = now.Add(time.Duration(tokResp.ExpiresIn) * time.Second)
		}
		return nil
	}

	if updated.AccessToken == "" {
		if err := refreshGitHubToken(); err != nil {
			return nil, err
		}
	}

	copilotTok, copilotExp, err := fm.exchangeCopilotToken(ctx, pcfg, updated.AccessToken, proxyURL)
	if err != nil {
		var oauthErr *OAuthError
		if errors.As(err, &oauthErr) && (oauthErr.StatusCode == http.StatusUnauthorized || oauthErr.StatusCode == http.StatusForbidden) && updated.RefreshToken != "" {
			if ghErr := refreshGitHubToken(); ghErr != nil {
				return nil, ghErr
			}
			copilotTok, copilotExp, err = fm.exchangeCopilotToken(ctx, pcfg, updated.AccessToken, proxyURL)
		}
	}
	if err != nil {
		return nil, err
	}

	updated.CopilotToken = copilotTok
	updated.CopilotExpiresAt = copilotExp
	if updated.ExpiresAt.IsZero() || updated.ExpiresAt.Before(copilotExp) {
		updated.ExpiresAt = copilotExp
	}
	updated.LastRefreshedAt = now
	updated.UpdatedAt = now
	updated.Status = StatusActive
	updated.LastError = ""
	return updated, nil
}

type tokenEndpointResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	IDToken          string `json:"id_token"`
	TokenType        string `json:"token_type"`
	Scope            string `json:"scope"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (fm *FlowManager) postTokenEndpoint(
	ctx context.Context,
	pcfg ProviderOAuthConfig,
	params map[string]string,
	proxyURL string,
) (*tokenEndpointResponse, error) {
	if err := validateHTTPURL(pcfg.TokenURL); err != nil {
		return nil, fmt.Errorf("oauthpool: invalid token_url: %w", err)
	}
	client, err := fm.httpClientForProxy(proxyURL)
	if err != nil {
		return nil, err
	}

	var (
		bodyReader  io.Reader
		contentType string
	)
	if strings.EqualFold(strings.TrimSpace(pcfg.TokenRequestFormat), "json") {
		payload, marshalErr := json.Marshal(params)
		if marshalErr != nil {
			return nil, fmt.Errorf("oauthpool: marshal token request: %w", marshalErr)
		}
		bodyReader = bytes.NewReader(payload)
		contentType = "application/json"
	} else {
		form := url.Values{}
		for k, v := range params {
			if v != "" {
				form.Set(k, v)
			}
		}
		bodyReader = strings.NewReader(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pcfg.TokenURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: create token request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	applyExtraHeaders(req, pcfg.ExtraHeaders)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: token request failed: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxErrorBodyBytes*4)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: read token response: %w", err)
	}

	var tok tokenEndpointResponse
	// Support both standard JSON and legacy GitHub urlencoded responses.
	if err := json.Unmarshal(body, &tok); err != nil {
		if vals, qErr := url.ParseQuery(string(body)); qErr == nil && (vals.Get("access_token") != "" || vals.Get("error") != "") {
			tok.AccessToken = vals.Get("access_token")
			tok.RefreshToken = vals.Get("refresh_token")
			tok.TokenType = vals.Get("token_type")
			tok.Scope = vals.Get("scope")
			tok.Error = vals.Get("error")
			tok.ErrorDescription = vals.Get("error_description")
			if expStr := vals.Get("expires_in"); expStr != "" {
				if v, pErr := strconv.ParseInt(expStr, 10, 64); pErr == nil {
					tok.ExpiresIn = v
				}
			}
		} else {
			if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
				return nil, parseOAuthErrorResponse(resp.StatusCode, body)
			}
			return nil, fmt.Errorf("oauthpool: decode token response: %w", err)
		}
	}

	if tok.Error != "" {
		return nil, &OAuthError{
			StatusCode:  resp.StatusCode,
			Code:        tok.Error,
			Description: tok.ErrorDescription,
		}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, parseOAuthErrorResponse(resp.StatusCode, body)
	}
	return &tok, nil
}

func (fm *FlowManager) exchangeCopilotToken(
	ctx context.Context,
	pcfg ProviderOAuthConfig,
	githubToken string,
	proxyURL string,
) (string, time.Time, error) {
	if err := validateHTTPURL(pcfg.CopilotTokenURL); err != nil {
		return "", time.Time{}, fmt.Errorf("oauthpool: invalid copilot_token_url: %w", err)
	}
	client, err := fm.httpClientForProxy(proxyURL)
	if err != nil {
		return "", time.Time{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pcfg.CopilotTokenURL, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("oauthpool: create copilot token request: %w", err)
	}
	req.Header.Set("Authorization", "token "+githubToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Editor-Version", copilotEditorVersion)
	req.Header.Set("Editor-Plugin-Version", copilotEditorPluginVersion)
	req.Header.Set("User-Agent", copilotUserAgent)
	applyExtraHeaders(req, pcfg.ExtraHeaders)

	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("oauthpool: copilot token exchange failed: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxErrorBodyBytes*4)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("oauthpool: read copilot token response: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", time.Time{}, parseOAuthErrorResponse(resp.StatusCode, body)
	}

	var parsed struct {
		Token     string          `json:"token"`
		ExpiresAt json.RawMessage `json:"expires_at"`
		ExpiresIn int64           `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", time.Time{}, fmt.Errorf("oauthpool: decode copilot token response: %w", err)
	}
	if strings.TrimSpace(parsed.Token) == "" {
		return "", time.Time{}, fmt.Errorf("oauthpool: copilot token exchange returned empty token")
	}

	now := fm.now()
	exp := parseFlexibleExpiry(parsed.ExpiresAt, parsed.ExpiresIn, now, copilotDefaultExpirySec)
	return parsed.Token, exp, nil
}

func parseFlexibleExpiry(raw json.RawMessage, expiresIn int64, now time.Time, defaultSec int64) time.Time {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var unixSec int64
		if err := json.Unmarshal(trimmed, &unixSec); err == nil && unixSec > 0 {
			return time.Unix(unixSec, 0).UTC()
		}
		var strVal string
		if err := json.Unmarshal(trimmed, &strVal); err == nil && strVal != "" {
			if t, err := time.Parse(time.RFC3339, strVal); err == nil {
				return t.UTC()
			}
			if v, err := strconv.ParseInt(strVal, 10, 64); err == nil && v > 0 {
				return time.Unix(v, 0).UTC()
			}
		}
	}
	if expiresIn > 0 {
		return now.Add(time.Duration(expiresIn) * time.Second)
	}
	return now.Add(time.Duration(defaultSec) * time.Second)
}

func (fm *FlowManager) buildAccountFromToken(
	ctx context.Context,
	p ProviderType,
	pcfg ProviderOAuthConfig,
	tok *tokenEndpointResponse,
	opts AuthStartOptions,
	proxyURL string,
) *Account {
	now := fm.now()
	var expiresAt time.Time
	if tok.ExpiresIn > 0 {
		expiresAt = now.Add(time.Duration(tok.ExpiresIn) * time.Second)
	} else if p != ProviderCopilot {
		expiresAt = now.Add(defaultTokenExpirySec * time.Second)
	}

	email := ExtractEmailFromJWT(tok.IDToken)
	if email == "" && strings.TrimSpace(pcfg.UserInfoURL) != "" {
		email = fm.fetchUserEmailBestEffort(ctx, p, pcfg, tok.AccessToken, proxyURL)
	}

	scopes := pcfg.Scopes
	if tok.Scope != "" {
		scopes = strings.Fields(tok.Scope)
	} else if len(opts.Scopes) > 0 {
		scopes = opts.Scopes
	}

	weight := opts.Weight
	if weight <= 0 {
		weight = 1
	}

	return &Account{
		ID:              fmt.Sprintf("%s-%s", p, strings.ReplaceAll(uuid.New().String(), "-", "")[:12]),
		Provider:        p,
		Email:           email,
		Label:           strings.TrimSpace(opts.Label),
		AccessToken:     tok.AccessToken,
		RefreshToken:    tok.RefreshToken,
		IDToken:         tok.IDToken,
		ExpiresAt:       expiresAt,
		Scopes:          scopes,
		ProxyURL:        strings.TrimSpace(opts.ProxyURL),
		Priority:        opts.Priority,
		Weight:          weight,
		Enabled:         true,
		Status:          StatusActive,
		LastRefreshedAt: now,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
}

func (fm *FlowManager) fetchUserEmailBestEffort(
	ctx context.Context,
	p ProviderType,
	pcfg ProviderOAuthConfig,
	accessToken string,
	proxyURL string,
) string {
	if err := validateHTTPURL(pcfg.UserInfoURL); err != nil {
		return ""
	}
	client, err := fm.httpClientForProxy(proxyURL)
	if err != nil {
		return ""
	}
	infoCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(infoCtx, http.MethodGet, pcfg.UserInfoURL, nil)
	if err != nil {
		return ""
	}
	if p == ProviderCopilot {
		req.Header.Set("Authorization", "token "+accessToken)
		req.Header.Set("User-Agent", copilotUserAgent)
	} else {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return ""
	}
	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxErrorBodyBytes)
	if err != nil {
		return ""
	}
	var profile struct {
		Email string `json:"email"`
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(body, &profile); err != nil {
		return ""
	}
	return firstNonEmpty(profile.Email, profile.Login, profile.Name)
}

func (fm *FlowManager) httpClientForProxy(proxyURL string) (*http.Client, error) {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" {
		return fm.defaultClient, nil
	}
	if err := validateProxyURL(trimmed); err != nil {
		return nil, fmt.Errorf("oauthpool: invalid proxy URL: %w", err)
	}

	fm.mu.Lock()
	if existing, ok := fm.proxyClients[trimmed]; ok {
		fm.mu.Unlock()
		return existing, nil
	}
	fm.mu.Unlock()

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: parse proxy URL: %w", err)
	}
	tr := provider.NewTransport(60 * time.Second)
	tr.Proxy = http.ProxyURL(parsed)
	client := &http.Client{
		Transport:     tr,
		CheckRedirect: provider.RejectCrossOriginRedirects,
	}

	fm.mu.Lock()
	if existing, ok := fm.proxyClients[trimmed]; ok {
		fm.mu.Unlock()
		client.CloseIdleConnections()
		return existing, nil
	}
	fm.proxyClients[trimmed] = client
	fm.mu.Unlock()
	return client, nil
}

func (fm *FlowManager) sweepExpiredLocked(now time.Time) {
	for id, st := range fm.pkceSessions {
		if now.After(st.session.ExpiresAt) {
			delete(fm.pkceSessions, id)
			st.finish(nil, ErrSessionExpired)
		}
	}
	for id, ds := range fm.deviceSessions {
		if now.After(ds.session.ExpiresAt) {
			delete(fm.deviceSessions, id)
		}
	}
}

func buildAuthorizeURL(
	pcfg ProviderOAuthConfig,
	redirectURI string,
	scopes []string,
	state string,
	codeChallenge string,
) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(pcfg.AuthorizeURL))
	if err != nil {
		return "", fmt.Errorf("oauthpool: invalid authorize_url: %w", err)
	}
	q := parsed.Query()
	q.Set("response_type", "code")
	if pcfg.ClientID != "" {
		q.Set("client_id", pcfg.ClientID)
	}
	q.Set("redirect_uri", redirectURI)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	for k, v := range pcfg.ExtraAuthParams {
		if _, exists := q[k]; !exists {
			q.Set(k, v)
		}
	}
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

// parseCodeAndState extracts (code, state) from either a raw code, "code#state",
// or a full OAuth callback URL pasted by the user.
func parseCodeAndState(codeOrURL string, explicitState string) (string, string, error) {
	raw := strings.TrimSpace(codeOrURL)
	expState := strings.TrimSpace(explicitState)
	if raw == "" {
		return "", expState, nil
	}

	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") || strings.Contains(raw, "?code=") || strings.Contains(raw, "&code=") {
		parseTarget := raw
		if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
			parseTarget = "http://localhost/callback?" + strings.TrimPrefix(raw, "?")
		}
		u, err := url.Parse(parseTarget)
		if err != nil {
			return "", "", fmt.Errorf("oauthpool: parse callback URL: %w", err)
		}
		q := u.Query()
		if errCode := strings.TrimSpace(q.Get("error")); errCode != "" {
			return "", "", &OAuthError{
				Code:        errCode,
				Description: strings.TrimSpace(q.Get("error_description")),
			}
		}
		code := strings.TrimSpace(q.Get("code"))
		urlState := strings.TrimSpace(q.Get("state"))
		if urlState == "" && strings.TrimSpace(u.Fragment) != "" {
			urlState = strings.TrimSpace(u.Fragment)
		}
		if expState != "" && urlState != "" && subtle.ConstantTimeCompare([]byte(expState), []byte(urlState)) != 1 {
			return "", "", ErrInvalidState
		}
		return code, firstNonEmpty(urlState, expState), nil
	}

	if codePart, hashState, found := strings.Cut(raw, "#"); found {
		code := strings.TrimSpace(codePart)
		hashState = strings.TrimSpace(hashState)
		if expState != "" && hashState != "" && subtle.ConstantTimeCompare([]byte(expState), []byte(hashState)) != 1 {
			return "", "", ErrInvalidState
		}
		return code, firstNonEmpty(hashState, expState), nil
	}

	return raw, expState, nil
}

// ExtractEmailFromJWT decodes the payload segment of an OIDC ID token to extract
// a display email or username without relying on external JWT libraries.
// It is used purely for non-security display labeling.
func ExtractEmailFromJWT(jwtToken string) string {
	parts := strings.Split(strings.TrimSpace(jwtToken), ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
		Upn               string `json:"upn"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return firstNonEmpty(claims.Email, claims.PreferredUsername, claims.Upn)
}

func parseOAuthErrorResponse(statusCode int, body []byte) *OAuthError {
	var parsed struct {
		Error            any    `json:"error"`
		ErrorDescription string `json:"error_description"`
		Message          string `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		code := ""
		desc := firstNonEmpty(parsed.ErrorDescription, parsed.Message)
		switch v := parsed.Error.(type) {
		case string:
			code = v
		case map[string]any:
			if c, ok := v["type"].(string); ok {
				code = c
			} else if c, ok := v["code"].(string); ok {
				code = c
			}
			if m, ok := v["message"].(string); ok && desc == "" {
				desc = m
			}
		}
		if code != "" || desc != "" {
			return &OAuthError{
				StatusCode:  statusCode,
				Code:        strings.TrimSpace(code),
				Description: truncateMessage(desc, 256),
			}
		}
	}
	return &OAuthError{
		StatusCode:  statusCode,
		Description: truncateMessage(string(body), 256),
	}
}

func applyExtraHeaders(req *http.Request, headers map[string]string) {
	for k, v := range headers {
		cleanKey := strings.TrimSpace(k)
		cleanVal := strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(v))
		if cleanKey != "" && cleanVal != "" {
			req.Header.Set(cleanKey, cleanVal)
		}
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func truncateMessage(s string, maxLen int) string {
	clean := strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(s))
	if len(clean) > maxLen {
		return clean[:maxLen] + "..."
	}
	return clean
}
