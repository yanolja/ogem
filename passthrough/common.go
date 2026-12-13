package passthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yanolja/ogem/cost"
)

const (
	defaultPassthroughTimeout  = 120 * time.Second
	defaultMaxRequestBodyBytes = 32 << 20 // 32 MiB
	defaultMaxResponseBytes    = 64 << 20 // 64 MiB
	streamReadBufferBytes      = 16 << 10 // 16 KiB
)

// UsageEvent describes token usage, cost, and request metadata captured from a
// native cloud SDK passthrough request.
type UsageEvent struct {
	Provider            string        `json:"provider"`
	Model               string        `json:"model"`
	Action              string        `json:"action"`
	InputTokens         int           `json:"input_tokens"`
	OutputTokens        int           `json:"output_tokens"`
	CachedInputTokens   int           `json:"cached_input_tokens,omitempty"`
	CacheCreationTokens int           `json:"cache_creation_tokens,omitempty"`
	ReasoningTokens     int           `json:"reasoning_tokens,omitempty"`
	CostUSD             float64       `json:"cost_usd"`
	StatusCode          int           `json:"status_code"`
	Streaming           bool          `json:"streaming"`
	Latency             time.Duration `json:"latency"`
	RequestPath         string        `json:"request_path"`
}

// UsageCallback is invoked after a passthrough request completes with extracted
// token counts and USD cost.
type UsageCallback func(ctx context.Context, ev UsageEvent)

var inboundStripAuthHeaders = map[string]struct{}{
	"Authorization":        {},
	"X-Api-Key":            {},
	"X-Litellm-Api-Key":    {},
	"Api-Key":              {},
	"Cookie":               {},
	"X-Goog-Api-Key":       {},
	"X-Amz-Security-Token": {},
	"X-Amz-Date":           {},
	"X-Amz-Content-Sha256": {},
	"X-Amz-Credential":     {},
}

var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailers":            {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

func connectionListedHeaders(h http.Header) map[string]struct{} {
	var listed map[string]struct{}
	for _, v := range h.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if name := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(tok)); name != "" {
				if listed == nil {
					listed = make(map[string]struct{})
				}
				listed[name] = struct{}{}
			}
		}
	}
	return listed
}

func copyForwardRequestHeaders(dst, src http.Header) {
	connHeaders := connectionListedHeaders(src)
	for k, vals := range src {
		ck := textproto.CanonicalMIMEHeaderKey(k)
		if _, skip := hopByHopHeaders[ck]; skip {
			continue
		}
		if _, skip := connHeaders[ck]; skip {
			continue
		}
		if _, skip := inboundStripAuthHeaders[ck]; skip {
			continue
		}
		if ck == "Host" || ck == "Content-Length" || ck == "Accept-Encoding" {
			continue
		}
		for _, v := range vals {
			dst.Add(ck, v)
		}
	}
}

func copyForwardResponseHeaders(dst, src http.Header, streaming bool) {
	connHeaders := connectionListedHeaders(src)
	for k, vals := range src {
		ck := textproto.CanonicalMIMEHeaderKey(k)
		if _, skip := hopByHopHeaders[ck]; skip {
			continue
		}
		if _, skip := connHeaders[ck]; skip {
			continue
		}
		if streaming && ck == "Content-Length" {
			continue
		}
		for _, v := range vals {
			dst.Add(ck, v)
		}
	}
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxRequestBodyBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errBodyTooLarge
	}
	return data, nil
}

var errBodyTooLarge = errors.New("request body exceeds maximum allowed size")

func formatCostUSD(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return "0.000000"
	}
	rounded := cost.RoundUSD(v)
	if rounded < 1e-6 {
		return strconv.FormatFloat(rounded, 'f', -1, 64)
	}
	return fmt.Sprintf("%.6f", rounded)
}

func writeJSONError(w http.ResponseWriter, status int, errType, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload := map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
		},
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err == nil {
		_, _ = w.Write(buf.Bytes())
	}
}

func isValidPathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, "\r\n?#\\") {
		return false
	}
	return true
}

func isValidIdentifier(val string) bool {
	if !isValidPathSegment(val) {
		return false
	}
	for _, r := range val {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func joinBaseURLPath(base *url.URL, subPath, rawSubPath, rawQuery string) *url.URL {
	u := *base
	basePath := strings.TrimRight(base.Path, "/")
	u.Path = basePath + subPath
	if rawSubPath != "" {
		baseEscaped := strings.TrimRight(base.EscapedPath(), "/")
		u.RawPath = baseEscaped + rawSubPath
	} else {
		u.RawPath = ""
	}
	if rawQuery != "" {
		if u.RawQuery != "" {
			u.RawQuery = u.RawQuery + "&" + rawQuery
		} else {
			u.RawQuery = rawQuery
		}
	}
	return &u
}
