package enterpriseapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/yanolja/ogem/openai"
)

const (
	defaultMaxJSONBodyBytes = 16 << 20 // 16 MiB
	defaultMaxHTTPRespBytes = 64 << 20 // 64 MiB
)

// EmbedFunc computes dense vector embeddings for a batch of text inputs using the
// specified model.
type EmbedFunc func(ctx context.Context, model string, texts []string) ([][]float64, error)

// ChatFunc executes a canonical chat completion request against the gateway.
type ChatFunc func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)

// TenantInfo identifies the authenticated caller scope extracted from an HTTP request.
type TenantInfo struct {
	TenantID string `json:"tenant_id,omitempty"`
	OrgID    string `json:"org_id,omitempty"`
	TeamID   string `json:"team_id,omitempty"`
	UserID   string `json:"user_id,omitempty"`
	KeyID    string `json:"key_id,omitempty"`
}

// TenantExtractor resolves tenant/org/team/user/key identity from an inbound request.
type TenantExtractor func(r *http.Request) TenantInfo

// SpendEvent describes billable usage emitted by specialized enterprise APIs.
type SpendEvent struct {
	Provider     string            `json:"provider"`
	Model        string            `json:"model"`
	Operation    string            `json:"operation"`
	InputTokens  int               `json:"input_tokens,omitempty"`
	OutputTokens int               `json:"output_tokens,omitempty"`
	CostUSD      float64           `json:"cost_usd"`
	Tenant       TenantInfo        `json:"tenant"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// SpendHook receives spend events for billing, budget enforcement, and telemetry.
type SpendHook func(ctx context.Context, ev SpendEvent)

// FileReader reads an uploaded file by ID from the gateway's file storage.
type FileReader func(fileID string) (filename string, data []byte, err error)

var errJSONBodyTooLarge = errors.New("request body exceeds maximum allowed size")

func extractTenant(fn TenantExtractor, r *http.Request) TenantInfo {
	if fn == nil || r == nil {
		return TenantInfo{}
	}
	return fn(r)
}

func tenantCanAccess(recordTenantID, recordOrgID string, caller TenantInfo) bool {
	if caller.TenantID != "" {
		return recordTenantID == caller.TenantID
	}
	if caller.OrgID != "" && recordOrgID != "" {
		return recordOrgID == caller.OrgID
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "encode_failed", "Failed to encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeAPIError(w http.ResponseWriter, status int, errType, code, message string) {
	var buf bytes.Buffer
	payload := map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
		},
	}
	_ = json.NewEncoder(&buf).Encode(payload)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func decodeJSONBody(r *http.Request, dst any, maxBytes int64) error {
	if r == nil || r.Body == nil {
		return fmt.Errorf("request body is required")
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxJSONBodyBytes
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return errJSONBodyTooLarge
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("request body is empty")
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("invalid JSON payload: %w", err)
	}
	return nil
}

func readBoundedRespBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxHTTPRespBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds maximum allowed size")
	}
	return data, nil
}

func newTextMessage(role, text string) openai.Message {
	t := text
	return openai.Message{
		Role:    role,
		Content: &openai.MessageContent{String: &t},
	}
}

func extractChatMessageText(resp *openai.ChatCompletionResponse) string {
	if resp == nil || len(resp.Choices) == 0 {
		return ""
	}
	content := resp.Choices[0].Message.Content
	if content == nil {
		return ""
	}
	if content.String != nil {
		return *content.String
	}
	var b strings.Builder
	for _, p := range content.Parts {
		if txt := p.GetText(); txt != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(txt)
		}
	}
	return b.String()
}

func generateRandomID(prefix string) string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return prefix + "_fallback"
	}
	return prefix + "_" + hex.EncodeToString(raw[:])
}

func parseLimitQuery(r *http.Request, defaultLimit, maxLimit int) int {
	if r == nil {
		return defaultLimit
	}
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return defaultLimit
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return defaultLimit
	}
	if n > maxLimit {
		return maxLimit
	}
	return n
}

func emitSpend(ctx context.Context, hook SpendHook, ev SpendEvent) {
	if hook != nil {
		hook(ctx, ev)
	}
}
