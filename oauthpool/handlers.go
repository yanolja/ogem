package oauthpool

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/provider"
)

const maxManagementRequestBytes int64 = 1 << 20 // 1 MiB

// Handler exposes management HTTP endpoints for inspecting and operating an
// OAuth Pool. Callers (e.g., server control-plane wiring) wrap these handlers
// with RBAC / MasterGuard authentication middleware.
type Handler struct {
	pool   *Pool
	logger *zap.SugaredLogger
}

// NewHandler creates a management HTTP Handler backed by pool (pool may be nil
// or disabled; read endpoints safely report enabled=false).
func NewHandler(pool *Pool, logger *zap.SugaredLogger) *Handler {
	return &Handler{
		pool:   pool,
		logger: logger,
	}
}

var _ http.Handler = (*Handler)(nil)

// StartLoginRequest is the JSON request body for HandleStartLogin.
type StartLoginRequest struct {
	Provider      ProviderType `json:"provider"`
	Flow          string       `json:"flow,omitempty"` // "pkce" | "device" (defaults by provider)
	Label         string       `json:"label,omitempty"`
	ProxyURL      string       `json:"proxy_url,omitempty"`
	Priority      int          `json:"priority,omitempty"`
	Weight        int          `json:"weight,omitempty"`
	RedirectURI   string       `json:"redirect_uri,omitempty"`
	StartLoopback bool         `json:"start_loopback,omitempty"`
	CallbackPort  int          `json:"callback_port,omitempty"`
	Scopes        []string     `json:"scopes,omitempty"`
}

// CompleteLoginRequest is the JSON request body for HandleCompleteLogin.
type CompleteLoginRequest struct {
	SessionID string `json:"session_id"`
	Flow      string `json:"flow,omitempty"` // "pkce" | "device" (auto-detected if omitted)
	Code      string `json:"code,omitempty"` // raw code, "code#state", or pasted callback URL
	State     string `json:"state,omitempty"`
}

// ToggleAccountRequest is the JSON request body for HandleToggleAccount.
type ToggleAccountRequest struct {
	ID       string  `json:"id,omitempty"`
	Enabled  *bool   `json:"enabled,omitempty"`
	Priority *int    `json:"priority,omitempty"`
	Weight   *int    `json:"weight,omitempty"`
	Label    *string `json:"label,omitempty"`
	ProxyURL *string `json:"proxy_url,omitempty"`
}

type accountIDBody struct {
	ID string `json:"id,omitempty"`
}

type apiErrorEnvelope struct {
	Error apiErrorDetail `json:"error"`
}

type apiErrorDetail struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// RegisterRoutes registers all management routes under prefix on mux,
// wrapping each handler with wrap when non-nil (e.g., MasterGuard RBAC).
func (h *Handler) RegisterRoutes(mux *http.ServeMux, prefix string, wrap func(http.HandlerFunc) http.HandlerFunc) {
	if mux == nil {
		return
	}
	base := strings.TrimRight(strings.TrimSpace(prefix), "/")
	apply := func(fn http.HandlerFunc) http.HandlerFunc {
		if wrap != nil {
			return wrap(fn)
		}
		return fn
	}

	mux.HandleFunc(base+"/status", apply(h.HandleStatus))
	mux.HandleFunc(base+"/login/start", apply(h.HandleStartLogin))
	mux.HandleFunc(base+"/login/complete", apply(h.HandleCompleteLogin))
	mux.HandleFunc(base+"/accounts/import", apply(h.HandleAddToken))
	mux.HandleFunc(base+"/accounts", apply(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			h.HandleListAccounts(w, r)
		case http.MethodPost:
			h.HandleAddToken(w, r)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		}
	}))
	mux.HandleFunc(base+"/accounts/", apply(h.routeAccountSubpath))
}

// ServeHTTP implements http.Handler for stripped-prefix mounting (e.g. /status,
// /accounts, /accounts/{id}, /accounts/{id}/refresh, /login/start, /login/complete).
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := "/" + strings.Trim(r.URL.Path, "/")
	switch {
	case path == "/status":
		h.HandleStatus(w, r)
	case path == "/login/start":
		h.HandleStartLogin(w, r)
	case path == "/login/complete":
		h.HandleCompleteLogin(w, r)
	case path == "/accounts/import":
		h.HandleAddToken(w, r)
	case path == "/accounts":
		switch r.Method {
		case http.MethodGet:
			h.HandleListAccounts(w, r)
		case http.MethodPost:
			h.HandleAddToken(w, r)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		}
	case strings.HasPrefix(path, "/accounts/"):
		h.routeAccountSubpath(w, r)
	default:
		writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Endpoint not found")
	}
}

func (h *Handler) routeAccountSubpath(w http.ResponseWriter, r *http.Request) {
	id, action := parseAccountPath(r.URL.Path)
	if id == "" {
		writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Account ID is required")
		return
	}
	if action == "refresh" {
		h.HandleRefreshAccount(w, r)
		return
	}
	if action != "" {
		writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Endpoint not found")
		return
	}
	switch r.Method {
	case http.MethodPatch:
		h.HandleToggleAccount(w, r)
	case http.MethodDelete:
		h.HandleDeleteAccount(w, r)
	default:
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

// HandleStatus implements GET returning enabled flag, selection strategy,
// provider counts, and account health summary.
func (h *Handler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.pool == nil {
		disabled := (&Pool{}).Status()
		h.writeJSON(w, http.StatusOK, disabled)
		return
	}
	h.writeJSON(w, http.StatusOK, h.pool.Status())
}

// HandleListAccounts implements GET returning secret-free []PublicAccount entries.
// Supports optional ?provider=claude|codex|copilot|gemini filtering.
func (h *Handler) HandleListAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.pool == nil || !h.pool.Enabled() {
		h.writeJSON(w, http.StatusOK, map[string]any{
			"enabled":  false,
			"accounts": []PublicAccount{},
			"total":    0,
		})
		return
	}

	var filter []ProviderType
	if rawProv := strings.TrimSpace(r.URL.Query().Get("provider")); rawProv != "" {
		prov, err := ParseProviderType(rawProv)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_provider", err.Error())
			return
		}
		filter = append(filter, prov)
	}

	accounts := h.pool.ListAccounts(filter...)
	h.writeJSON(w, http.StatusOK, map[string]any{
		"enabled":  true,
		"accounts": accounts,
		"total":    len(accounts),
	})
}

// HandleStartLogin implements POST initiating a PKCE S256 or Device Code OAuth
// login flow and returning the authorize URL or device user code.
func (h *Handler) HandleStartLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !h.requireEnabled(w) {
		return
	}

	var req StartLoginRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error())
		return
	}

	prov, err := ParseProviderType(string(req.Provider))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_provider", err.Error())
		return
	}

	flow := strings.ToLower(strings.TrimSpace(req.Flow))
	if flow == "" {
		if prov == ProviderCopilot {
			flow = FlowTypeDevice
		} else {
			flow = FlowTypePKCE
		}
	}

	opts := AuthStartOptions{
		Label:         req.Label,
		ProxyURL:      req.ProxyURL,
		Priority:      req.Priority,
		Weight:        req.Weight,
		RedirectURI:   req.RedirectURI,
		StartLoopback: req.StartLoopback,
		CallbackPort:  req.CallbackPort,
		Scopes:        req.Scopes,
	}

	switch flow {
	case FlowTypePKCE:
		sess, err := h.pool.StartLogin(r.Context(), prov, opts)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "login_start_failed", err.Error())
			return
		}
		h.writeJSON(w, http.StatusOK, sess)

	case FlowTypeDevice:
		sess, err := h.pool.StartDeviceLogin(r.Context(), prov, opts)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "device_login_start_failed", err.Error())
			return
		}
		h.writeJSON(w, http.StatusOK, sess)

	default:
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_flow", "flow must be 'pkce' or 'device'")
	}
}

// HandleCompleteLogin implements POST completing a PKCE callback code/URL or
// polling a Device Code session once. Returns only a secret-free PublicAccount.
func (h *Handler) HandleCompleteLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !h.requireEnabled(w) {
		return
	}

	var req CompleteLoginRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error())
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_session_id", "session_id is required")
		return
	}

	flow := strings.ToLower(strings.TrimSpace(req.Flow))
	if flow == "" {
		detected, ok := h.pool.Flows().HasSession(sessionID)
		if !ok {
			writeAPIError(w, http.StatusNotFound, "invalid_request_error", "session_not_found", ErrSessionNotFound.Error())
			return
		}
		flow = detected
	}

	switch flow {
	case FlowTypePKCE:
		pub, err := h.pool.CompleteLogin(r.Context(), sessionID, req.Code, req.State)
		if err != nil {
			h.writeLoginCompletionError(w, sessionID, err)
			return
		}
		h.writeJSON(w, http.StatusOK, map[string]any{
			"status":  "completed",
			"account": pub,
		})

	case FlowTypeDevice:
		pub, err := h.pool.PollDeviceLogin(r.Context(), sessionID)
		if err != nil {
			h.writeLoginCompletionError(w, sessionID, err)
			return
		}
		h.writeJSON(w, http.StatusOK, map[string]any{
			"status":  "completed",
			"account": pub,
		})

	default:
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_flow", "flow must be 'pkce' or 'device'")
	}
}

func (h *Handler) writeLoginCompletionError(w http.ResponseWriter, sessionID string, err error) {
	switch {
	case errors.Is(err, ErrAuthorizationPending):
		h.writeJSON(w, http.StatusAccepted, map[string]any{
			"status":   "authorization_pending",
			"interval": h.pool.Flows().DeviceSessionInterval(sessionID),
		})
	case errors.Is(err, ErrSlowDown):
		h.writeJSON(w, http.StatusAccepted, map[string]any{
			"status":   "slow_down",
			"interval": h.pool.Flows().DeviceSessionInterval(sessionID),
		})
	case errors.Is(err, ErrSessionNotFound):
		writeAPIError(w, http.StatusNotFound, "invalid_request_error", "session_not_found", err.Error())
	case errors.Is(err, ErrSessionExpired):
		writeAPIError(w, http.StatusGone, "invalid_request_error", "session_expired", err.Error())
	case errors.Is(err, ErrInvalidState):
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_state", err.Error())
	case errors.Is(err, ErrAccessDenied):
		writeAPIError(w, http.StatusForbidden, "permission_error", "access_denied", err.Error())
	default:
		writeAPIError(w, http.StatusBadGateway, "upstream_error", "login_complete_failed", err.Error())
	}
}

// HandleAddToken implements POST importing pre-existing OAuth tokens (e.g., CLI
// credential migration). Returns only a secret-free PublicAccount.
func (h *Handler) HandleAddToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !h.requireEnabled(w) {
		return
	}

	var req ImportAccountRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error())
		return
	}
	if req.ID != "" {
		if err := provider.ValidatePathSegmentID(req.ID, "account_id"); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account_id", err.Error())
			return
		}
	}

	pub, err := h.pool.ImportAccount(req)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "import_failed", err.Error())
		return
	}
	h.writeJSON(w, http.StatusCreated, map[string]any{
		"account": pub,
	})
}

// HandleRefreshAccount implements POST forcing an immediate deduplicated token
// refresh for the specified account. Returns only a secret-free PublicAccount.
func (h *Handler) HandleRefreshAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !h.requireEnabled(w) {
		return
	}

	var body accountIDBody
	if r.Body != nil {
		_ = decodeOptionalJSONBody(w, r, &body)
	}
	accountID := extractAccountID(r, body.ID)
	if err := provider.ValidatePathSegmentID(accountID, "account_id"); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account_id", err.Error())
		return
	}

	if _, err := h.pool.RefreshAccount(r.Context(), accountID); err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			writeAPIError(w, http.StatusNotFound, "invalid_request_error", "account_not_found", err.Error())
			return
		}
		writeAPIError(w, http.StatusBadGateway, "upstream_error", "refresh_failed", err.Error())
		return
	}

	pub, err := h.pool.GetPublicAccount(accountID)
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "invalid_request_error", "account_not_found", err.Error())
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"account": pub,
	})
}

// HandleToggleAccount implements PATCH enabling/disabling an account or updating
// its priority, weight, label, or proxy_url.
func (h *Handler) HandleToggleAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !h.requireEnabled(w) {
		return
	}

	var req ToggleAccountRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error())
		return
	}
	accountID := extractAccountID(r, req.ID)
	if err := provider.ValidatePathSegmentID(accountID, "account_id"); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account_id", err.Error())
		return
	}

	pub, err := h.pool.UpdateAccount(accountID, AccountPatch{
		Enabled:  req.Enabled,
		Priority: req.Priority,
		Weight:   req.Weight,
		Label:    req.Label,
		ProxyURL: req.ProxyURL,
	})
	if err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			writeAPIError(w, http.StatusNotFound, "invalid_request_error", "account_not_found", err.Error())
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "update_failed", err.Error())
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"account": pub,
	})
}

// HandleDeleteAccount implements DELETE removing an account from the pool and
// encrypted disk store.
func (h *Handler) HandleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !h.requireEnabled(w) {
		return
	}

	var body accountIDBody
	if r.Body != nil {
		_ = decodeOptionalJSONBody(w, r, &body)
	}
	accountID := extractAccountID(r, body.ID)
	if err := provider.ValidatePathSegmentID(accountID, "account_id"); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account_id", err.Error())
		return
	}

	if err := h.pool.DeleteAccount(accountID); err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			writeAPIError(w, http.StatusNotFound, "invalid_request_error", "account_not_found", err.Error())
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "server_error", "delete_failed", err.Error())
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      accountID,
	})
}

func (h *Handler) requireEnabled(w http.ResponseWriter) bool {
	if h.pool == nil || !h.pool.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "invalid_request_error", "oauthpool_disabled", "OAuth pool is disabled")
		return false
	}
	return true
}

func (h *Handler) writeJSON(w http.ResponseWriter, statusCode int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(payload); err != nil && h.logger != nil {
		h.logger.Errorw("Failed to encode oauthpool HTTP response", "error", err)
	}
}

func writeAPIError(w http.ResponseWriter, statusCode int, errType string, code string, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(apiErrorEnvelope{
		Error: apiErrorDetail{
			Type:    errType,
			Code:    code,
			Message: msg,
		},
	})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out any) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	limited := http.MaxBytesReader(w, r.Body, maxManagementRequestBytes)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(out); err != nil {
		return err
	}
	return nil
}

func decodeOptionalJSONBody(w http.ResponseWriter, r *http.Request, out any) error {
	if r.Body == nil {
		return nil
	}
	limited := http.MaxBytesReader(w, r.Body, maxManagementRequestBytes)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func extractAccountID(r *http.Request, bodyID string) string {
	if id := strings.TrimSpace(r.PathValue("id")); id != "" {
		return id
	}
	if id, _ := parseAccountPath(r.URL.Path); id != "" {
		return id
	}
	if id := strings.TrimSpace(r.URL.Query().Get("id")); id != "" {
		return id
	}
	return strings.TrimSpace(bodyID)
}

func parseAccountPath(rawPath string) (accountID string, action string) {
	trimmed := strings.Trim(rawPath, "/")
	parts := strings.Split(trimmed, "/")
	for i := 0; i < len(parts); i++ {
		if parts[i] == "accounts" && i+1 < len(parts) {
			candidate := strings.TrimSpace(parts[i+1])
			if candidate == "" || candidate == "import" {
				return "", ""
			}
			if i+2 < len(parts) {
				return candidate, strings.TrimSpace(parts[i+2])
			}
			return candidate, ""
		}
	}
	return "", ""
}
