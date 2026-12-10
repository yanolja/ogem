package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/protocol"
)

const (
	defaultPassthroughTimeout       = 120 * time.Second
	maxPassthroughCostInspectBytes  = 256 << 10 // 256 KiB cap for small JSON usage/cost inspection
	maxPassthroughErrorSnippetBytes = 4 << 10   // 4 KiB cap for upstream error snippets fed to alerting
)

var defaultPassthroughMethods = []string{
	http.MethodGet,
	http.MethodPost,
	http.MethodPut,
	http.MethodPatch,
	http.MethodDelete,
}

// passthroughStripInboundAuthHeaders are canonicalized caller credential headers
// stripped before forwarding to any pass-through upstream so caller keys never leak.
var passthroughStripInboundAuthHeaders = map[string]struct{}{
	"Authorization":     {},
	"X-Api-Key":         {},
	"X-Litellm-Api-Key": {},
	"Api-Key":           {},
	"Cookie":            {},
}

// passthroughHopByHopHeaders are RFC 9110 hop-by-hop headers stripped on both
// upstream request forwarding and downstream response streaming.
var passthroughHopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailers":            {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

type compiledPassthroughRoute struct {
	name                 string
	description          string
	pathPrefix           string
	targetURL            *url.URL
	stripPrefix          bool
	apiKey               string
	apiKeyHeader         string
	apiKeyPrefix         string
	extraHeaders         map[string]string
	allowedMethods       map[string]struct{}
	retryOnDisconnect    bool
	timeout              time.Duration
	allowPrivateNetworks bool
	costPerRequest       float64
	publicInNextHub      bool
	httpClient           *http.Client
	transport            *http.Transport
}

// passthroughRouter compiles and matches config-defined generic HTTP pass-through routes
// using longest-prefix matching with SSRF-hardened transports.
type passthroughRouter struct {
	routes []*compiledPassthroughRoute
}

func normalizePassthroughPrefix(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("passthrough route path_prefix is required")
	}
	if strings.ContainsAny(trimmed, "\r\n?#") {
		return "", fmt.Errorf("passthrough route path_prefix %q contains invalid characters", raw)
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("passthrough route path_prefix %q must start with '/'", raw)
	}
	if len(trimmed) > 1 {
		trimmed = strings.TrimRight(trimmed, "/")
	}
	return trimmed, nil
}

func passthroughSameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	schemeA := strings.ToLower(a.Scheme)
	schemeB := strings.ToLower(b.Scheme)
	if schemeA == "" || schemeA != schemeB {
		return false
	}
	hostA := strings.ToLower(a.Hostname())
	hostB := strings.ToLower(b.Hostname())
	if hostA == "" || hostA != hostB {
		return false
	}
	portOf := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		switch strings.ToLower(u.Scheme) {
		case "http":
			return "80"
		case "https":
			return "443"
		default:
			return ""
		}
	}
	pA, pB := portOf(a), portOf(b)
	return pA != "" && pA == pB
}

func newPassthroughRouter(configs []config.PassthroughRouteConfig) (*passthroughRouter, error) {
	if len(configs) == 0 {
		return nil, nil
	}

	compiled := make([]*compiledPassthroughRoute, 0, len(configs))
	seenPrefixes := make(map[string]struct{}, len(configs))

	cleanup := func() {
		for _, r := range compiled {
			if r.transport != nil {
				r.transport.CloseIdleConnections()
			}
		}
	}

	for i, cfg := range configs {
		prefix, err := normalizePassthroughPrefix(cfg.PathPrefix)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("passthrough_routes[%d]: %w", i, err)
		}
		if _, dup := seenPrefixes[prefix]; dup {
			cleanup()
			return nil, fmt.Errorf("passthrough_routes[%d]: duplicate path_prefix %q", i, prefix)
		}
		seenPrefixes[prefix] = struct{}{}

		targetURL, err := guardrails.ValidateWebhookURL(cfg.TargetURL, cfg.AllowPrivateNetworks)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("passthrough_routes[%d] (%s): invalid target_url: %w", i, prefix, err)
		}

		timeout := defaultPassthroughTimeout
		if strings.TrimSpace(cfg.Timeout) != "" {
			parsedTimeout, err := time.ParseDuration(strings.TrimSpace(cfg.Timeout))
			if err != nil || parsedTimeout <= 0 {
				cleanup()
				return nil, fmt.Errorf("passthrough_routes[%d] (%s): invalid timeout %q", i, prefix, cfg.Timeout)
			}
			timeout = parsedTimeout
		}

		if math.IsNaN(cfg.CostPerRequest) || math.IsInf(cfg.CostPerRequest, 0) || cfg.CostPerRequest < 0 {
			cleanup()
			return nil, fmt.Errorf("passthrough_routes[%d] (%s): cost_per_request must be a finite non-negative number", i, prefix)
		}

		apiKey := strings.TrimSpace(cfg.APIKey)
		if apiKey == "" && strings.TrimSpace(cfg.APIKeyEnv) != "" {
			apiKey = strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.APIKeyEnv)))
		}
		apiKeyHeader := strings.TrimSpace(cfg.APIKeyHeader)
		if apiKeyHeader == "" {
			apiKeyHeader = "Authorization"
		}
		apiKeyPrefix := cfg.APIKeyPrefix
		if apiKeyPrefix == "" && strings.EqualFold(apiKeyHeader, "Authorization") {
			apiKeyPrefix = "Bearer "
		}
		if strings.ContainsAny(apiKeyHeader, "\r\n") || strings.ContainsAny(apiKeyPrefix, "\r\n") || strings.ContainsAny(apiKey, "\r\n") {
			cleanup()
			return nil, fmt.Errorf("passthrough_routes[%d] (%s): API key header/prefix/value contains invalid control characters", i, prefix)
		}

		extraHeaders := make(map[string]string, len(cfg.ExtraHeaders))
		for k, v := range cfg.ExtraHeaders {
			key := strings.TrimSpace(k)
			if key == "" {
				continue
			}
			if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
				cleanup()
				return nil, fmt.Errorf("passthrough_routes[%d] (%s): extra header %q contains invalid control characters", i, prefix, k)
			}
			extraHeaders[key] = v
		}

		allowedMethods := make(map[string]struct{})
		rawMethods := cfg.AllowedMethods
		if len(rawMethods) == 0 {
			rawMethods = defaultPassthroughMethods
		}
		for _, m := range rawMethods {
			upper := strings.ToUpper(strings.TrimSpace(m))
			if upper != "" {
				allowedMethods[upper] = struct{}{}
			}
		}
		if len(allowedMethods) == 0 {
			for _, m := range defaultPassthroughMethods {
				allowedMethods[m] = struct{}{}
			}
		}

		retryOnDisconnect := true
		if cfg.RetryOnDisconnect != nil {
			retryOnDisconnect = *cfg.RetryOnDisconnect
		}

		name := strings.TrimSpace(cfg.Name)
		if name == "" {
			name = "passthrough:" + strings.TrimPrefix(prefix, "/")
		}

		transport := guardrails.SafeTransport(cfg.AllowPrivateNetworks)
		transport.ResponseHeaderTimeout = timeout
		if cfg.AllowPrivateNetworks {
			transport.Proxy = http.ProxyFromEnvironment
		} else {
			transport.Proxy = nil
		}

		allowPrivate := cfg.AllowPrivateNetworks
		client := &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > guardrails.DefaultMaxRedirects {
					return fmt.Errorf("%w: too many redirects", guardrails.ErrBlockedURL)
				}
				if _, err := guardrails.ValidateWebhookURL(req.URL.String(), allowPrivate); err != nil {
					return err
				}
				if len(via) == 0 || !passthroughSameOrigin(via[0].URL, req.URL) {
					return fmt.Errorf("%w: cross-origin redirect is not permitted", guardrails.ErrBlockedURL)
				}
				return nil
			},
		}

		compiled = append(compiled, &compiledPassthroughRoute{
			name:                 name,
			description:          strings.TrimSpace(cfg.Description),
			pathPrefix:           prefix,
			targetURL:            targetURL,
			stripPrefix:          cfg.StripPrefix,
			apiKey:               apiKey,
			apiKeyHeader:         apiKeyHeader,
			apiKeyPrefix:         apiKeyPrefix,
			extraHeaders:         extraHeaders,
			allowedMethods:       allowedMethods,
			retryOnDisconnect:    retryOnDisconnect,
			timeout:              timeout,
			allowPrivateNetworks: cfg.AllowPrivateNetworks,
			costPerRequest:       cfg.CostPerRequest,
			publicInNextHub:      cfg.PublicInNextHub,
			httpClient:           client,
			transport:            transport,
		})
	}

	// Longest-prefix match first; alphabetical tie-break for determinism.
	sort.Slice(compiled, func(i, j int) bool {
		if len(compiled[i].pathPrefix) != len(compiled[j].pathPrefix) {
			return len(compiled[i].pathPrefix) > len(compiled[j].pathPrefix)
		}
		return compiled[i].pathPrefix < compiled[j].pathPrefix
	})

	return &passthroughRouter{routes: compiled}, nil
}

// Match returns the longest-prefix route matching path, if any.
func (pr *passthroughRouter) Match(path string) (*compiledPassthroughRoute, bool) {
	if pr == nil || len(pr.routes) == 0 {
		return nil, false
	}
	for _, r := range pr.routes {
		if path == r.pathPrefix || r.pathPrefix == "/" || strings.HasPrefix(path, r.pathPrefix+"/") {
			return r, true
		}
	}
	return nil, false
}

// Prefixes returns all normalized pass-through path prefixes in deterministic order.
func (pr *passthroughRouter) Prefixes() []string {
	if pr == nil || len(pr.routes) == 0 {
		return nil
	}
	out := make([]string, len(pr.routes))
	for i, r := range pr.routes {
		out[i] = r.pathPrefix
	}
	return out
}

// Close releases idle connections held by all compiled pass-through transports.
func (pr *passthroughRouter) Close() {
	if pr == nil {
		return
	}
	for _, r := range pr.routes {
		if r != nil && r.transport != nil {
			r.transport.CloseIdleConnections()
		}
	}
}

func (r *compiledPassthroughRoute) buildTargetURL(inbound *url.URL) string {
	target := *r.targetURL
	remPath := inbound.Path
	if r.stripPrefix {
		remPath = strings.TrimPrefix(inbound.Path, r.pathPrefix)
	}
	if remPath != "" && !strings.HasPrefix(remPath, "/") {
		remPath = "/" + remPath
	}

	basePath := strings.TrimRight(target.Path, "/")
	switch {
	case remPath == "":
		// Keep target.Path as configured (may be empty or "/v1/...").
	case basePath == "":
		target.Path = remPath
	default:
		target.Path = basePath + remPath
	}
	target.RawPath = ""

	switch {
	case target.RawQuery != "" && inbound.RawQuery != "":
		target.RawQuery = target.RawQuery + "&" + inbound.RawQuery
	case inbound.RawQuery != "":
		target.RawQuery = inbound.RawQuery
	}
	return target.String()
}

func connectionHeaderTokens(h http.Header) map[string]struct{} {
	if h == nil {
		return nil
	}
	vals := h.Values("Connection")
	if len(vals) == 0 {
		return nil
	}
	tokens := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			if tok := strings.TrimSpace(part); tok != "" {
				tokens[textproto.CanonicalMIMEHeaderKey(tok)] = struct{}{}
			}
		}
	}
	return tokens
}

func copyPassthroughRequestHeaders(dst, src http.Header) {
	connTokens := connectionHeaderTokens(src)
	for k, vals := range src {
		canon := textproto.CanonicalMIMEHeaderKey(k)
		if canon == "Host" {
			continue
		}
		if _, stripAuth := passthroughStripInboundAuthHeaders[canon]; stripAuth {
			continue
		}
		if _, hop := passthroughHopByHopHeaders[canon]; hop {
			continue
		}
		if _, connHop := connTokens[canon]; connHop {
			continue
		}
		for _, v := range vals {
			dst.Add(canon, v)
		}
	}
}

func copyPassthroughResponseHeaders(dst, src http.Header) {
	connTokens := connectionHeaderTokens(src)
	for k, vals := range src {
		canon := textproto.CanonicalMIMEHeaderKey(k)
		if _, hop := passthroughHopByHopHeaders[canon]; hop {
			continue
		}
		if _, connHop := connTokens[canon]; connHop {
			continue
		}
		for _, v := range vals {
			dst.Add(canon, v)
		}
	}
}

func isDisconnectRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "eof") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe")
}

// cappedBuffer writes up to limit bytes and marks truncated if additional bytes arrive.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		return len(p), nil
	}
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = c.buf.Write(p[:remaining])
		c.truncated = true
		return len(p), nil
	}
	_, _ = c.buf.Write(p)
	return len(p), nil
}

func isJSONContentType(ct string) bool {
	lower := strings.ToLower(strings.TrimSpace(ct))
	if idx := strings.IndexByte(lower, ';'); idx >= 0 {
		lower = strings.TrimSpace(lower[:idx])
	}
	return lower == "application/json" || strings.HasSuffix(lower, "+json")
}

type passthroughUsageExtract struct {
	cost         float64
	model        string
	inputTokens  int64
	outputTokens int64
	cachedTokens int64
}

func extractPassthroughJSONUsage(raw []byte) passthroughUsageExtract {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return passthroughUsageExtract{}
	}
	var env struct {
		Model string   `json:"model"`
		Cost  *float64 `json:"cost"`
		Usage *struct {
			Cost                 *float64 `json:"cost"`
			PromptTokens         int64    `json:"prompt_tokens"`
			CompletionTokens     int64    `json:"completion_tokens"`
			InputTokens          int64    `json:"input_tokens"`
			OutputTokens         int64    `json:"output_tokens"`
			CachedTokens         int64    `json:"cached_tokens"`
			CacheReadInputTokens int64    `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return passthroughUsageExtract{}
	}

	out := passthroughUsageExtract{
		model: strings.TrimSpace(env.Model),
	}
	if env.Usage != nil {
		if env.Usage.Cost != nil && !math.IsNaN(*env.Usage.Cost) && !math.IsInf(*env.Usage.Cost, 0) && *env.Usage.Cost >= 0 {
			out.cost = *env.Usage.Cost
		}
		if env.Usage.PromptTokens > 0 {
			out.inputTokens = env.Usage.PromptTokens
		} else if env.Usage.InputTokens > 0 {
			out.inputTokens = env.Usage.InputTokens
		}
		if env.Usage.CompletionTokens > 0 {
			out.outputTokens = env.Usage.CompletionTokens
		} else if env.Usage.OutputTokens > 0 {
			out.outputTokens = env.Usage.OutputTokens
		}
		if env.Usage.CachedTokens > 0 {
			out.cachedTokens = env.Usage.CachedTokens
		} else if env.Usage.CacheReadInputTokens > 0 {
			out.cachedTokens = env.Usage.CacheReadInputTokens
		}
	}
	if out.cost == 0 && env.Cost != nil && !math.IsNaN(*env.Cost) && !math.IsInf(*env.Cost, 0) && *env.Cost >= 0 {
		out.cost = *env.Cost
	}
	return out
}

func streamPassthroughBody(w http.ResponseWriter, src io.Reader, isSSE bool) error {
	flusher, canFlush := w.(http.Flusher)
	if !isSSE || !canFlush {
		_, err := io.Copy(w, src)
		return err
	}
	clearStreamDeadlines(w)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			flusher.Flush()
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// PassthroughPrefixes returns the normalized path prefixes configured for generic
// HTTP pass-through routes so gateway.BuildHTTPHandler can mount them cleanly.
func (s *ModelProxy) PassthroughPrefixes() []string {
	if s == nil {
		return nil
	}
	return s.getPassthrough().Prefixes()
}

// HandlePassthrough proxies authenticated requests matching a configured
// PassthroughRouteConfig with SSRF hardening, inbound auth stripping, stale
// keep-alive disconnect retry, streaming response forwarding, usage billing,
// metrics, and operational alerting.
func (s *ModelProxy) HandlePassthrough(w http.ResponseWriter, r *http.Request) {
	pr := s.getPassthrough()
	route, ok := pr.Match(r.URL.Path)
	if !ok {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "not_found", "Not found")
		return
	}

	if _, allowed := route.allowedMethods[strings.ToUpper(r.Method)]; !allowed {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}

	var bodyBytes []byte
	if r.Body != nil && r.Body != http.NoBody {
		var readErr error
		bodyBytes, readErr = readBoundedBody(w, r, maxInferenceBodyBytes)
		if readErr != nil {
			writeBodyReadError(w, readErr)
			return
		}
	}

	s.totalRequests.Add(1)
	s.activeRequests.Add(1)
	defer s.activeRequests.Add(-1)

	reqStart := time.Now()
	targetURL := route.buildTargetURL(r.URL)

	buildUpstreamReq := func() (*http.Request, error) {
		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bodyReader)
		if err != nil {
			return nil, err
		}
		copyPassthroughRequestHeaders(outReq.Header, r.Header)
		for k, v := range route.extraHeaders {
			outReq.Header.Set(k, v)
		}
		if route.apiKey != "" {
			outReq.Header.Set(route.apiKeyHeader, route.apiKeyPrefix+route.apiKey)
		}
		return outReq, nil
	}

	outReq, err := buildUpstreamReq()
	if err != nil {
		s.recordPassthroughMetrics(r.Context(), route, r.Method, http.StatusBadGateway, time.Since(reqStart), 0, "request_build_failed")
		protocol.WriteOpenAIError(w, http.StatusBadGateway, "server_error", "upstream_error", "Failed to build upstream request")
		return
	}

	// #nosec G704 -- targetURL validated against SSRF policy via guardrails.ValidateWebhookURL and SafeTransport
	resp, doErr := route.httpClient.Do(outReq)
	if doErr != nil && route.retryOnDisconnect && r.Context().Err() == nil && isDisconnectRetryableError(doErr) {
		if retryReq, buildErr := buildUpstreamReq(); buildErr == nil {
			// #nosec G704 -- validated targetURL retried once on stale keep-alive disconnect before headers
			resp, doErr = route.httpClient.Do(retryReq)
		}
	}

	if doErr != nil {
		elapsed := time.Since(reqStart)
		if am := s.getAlertMonitor(); am != nil && am.Enabled() && !errors.Is(doErr, context.Canceled) {
			am.ObserveUpstreamFailure(r.Context(), route.name, "", route.pathPrefix, http.StatusBadGateway, doErr.Error(), s.alertCallerID(r.Context()))
		}
		s.recordPassthroughMetrics(r.Context(), route, r.Method, http.StatusBadGateway, elapsed, 0, doErr.Error())
		if errors.Is(doErr, context.DeadlineExceeded) {
			protocol.WriteOpenAIError(w, http.StatusGatewayTimeout, "timeout_error", "upstream_timeout", "Upstream request timed out")
			return
		}
		protocol.WriteOpenAIError(w, http.StatusBadGateway, "server_error", "upstream_error", "Upstream request failed")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	copyPassthroughResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	cb := s.getUsageCallback()
	contentType := resp.Header.Get("Content-Type")
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream")
	inspectJSONCost := cb != nil && cb.Enabled() && route.costPerRequest == 0 && resp.StatusCode < http.StatusBadRequest && isJSONContentType(contentType)
	captureErrSnippet := resp.StatusCode >= http.StatusBadRequest

	var (
		reader  io.Reader = resp.Body
		costBuf *cappedBuffer
		errBuf  *cappedBuffer
	)
	if inspectJSONCost {
		costBuf = &cappedBuffer{limit: maxPassthroughCostInspectBytes}
		reader = io.TeeReader(reader, costBuf)
	} else if captureErrSnippet {
		errBuf = &cappedBuffer{limit: maxPassthroughErrorSnippetBytes}
		reader = io.TeeReader(reader, errBuf)
	}

	if copyErr := streamPassthroughBody(w, reader, isSSE); copyErr != nil && s.logger != nil {
		s.logger.Debugw("Passthrough response stream interrupted", "route", route.pathPrefix, "error", copyErr)
	}

	elapsed := time.Since(reqStart)
	am := s.getAlertMonitor()

	if resp.StatusCode >= http.StatusBadRequest {
		errSnippet := ""
		if errBuf != nil {
			errSnippet = strings.TrimSpace(errBuf.buf.String())
		}
		if errSnippet == "" {
			errSnippet = fmt.Sprintf("upstream HTTP %d", resp.StatusCode)
		}
		if am != nil && am.Enabled() {
			am.ObserveUpstreamFailure(r.Context(), route.name, "", route.pathPrefix, resp.StatusCode, errSnippet, s.alertCallerID(r.Context()))
		}
		s.recordPassthroughMetrics(r.Context(), route, r.Method, resp.StatusCode, elapsed, 0, errSnippet)
		return
	}

	if am != nil && am.Enabled() {
		am.ObserveUpstreamSuccess(r.Context(), route.name, "", route.pathPrefix, elapsed)
	}

	billedCost := route.costPerRequest
	var extracted passthroughUsageExtract
	if costBuf != nil && !costBuf.truncated {
		extracted = extractPassthroughJSONUsage(costBuf.buf.Bytes())
		if billedCost == 0 && extracted.cost > 0 {
			billedCost = extracted.cost
		}
	}

	if billedCost > 0 || extracted.inputTokens > 0 || extracted.outputTokens > 0 {
		s.recordCompletedStats(extracted.inputTokens+extracted.outputTokens, billedCost)
	}

	if cb != nil && cb.Enabled() {
		modelName := extracted.model
		if modelName == "" {
			modelName = route.name
		}
		cb.Report(billing.UsageEvent{
			RawMetadata:  billingMetadataFromContext(r.Context()),
			Cost:         billedCost,
			Model:        modelName,
			Provider:     route.name,
			InputTokens:  extracted.inputTokens,
			OutputTokens: extracted.outputTokens,
			CachedTokens: extracted.cachedTokens,
			RequestID:    RequestIDFromContext(r.Context()),
			ExtraAttributes: map[string]any{
				"route": route.pathPrefix,
			},
		})
	}

	s.recordPassthroughMetrics(r.Context(), route, r.Method, resp.StatusCode, elapsed, billedCost, "")
}

func (s *ModelProxy) recordPassthroughMetrics(
	ctx context.Context,
	route *compiledPassthroughRoute,
	method string,
	statusCode int,
	duration time.Duration,
	costUSD float64,
	errMsg string,
) {
	if s == nil || s.monitor == nil || route == nil {
		return
	}
	userID := ""
	if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
		userID = key.ID
	} else if auth.IdentityFromContext(ctx).IsMaster() {
		userID = "master"
	}
	if err := s.monitor.RecordRequestMetrics(&monitoring.RequestMetrics{
		Provider:   route.name,
		Endpoint:   route.pathPrefix,
		Method:     method,
		StatusCode: statusCode,
		Duration:   duration,
		Cost:       costUSD,
		UserID:     userID,
		Error:      errMsg,
	}); err != nil && s.logger != nil {
		s.logger.Warnw("Failed to record passthrough Prometheus metrics", "error", err)
	}
	if statusCode >= http.StatusBadRequest && errMsg != "" {
		_ = s.monitor.RecordError(errMsg, map[string]string{
			"provider": route.name,
			"endpoint": route.pathPrefix,
		})
	}
}
