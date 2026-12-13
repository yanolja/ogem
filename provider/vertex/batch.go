package vertex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/provider"
)

const (
	// VertexBatchIDPrefix identifies Anthropic Message Batches backed by Vertex AI Batch Prediction.
	VertexBatchIDPrefix = "msgbatch_vtx_"

	// DefaultClaudeBatchRegion is the default Vertex AI location for Claude batch jobs.
	DefaultClaudeBatchRegion = "us-east5"

	// DefaultGeminiBatchRegion is the default Vertex AI location for Gemini batch jobs
	// (matching Vertex Gemini 3+ global batch endpoint requirements).
	DefaultGeminiBatchRegion = "global"

	// DefaultBatchMaxRequests is the default upper bound on requests per message batch.
	DefaultBatchMaxRequests = 10000

	// VertexAnthropicVersion is the anthropic_version required in Vertex Claude batch JSONL rows.
	VertexAnthropicVersion = "vertex-2023-10-16"

	defaultStorageBaseURL   = "https://storage.googleapis.com"
	cloudPlatformOAuthScope = "https://www.googleapis.com/auth/cloud-platform"
	defaultListBatchLimit   = 20
	maxListBatchLimit       = 1000
	batchExpirationDuration = 24 * time.Hour

	batchKindClaude = "claude"
	batchKindGemini = "gemini"
)

var (
	_ provider.AnthropicBatchEndpoint = (*VertexBatchClient)(nil)

	batchIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

// BatchConfig configures a VertexBatchClient that backs Anthropic
// /v1/messages/batches with Vertex AI Batch Prediction jobs and GCS JSONL storage.
type BatchConfig struct {
	// Project is the GCP project ID hosting Vertex AI batch jobs.
	Project string

	// Region is the default Vertex AI location for Claude batches (e.g. "us-east5", "us-central1").
	// Defaults to "us-east5" when empty.
	Region string

	// GeminiRegion is the optional Vertex AI location for Gemini batches.
	// Defaults to "global" when empty.
	GeminiRegion string

	// Bucket is the GCS bucket name storing batch JSONL input/output and manifests.
	Bucket string

	// APIBaseURL optionally overrides the Vertex AI REST base URL
	// (default: "https://{location}-aiplatform.googleapis.com/v1" or
	// "https://aiplatform.googleapis.com/v1" when location == "global").
	APIBaseURL string

	// StorageBaseURL optionally overrides the GCS JSON/Upload REST base URL
	// (default: "https://storage.googleapis.com").
	StorageBaseURL string

	// HTTPClient optionally overrides the HTTP client used for Vertex and GCS calls.
	// Defaults to provider.NewHTTPClient() (ProxyFromEnvironment, TLS 1.2+, redirect hardening).
	HTTPClient *http.Client

	// TokenSource optionally supplies OAuth2 bearer tokens for Vertex AI and GCS.
	// Defaults to google.DefaultTokenSource with cloud-platform scope.
	TokenSource oauth2.TokenSource

	// MaxRequests limits the number of requests allowed per batch. Defaults to 10000.
	MaxRequests int

	// OnBatchCompleted is an optional callback invoked at most once per completed batch,
	// guarded by an atomic GCS marker object (batches/{batchID}/billed with ifGenerationMatch=0)
	// so multi-pod fleets never double-bill.
	OnBatchCompleted func(ctx context.Context, summary BatchBillingSummary)
}

// BatchBillingSummary aggregates token usage and request counts for a completed
// Vertex AI batch prediction job.
type BatchBillingSummary struct {
	BatchID                  string    `json:"batch_id"`
	JobName                  string    `json:"job_name"`
	Model                    string    `json:"model"`
	Kind                     string    `json:"kind"`
	Location                 string    `json:"location"`
	State                    string    `json:"state"`
	RequestCount             int       `json:"request_count"`
	SucceededCount           int       `json:"succeeded_count"`
	ErroredCount             int       `json:"errored_count"`
	InputTokens              int64     `json:"input_tokens"`
	OutputTokens             int64     `json:"output_tokens"`
	CacheCreationInputTokens int64     `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int64     `json:"cache_read_input_tokens,omitempty"`
	ReasoningTokens          int64     `json:"reasoning_tokens,omitempty"`
	TotalTokens              int64     `json:"total_tokens"`
	CompletedAt              time.Time `json:"completed_at"`
}

// VertexBatchClient implements provider.AnthropicBatchEndpoint backed by
// Google Cloud Vertex AI Batch Prediction and GCS JSONL objects over pure net/http.
type VertexBatchClient struct {
	cfg         BatchConfig
	httpClient  *http.Client
	tokenMu     sync.Mutex
	tokenSource oauth2.TokenSource
	nowFunc     func() time.Time
}

// NewVertexBatchClient validates cfg and creates a new VertexBatchClient.
func NewVertexBatchClient(cfg BatchConfig) (*VertexBatchClient, error) {
	cfg.Project = strings.TrimSpace(cfg.Project)
	if cfg.Project == "" || !isSafeConfigSegment(cfg.Project) {
		return nil, fmt.Errorf("valid vertex project ID is required")
	}

	cfg.Bucket = strings.TrimSpace(cfg.Bucket)
	if cfg.Bucket == "" || !isSafeConfigSegment(cfg.Bucket) {
		return nil, fmt.Errorf("valid GCS bucket name is required")
	}

	cfg.Region = strings.TrimSpace(cfg.Region)
	if cfg.Region == "" {
		cfg.Region = DefaultClaudeBatchRegion
	}
	if !isSafeConfigSegment(cfg.Region) {
		return nil, fmt.Errorf("invalid vertex region: %q", cfg.Region)
	}

	cfg.GeminiRegion = strings.TrimSpace(cfg.GeminiRegion)
	if cfg.GeminiRegion == "" {
		cfg.GeminiRegion = DefaultGeminiBatchRegion
	}
	if !isSafeConfigSegment(cfg.GeminiRegion) {
		return nil, fmt.Errorf("invalid vertex gemini region: %q", cfg.GeminiRegion)
	}

	cfg.APIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	cfg.StorageBaseURL = strings.TrimRight(strings.TrimSpace(cfg.StorageBaseURL), "/")
	if cfg.StorageBaseURL == "" {
		cfg.StorageBaseURL = defaultStorageBaseURL
	}

	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = DefaultBatchMaxRequests
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = provider.NewHTTPClient()
	}

	return &VertexBatchClient{
		cfg:         cfg,
		httpClient:  httpClient,
		tokenSource: cfg.TokenSource,
		nowFunc:     time.Now,
	}, nil
}

// IsVertexBatchID reports whether batchID belongs to a Vertex AI-backed message batch.
func IsVertexBatchID(batchID string) bool {
	return strings.HasPrefix(batchID, VertexBatchIDPrefix)
}

// SupportsModel reports whether model is a Claude or Gemini model supported by
// Vertex AI Batch Prediction.
func SupportsModel(model string) bool {
	_, _, ok := classifyVertexBatchModel(model)
	return ok
}

func isSafeConfigSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.Contains(s, "..") {
		return false
	}
	return !strings.ContainsAny(s, "/\\?# \t\r\n")
}

func validateBatchID(batchID string) error {
	if !batchIDPattern.MatchString(batchID) {
		return badRequestError("invalid batch ID: must match ^[a-zA-Z0-9_-]{1,128}$")
	}
	return nil
}

func validateJobName(jobName string) error {
	trimmed := strings.TrimSpace(jobName)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "\\?# \t\r\n") {
		return fmt.Errorf("invalid Vertex batch job name")
	}
	if !strings.HasPrefix(trimmed, "projects/") || !strings.Contains(trimmed, "/batchPredictionJobs/") {
		return fmt.Errorf("unexpected Vertex batch job name format")
	}
	return nil
}

func badRequestError(msg string) error {
	return &provider.HTTPStatusError{
		StatusCode: http.StatusBadRequest,
		Type:       "invalid_request_error",
		Message:    msg,
	}
}

func notFoundError(msg string) error {
	return &provider.HTTPStatusError{
		StatusCode: http.StatusNotFound,
		Type:       "not_found_error",
		Message:    msg,
	}
}

func (c *VertexBatchClient) now() time.Time {
	if c.nowFunc != nil {
		return c.nowFunc().UTC()
	}
	return time.Now().UTC()
}

func (c *VertexBatchClient) vertexBaseURL(location string) string {
	if c.cfg.APIBaseURL != "" {
		return c.cfg.APIBaseURL
	}
	loc := strings.TrimSpace(location)
	if loc == "" {
		loc = c.cfg.Region
	}
	return provider.VertexAIBaseURL(loc) + "/v1"
}

func (c *VertexBatchClient) storageBaseURL() string {
	if c.cfg.StorageBaseURL != "" {
		return c.cfg.StorageBaseURL
	}
	return defaultStorageBaseURL
}

func (c *VertexBatchClient) bearerToken(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	ts := c.tokenSource
	if ts == nil {
		var err error
		if c.cfg.HTTPClient == nil {
			ts, err = provider.SharedGoogleTokenSource(context.Background(), cloudPlatformOAuthScope)
		} else {
			authCtx := context.WithValue(context.Background(), oauth2.HTTPClient, c.httpClient)
			ts, err = google.DefaultTokenSource(authCtx, cloudPlatformOAuthScope)
		}
		if err != nil {
			c.tokenMu.Unlock()
			return "", fmt.Errorf("failed to initialize GCP default token source: %w", err)
		}
		c.tokenSource = ts
	}
	c.tokenMu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}
	tok, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("failed to acquire GCP OAuth2 token: %w", err)
	}
	if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
		return "", fmt.Errorf("GCP OAuth2 token source returned empty access token")
	}
	return tok.AccessToken, nil
}

// --- Model classification & Vertex Claude/Gemini normalization ---

func classifyVertexBatchModel(rawModel string) (kind string, resolvedModel string, ok bool) {
	trimmed := strings.TrimSpace(rawModel)
	if trimmed == "" {
		return "", "", false
	}

	s := trimmed
	lower := strings.ToLower(s)

	// Strip full resource prefixes if supplied.
	if idx := strings.Index(lower, "publishers/anthropic/models/"); idx >= 0 {
		s = s[idx+len("publishers/anthropic/models/"):]
		resolved := normalizeVertexClaudeModelID(s)
		if resolved == "" || !isSafeConfigSegment(resolved) {
			return "", "", false
		}
		return batchKindClaude, resolved, true
	}
	if idx := strings.Index(lower, "publishers/google/models/"); idx >= 0 {
		s = s[idx+len("publishers/google/models/"):]
		lower = strings.ToLower(s)
		if !strings.HasPrefix(lower, "gemini-") || !isSafeConfigSegment(lower) {
			return "", "", false
		}
		return batchKindGemini, lower, true
	}

	// Strip provider routing prefixes.
	for _, prefix := range []string{"vertex_ai/", "vertex-ai/", "vertex/", "vclaude/"} {
		if strings.HasPrefix(lower, prefix) {
			s = s[len(prefix):]
			lower = strings.ToLower(s)
			break
		}
	}

	// Check Claude on Vertex (reusing vertex.go's isVertexClaudeModel helper).
	if isVertexClaudeModel(s) {
		for _, prefix := range []string{"publishers/anthropic/models/", "anthropic/"} {
			if strings.HasPrefix(lower, prefix) {
				s = s[len(prefix):]
				lower = strings.ToLower(s)
			}
		}
		resolved := normalizeVertexClaudeModelID(s)
		if resolved == "" || !isSafeConfigSegment(resolved) {
			return "", "", false
		}
		return batchKindClaude, resolved, true
	}

	// Check Gemini on Vertex.
	for _, prefix := range []string{"publishers/google/models/", "google/", "models/"} {
		if strings.HasPrefix(lower, prefix) {
			s = s[len(prefix):]
			lower = strings.ToLower(s)
		}
	}
	if strings.HasPrefix(lower, "gemini-") && isSafeConfigSegment(lower) {
		return batchKindGemini, lower, true
	}

	return "", "", false
}

// normalizeVertexClaudeModelID mirrors vclaude's Vertex Claude model ID normalizer:
// resolves canonical aliases, converts version dots to hyphens, and rewrites
// Anthropic hyphenated YYYYMMDD suffixes to Vertex's @YYYYMMDD syntax.
func normalizeVertexClaudeModelID(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	base, date := splitVertexClaudeDateSuffix(lower)

	if canonical, ok := canonicalVertexClaudeModel(base); ok {
		if date != "" {
			return canonical + "@" + date
		}
		return canonical
	}

	// Normalize version dots in Claude names (e.g. claude-3.5-sonnet -> claude-3-5-sonnet).
	if strings.HasPrefix(base, "claude-") || strings.HasPrefix(base, "claude_") {
		normalized := strings.ReplaceAll(base, ".", "-")
		if canonical, ok := canonicalVertexClaudeModel(normalized); ok {
			if date != "" {
				return canonical + "@" + date
			}
			return canonical
		}
		if date != "" {
			return normalized + "@" + date
		}
		return normalized
	}
	return trimmed
}

func canonicalVertexClaudeModel(base string) (string, bool) {
	switch strings.TrimSuffix(base, "-latest") {
	case "claude-fable", "claude-fable-5-2", "claude-fable-5.2", "claude-5-2-fable", "claude-5.2-fable":
		return "claude-fable-5-2", true
	case "claude-opus", "claude-opus-5-5", "claude-opus-5.5", "claude-5-5-opus", "claude-5.5-opus":
		return "claude-opus-5-5", true
	case "claude-sonnet", "claude-sonnet-5-5", "claude-sonnet-5.5", "claude-5-5-sonnet", "claude-5.5-sonnet":
		return "claude-sonnet-5-5", true
	case "claude-haiku", "claude-haiku-5-5", "claude-haiku-5.5", "claude-5-5-haiku", "claude-5.5-haiku":
		return "claude-haiku-5-5", true
	case "claude-opus-4-8", "claude-opus-4.8", "claude-4-8-opus", "claude-4.8-opus":
		return "claude-opus-4-8", true
	case "claude-sonnet-4-6", "claude-sonnet-4.6", "claude-4-6-sonnet", "claude-4.6-sonnet":
		return "claude-sonnet-4-6", true
	case "claude-haiku-4-5", "claude-haiku-4.5", "claude-4-5-haiku", "claude-4.5-haiku":
		return "claude-haiku-4-5", true
	default:
		return "", false
	}
}

func splitVertexClaudeDateSuffix(model string) (string, string) {
	if len(model) < 10 {
		return model, ""
	}
	sepIdx := len(model) - 9
	if sep := model[sepIdx]; sep != '-' && sep != '@' {
		return model, ""
	}
	date := model[sepIdx+1:]
	for i := 0; i < len(date); i++ {
		if date[i] < '0' || date[i] > '9' {
			return model, ""
		}
	}
	return model[:sepIdx], date
}

// --- Pure net/http GCS JSON/Upload REST API v1 ---

func (c *VertexBatchClient) gcsUploadObject(ctx context.Context, objectName string, contentType string, data []byte, ifGenerationMatchZero bool) (created bool, err error) {
	token, err := c.bearerToken(ctx)
	if err != nil {
		return false, err
	}

	endpoint := fmt.Sprintf(
		"%s/upload/storage/v1/b/%s/o?uploadType=media&name=%s",
		c.storageBaseURL(),
		url.PathEscape(c.cfg.Bucket),
		url.QueryEscape(objectName),
	)
	if ifGenerationMatchZero {
		endpoint += "&ifGenerationMatch=0"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return false, fmt.Errorf("failed to create GCS upload request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("GCS upload request failed: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if ifGenerationMatchZero && (resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict) {
		return false, nil
	}
	if err := provider.CheckHTTPStatus(resp); err != nil {
		return false, err
	}
	return true, nil
}

func (c *VertexBatchClient) gcsDownloadObject(ctx context.Context, objectName string) ([]byte, error) {
	rc, err := c.gcsOpenObject(ctx, objectName)
	if err != nil {
		return nil, err
	}
	defer provider.DrainAndClose(rc)

	body, err := provider.ReadBoundedBody(rc, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read GCS object %s: %w", objectName, err)
	}
	return body, nil
}

func (c *VertexBatchClient) gcsOpenObject(ctx context.Context, objectName string) (io.ReadCloser, error) {
	token, err := c.bearerToken(ctx)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf(
		"%s/storage/v1/b/%s/o/%s?alt=media",
		c.storageBaseURL(),
		url.PathEscape(c.cfg.Bucket),
		url.PathEscape(objectName),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCS download request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GCS download request failed: %w", err)
	}
	if err := provider.CheckHTTPStatus(resp); err != nil {
		provider.DrainAndClose(resp.Body)
		return nil, err
	}
	return resp.Body, nil
}

func (c *VertexBatchClient) gcsObjectExists(ctx context.Context, objectName string) (bool, error) {
	rc, err := c.gcsOpenObject(ctx, objectName)
	if err != nil {
		var statusErr *provider.HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	provider.DrainAndClose(rc)
	return true, nil
}

func (c *VertexBatchClient) gcsDeleteObject(ctx context.Context, objectName string) error {
	token, err := c.bearerToken(ctx)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf(
		"%s/storage/v1/b/%s/o/%s",
		c.storageBaseURL(),
		url.PathEscape(c.cfg.Bucket),
		url.PathEscape(objectName),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create GCS delete request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("GCS delete request failed: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return provider.CheckHTTPStatus(resp)
}

type gcsListResponse struct {
	NextPageToken string `json:"nextPageToken"`
	Items         []struct {
		Name string `json:"name"`
	} `json:"items"`
}

func (c *VertexBatchClient) gcsListObjects(ctx context.Context, prefix string) ([]string, error) {
	token, err := c.bearerToken(ctx)
	if err != nil {
		return nil, err
	}

	var names []string
	pageToken := ""
	for {
		endpoint := fmt.Sprintf(
			"%s/storage/v1/b/%s/o?prefix=%s",
			c.storageBaseURL(),
			url.PathEscape(c.cfg.Bucket),
			url.QueryEscape(prefix),
		)
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create GCS list request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("GCS list request failed: %w", err)
		}
		if err := provider.CheckHTTPStatus(resp); err != nil {
			provider.DrainAndClose(resp.Body)
			_ = resp.Body.Close()
			return nil, err
		}
		body, readErr := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("failed to read GCS list response: %w", readErr)
		}

		var page gcsListResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("failed to decode GCS list response: %w", err)
		}
		for _, item := range page.Items {
			if item.Name != "" {
				names = append(names, item.Name)
			}
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return names, nil
}

// --- Pure net/http Vertex AI BatchPredictionJobs REST API ---

type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*f = flexInt64(v)
		return nil
	}
	var v int64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	*f = flexInt64(v)
	return nil
}

type vertexBatchJobRequest struct {
	DisplayName  string                 `json:"displayName"`
	Model        string                 `json:"model"`
	InputConfig  vertexBatchInputConfig `json:"inputConfig"`
	OutputConfig vertexBatchOutputCfg   `json:"outputConfig"`
}

type vertexBatchInputConfig struct {
	InstancesFormat string               `json:"instancesFormat"`
	GCSSource       vertexBatchGCSSource `json:"gcsSource"`
}

type vertexBatchGCSSource struct {
	URIs []string `json:"uris"`
}

type vertexBatchOutputCfg struct {
	PredictionsFormat string             `json:"predictionsFormat"`
	GCSDestination    vertexBatchGCSDest `json:"gcsDestination"`
}

type vertexBatchGCSDest struct {
	OutputURIPrefix string `json:"outputUriPrefix"`
}

type vertexBatchJob struct {
	Name            string                    `json:"name"`
	DisplayName     string                    `json:"displayName"`
	Model           string                    `json:"model"`
	State           string                    `json:"state"`
	CreateTime      string                    `json:"createTime,omitempty"`
	StartTime       string                    `json:"startTime,omitempty"`
	EndTime         string                    `json:"endTime,omitempty"`
	UpdateTime      string                    `json:"updateTime,omitempty"`
	CompletionStats *vertexBatchCompStats     `json:"completionStats,omitempty"`
	Error           *vertexRPCStatus          `json:"error,omitempty"`
	OutputInfo      *vertexBatchJobOutputInfo `json:"outputInfo,omitempty"`
}

type vertexBatchCompStats struct {
	SuccessfulCount flexInt64 `json:"successfulCount"`
	FailedCount     flexInt64 `json:"failedCount"`
	IncompleteCount flexInt64 `json:"incompleteCount"`
}

type vertexBatchJobOutputInfo struct {
	GCSOutputDirectory string `json:"gcsOutputDirectory,omitempty"`
}

type vertexRPCStatus struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

func (c *VertexBatchClient) doVertexJSONRequest(ctx context.Context, method string, endpoint string, payload any) ([]byte, error) {
	token, err := c.bearerToken(ctx)
	if err != nil {
		return nil, err
	}

	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal Vertex request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("failed to create Vertex request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vertex AI request failed: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, err
	}
	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read Vertex response body: %w", err)
	}
	return body, nil
}

func (c *VertexBatchClient) createVertexBatchJob(ctx context.Context, location string, reqPayload vertexBatchJobRequest) (*vertexBatchJob, error) {
	normLoc := provider.NormalizeVertexRegion(location)
	endpoint := fmt.Sprintf(
		"%s/projects/%s/locations/%s/batchPredictionJobs",
		c.vertexBaseURL(normLoc),
		url.PathEscape(c.cfg.Project),
		url.PathEscape(normLoc),
	)
	raw, err := c.doVertexJSONRequest(ctx, http.MethodPost, endpoint, reqPayload)
	if err != nil {
		return nil, err
	}
	var job vertexBatchJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, fmt.Errorf("failed to decode Vertex batchPredictionJob response: %w", err)
	}
	return &job, nil
}

func (c *VertexBatchClient) getVertexBatchJob(ctx context.Context, location string, jobName string) (*vertexBatchJob, error) {
	if err := validateJobName(jobName); err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/%s", c.vertexBaseURL(location), strings.TrimLeft(jobName, "/"))
	raw, err := c.doVertexJSONRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	var job vertexBatchJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, fmt.Errorf("failed to decode Vertex batchPredictionJob response: %w", err)
	}
	return &job, nil
}

func (c *VertexBatchClient) cancelVertexBatchJob(ctx context.Context, location string, jobName string) error {
	if err := validateJobName(jobName); err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/%s:cancel", c.vertexBaseURL(location), strings.TrimLeft(jobName, "/"))
	_, err := c.doVertexJSONRequest(ctx, http.MethodPost, endpoint, struct{}{})
	return err
}

// --- Batch manifest & Anthropic wire models ---

type batchManifest struct {
	BatchID      string    `json:"batch_id"`
	JobName      string    `json:"job_name"`
	Location     string    `json:"location"`
	Model        string    `json:"model"`
	Kind         string    `json:"kind"`
	RequestCount int       `json:"request_count"`
	CreatedAt    time.Time `json:"created_at"`
	CustomIDs    []string  `json:"custom_ids"`
}

func batchPrefix(batchID string) string {
	return "batches/" + batchID + "/"
}

func batchInputObject(batchID string) string {
	return batchPrefix(batchID) + "input.jsonl"
}

func batchMetaObject(batchID string) string {
	return batchPrefix(batchID) + "meta.json"
}

func batchOutputPrefix(batchID string) string {
	return batchPrefix(batchID) + "output/"
}

func batchBilledObject(batchID string) string {
	return batchPrefix(batchID) + "billed"
}

func (c *VertexBatchClient) loadManifest(ctx context.Context, batchID string) (*batchManifest, error) {
	raw, err := c.gcsDownloadObject(ctx, batchMetaObject(batchID))
	if err != nil {
		var statusErr *provider.HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
			return nil, notFoundError(fmt.Sprintf("message batch not found: %s", batchID))
		}
		return nil, err
	}
	var manifest batchManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("failed to decode batch manifest for %s: %w", batchID, err)
	}
	if manifest.BatchID == "" {
		manifest.BatchID = batchID
	}
	if manifest.Location == "" {
		if manifest.Kind == batchKindGemini {
			manifest.Location = c.cfg.GeminiRegion
		} else {
			manifest.Location = c.cfg.Region
		}
	}
	return &manifest, nil
}

type anthropicRequestCounts struct {
	Processing int64 `json:"processing"`
	Succeeded  int64 `json:"succeeded"`
	Errored    int64 `json:"errored"`
	Canceled   int64 `json:"canceled"`
	Expired    int64 `json:"expired"`
}

type anthropicMessageBatch struct {
	ID                string                 `json:"id"`
	Type              string                 `json:"type"`
	ProcessingStatus  string                 `json:"processing_status"`
	RequestCounts     anthropicRequestCounts `json:"request_counts"`
	EndedAt           *string                `json:"ended_at"`
	CreatedAt         string                 `json:"created_at"`
	ExpiresAt         string                 `json:"expires_at"`
	ArchivedAt        *string                `json:"archived_at"`
	CancelInitiatedAt *string                `json:"cancel_initiated_at"`
	ResultsURL        *string                `json:"results_url"`
}

type anthropicBatchList struct {
	Data    []anthropicMessageBatch `json:"data"`
	HasMore bool                    `json:"has_more"`
	FirstID *string                 `json:"first_id"`
	LastID  *string                 `json:"last_id"`
}

type anthropicDeletedBatch struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

func mapVertexStateToAnthropic(state string) string {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "JOB_STATE_CANCELLING":
		return "canceling"
	case "JOB_STATE_SUCCEEDED",
		"JOB_STATE_FAILED",
		"JOB_STATE_CANCELLED",
		"JOB_STATE_EXPIRED",
		"JOB_STATE_PARTIALLY_SUCCEEDED":
		return "ended"
	default:
		// JOB_STATE_QUEUED, JOB_STATE_PENDING, JOB_STATE_RUNNING, JOB_STATE_PAUSED, JOB_STATE_UPDATING, ""
		return "in_progress"
	}
}

func isVertexBillingEligibleState(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "JOB_STATE_SUCCEEDED", "JOB_STATE_PARTIALLY_SUCCEEDED":
		return true
	default:
		return false
	}
}

func formatOptionalTimestamp(raw string, fallback time.Time) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
			s := parsed.UTC().Format(time.RFC3339)
			return &s
		}
		return &trimmed
	}
	if !fallback.IsZero() {
		s := fallback.UTC().Format(time.RFC3339)
		return &s
	}
	return nil
}

func buildAnthropicBatchResponse(manifest *batchManifest, job *vertexBatchJob, now time.Time) anthropicMessageBatch {
	createdAt := manifest.CreatedAt.UTC()
	if createdAt.IsZero() && job != nil && job.CreateTime != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, job.CreateTime); err == nil {
			createdAt = parsed.UTC()
		}
	}
	if createdAt.IsZero() {
		createdAt = now.UTC()
	}

	state := ""
	if job != nil {
		state = strings.ToUpper(strings.TrimSpace(job.State))
	}
	processingStatus := mapVertexStateToAnthropic(state)

	total := int64(manifest.RequestCount)
	if total < 0 {
		total = 0
	}

	var counts anthropicRequestCounts
	var statsSucceeded, statsFailed, statsIncomplete int64
	if job != nil && job.CompletionStats != nil {
		statsSucceeded = int64(job.CompletionStats.SuccessfulCount)
		statsFailed = int64(job.CompletionStats.FailedCount)
		statsIncomplete = int64(job.CompletionStats.IncompleteCount)
	}
	hasStats := statsSucceeded > 0 || statsFailed > 0 || statsIncomplete > 0

	switch state {
	case "JOB_STATE_SUCCEEDED", "JOB_STATE_PARTIALLY_SUCCEEDED":
		if hasStats {
			counts.Succeeded = statsSucceeded
			counts.Errored = statsFailed
			if counts.Succeeded+counts.Errored < total {
				counts.Errored += total - counts.Succeeded - counts.Errored
			}
		} else {
			counts.Succeeded = total
		}
	case "JOB_STATE_FAILED":
		if hasStats {
			counts.Succeeded = statsSucceeded
			counts.Errored = statsFailed
			if rem := total - counts.Succeeded - counts.Errored; rem > 0 {
				counts.Errored += rem
			}
		} else {
			counts.Errored = total
		}
	case "JOB_STATE_CANCELLED":
		if hasStats {
			counts.Succeeded = statsSucceeded
			counts.Errored = statsFailed
			if rem := total - counts.Succeeded - counts.Errored; rem > 0 {
				counts.Canceled = rem
			}
		} else {
			counts.Canceled = total
		}
	case "JOB_STATE_EXPIRED":
		if hasStats {
			counts.Succeeded = statsSucceeded
			counts.Errored = statsFailed
			if rem := total - counts.Succeeded - counts.Errored; rem > 0 {
				counts.Expired = rem
			}
		} else {
			counts.Expired = total
		}
	default:
		if hasStats {
			counts.Succeeded = statsSucceeded
			counts.Errored = statsFailed
			if statsIncomplete > 0 {
				counts.Processing = statsIncomplete
			} else if rem := total - counts.Succeeded - counts.Errored; rem > 0 {
				counts.Processing = rem
			}
		} else {
			counts.Processing = total
		}
	}

	resp := anthropicMessageBatch{
		ID:               manifest.BatchID,
		Type:             "message_batch",
		ProcessingStatus: processingStatus,
		RequestCounts:    counts,
		CreatedAt:        createdAt.Format(time.RFC3339),
		ExpiresAt:        createdAt.Add(batchExpirationDuration).Format(time.RFC3339),
	}

	if processingStatus == "ended" {
		endRaw := ""
		if job != nil {
			endRaw = job.EndTime
			if endRaw == "" {
				endRaw = job.UpdateTime
			}
		}
		resp.EndedAt = formatOptionalTimestamp(endRaw, now)
		resultsURL := "/v1/messages/batches/" + manifest.BatchID + "/results"
		resp.ResultsURL = &resultsURL
	}

	if state == "JOB_STATE_CANCELLING" || state == "JOB_STATE_CANCELLED" {
		cancelRaw := ""
		if job != nil {
			cancelRaw = job.UpdateTime
			if cancelRaw == "" {
				cancelRaw = job.EndTime
			}
		}
		resp.CancelInitiatedAt = formatOptionalTimestamp(cancelRaw, now)
	}

	return resp
}

// --- AnthropicBatchEndpoint Lifecycle Implementation ---

type createMessageBatchRequest struct {
	Requests []createMessageBatchItem `json:"requests"`
}

type createMessageBatchItem struct {
	CustomID string          `json:"custom_id"`
	Params   json.RawMessage `json:"params"`
}

// CreateMessageBatch validates the Anthropic batch payload, uploads JSONL input to GCS,
// submits a Vertex AI BatchPredictionJob for Claude or Gemini, persists manifest metadata,
// and returns the Anthropic Message Batch JSON object.
func (c *VertexBatchClient) CreateMessageBatch(ctx context.Context, rawBody []byte, _ string) ([]byte, error) {
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return nil, badRequestError("request body is required")
	}

	var req createMessageBatchRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		return nil, badRequestError("invalid JSON request body")
	}
	if len(req.Requests) == 0 {
		return nil, badRequestError("requests must be a non-empty array")
	}
	if len(req.Requests) > c.cfg.MaxRequests {
		return nil, badRequestError(fmt.Sprintf("batch request count %d exceeds maximum of %d", len(req.Requests), c.cfg.MaxRequests))
	}

	seenIDs := make(map[string]struct{}, len(req.Requests))
	customIDs := make([]string, 0, len(req.Requests))
	parsedParams := make([]map[string]json.RawMessage, len(req.Requests))

	var (
		batchKind  string
		batchModel string
	)

	for i, item := range req.Requests {
		cid := strings.TrimSpace(item.CustomID)
		if cid == "" {
			return nil, badRequestError(fmt.Sprintf("requests[%d].custom_id is required", i))
		}
		if _, dup := seenIDs[cid]; dup {
			return nil, badRequestError(fmt.Sprintf("duplicate custom_id: %q", cid))
		}
		seenIDs[cid] = struct{}{}
		customIDs = append(customIDs, cid)

		trimmedParams := bytes.TrimSpace(item.Params)
		if len(trimmedParams) == 0 || trimmedParams[0] != '{' {
			return nil, badRequestError(fmt.Sprintf("requests[%d].params must be a JSON object", i))
		}
		var paramsMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmedParams, &paramsMap); err != nil {
			return nil, badRequestError(fmt.Sprintf("requests[%d].params is invalid JSON", i))
		}
		rawModelField, hasModel := paramsMap["model"]
		if !hasModel {
			return nil, badRequestError(fmt.Sprintf("requests[%d].params.model is required", i))
		}
		var rawModel string
		if err := json.Unmarshal(rawModelField, &rawModel); err != nil || strings.TrimSpace(rawModel) == "" {
			return nil, badRequestError(fmt.Sprintf("requests[%d].params.model must be a non-empty string", i))
		}

		kind, resolved, ok := classifyVertexBatchModel(rawModel)
		if !ok {
			return nil, badRequestError(fmt.Sprintf("unsupported Vertex batch model: %q", rawModel))
		}
		if i == 0 {
			batchKind = kind
			batchModel = resolved
		} else if kind != batchKind || resolved != batchModel {
			return nil, badRequestError(fmt.Sprintf(
				"mixed models in a single batch are not supported: expected %s (%s), got %s (%s) at requests[%d]",
				batchModel, batchKind, resolved, kind, i,
			))
		}
		parsedParams[i] = paramsMap
	}

	var jsonlBuf bytes.Buffer
	for i, cid := range customIDs {
		switch batchKind {
		case batchKindClaude:
			row, err := buildClaudeBatchJSONLRow(cid, parsedParams[i])
			if err != nil {
				return nil, badRequestError(fmt.Sprintf("requests[%d]: %s", i, err.Error()))
			}
			jsonlBuf.Write(row)
			jsonlBuf.WriteByte('\n')

		case batchKindGemini:
			row, err := buildGeminiBatchJSONLRow(cid, batchModel, req.Requests[i].Params)
			if err != nil {
				return nil, badRequestError(fmt.Sprintf("requests[%d]: %s", i, err.Error()))
			}
			jsonlBuf.Write(row)
			jsonlBuf.WriteByte('\n')
		}
	}

	batchID := VertexBatchIDPrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	inputObject := batchInputObject(batchID)
	if _, err := c.gcsUploadObject(ctx, inputObject, "application/x-ndjson", jsonlBuf.Bytes(), false); err != nil {
		return nil, fmt.Errorf("failed to upload batch input JSONL: %w", err)
	}

	var location, publisherModel string
	if batchKind == batchKindGemini {
		location = c.cfg.GeminiRegion
		publisherModel = "publishers/google/models/" + batchModel
	} else {
		location = c.cfg.Region
		publisherModel = "publishers/anthropic/models/" + batchModel
	}

	jobReq := vertexBatchJobRequest{
		DisplayName: batchID,
		Model:       publisherModel,
		InputConfig: vertexBatchInputConfig{
			InstancesFormat: "jsonl",
			GCSSource: vertexBatchGCSSource{
				URIs: []string{fmt.Sprintf("gs://%s/%s", c.cfg.Bucket, inputObject)},
			},
		},
		OutputConfig: vertexBatchOutputCfg{
			PredictionsFormat: "jsonl",
			GCSDestination: vertexBatchGCSDest{
				OutputURIPrefix: fmt.Sprintf("gs://%s/%s", c.cfg.Bucket, batchOutputPrefix(batchID)),
			},
		},
	}

	job, err := c.createVertexBatchJob(ctx, location, jobReq)
	if err != nil {
		_ = c.gcsDeleteObject(ctx, inputObject)
		return nil, err
	}
	if err := validateJobName(job.Name); err != nil {
		_ = c.gcsDeleteObject(ctx, inputObject)
		return nil, fmt.Errorf("vertex AI returned invalid batch job name %q: %w", job.Name, err)
	}

	createdAt := c.now()
	if job.CreateTime != "" {
		if parsed, pErr := time.Parse(time.RFC3339Nano, job.CreateTime); pErr == nil {
			createdAt = parsed.UTC()
		}
	}

	manifest := &batchManifest{
		BatchID:      batchID,
		JobName:      job.Name,
		Location:     location,
		Model:        batchModel,
		Kind:         batchKind,
		RequestCount: len(customIDs),
		CreatedAt:    createdAt,
		CustomIDs:    customIDs,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("failed to encode batch manifest: %w", err)
	}
	if _, err := c.gcsUploadObject(ctx, batchMetaObject(batchID), "application/json", manifestBytes, false); err != nil {
		_ = c.cancelVertexBatchJob(ctx, location, job.Name)
		_ = c.gcsDeleteObject(ctx, inputObject)
		return nil, fmt.Errorf("failed to persist batch manifest: %w", err)
	}

	respObj := buildAnthropicBatchResponse(manifest, job, c.now())
	return json.Marshal(respObj)
}

// GetMessageBatch retrieves the live Vertex AI batch job status, triggers the atomic
// single-billing callback once when succeeded, and returns Anthropic Message Batch JSON.
func (c *VertexBatchClient) GetMessageBatch(ctx context.Context, batchID string, _ string) ([]byte, error) {
	if err := validateBatchID(batchID); err != nil {
		return nil, err
	}
	manifest, err := c.loadManifest(ctx, batchID)
	if err != nil {
		return nil, err
	}
	job, err := c.getVertexBatchJob(ctx, manifest.Location, manifest.JobName)
	if err != nil {
		return nil, err
	}

	if c.cfg.OnBatchCompleted != nil && isVertexBillingEligibleState(job.State) {
		c.maybeBillCompletedBatch(ctx, manifest, job, nil)
	}

	respObj := buildAnthropicBatchResponse(manifest, job, c.now())
	return json.Marshal(respObj)
}

// ListMessageBatches lists Vertex-backed message batch manifests from GCS, applies
// optional limit/after_id/before_id pagination, fetches live Vertex job state, and
// returns the Anthropic list envelope.
func (c *VertexBatchClient) ListMessageBatches(ctx context.Context, rawQuery string, _ string) ([]byte, error) {
	limit := defaultListBatchLimit
	var afterID, beforeID string

	if trimmed := strings.TrimPrefix(strings.TrimSpace(rawQuery), "?"); trimmed != "" {
		values, err := url.ParseQuery(trimmed)
		if err != nil {
			return nil, badRequestError("invalid batch list query parameters")
		}
		if rawLimit := strings.TrimSpace(values.Get("limit")); rawLimit != "" {
			parsedLimit, pErr := strconv.Atoi(rawLimit)
			if pErr != nil || parsedLimit <= 0 {
				return nil, badRequestError("limit must be a positive integer")
			}
			if parsedLimit > maxListBatchLimit {
				parsedLimit = maxListBatchLimit
			}
			limit = parsedLimit
		}
		if rawAfter := strings.TrimSpace(values.Get("after_id")); rawAfter != "" {
			if err := validateBatchID(rawAfter); err != nil {
				return nil, err
			}
			afterID = rawAfter
		}
		if rawBefore := strings.TrimSpace(values.Get("before_id")); rawBefore != "" {
			if err := validateBatchID(rawBefore); err != nil {
				return nil, err
			}
			beforeID = rawBefore
		}
	}

	objectNames, err := c.gcsListObjects(ctx, "batches/")
	if err != nil {
		return nil, err
	}

	manifests := make([]*batchManifest, 0)
	for _, name := range objectNames {
		if !strings.HasPrefix(name, "batches/") || !strings.HasSuffix(name, "/meta.json") {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, "batches/"), "/meta.json")
		if mid == "" || strings.Contains(mid, "/") || !batchIDPattern.MatchString(mid) {
			continue
		}
		m, loadErr := c.loadManifest(ctx, mid)
		if loadErr != nil {
			var statusErr *provider.HTTPStatusError
			if errors.As(loadErr, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
				continue
			}
			return nil, loadErr
		}
		manifests = append(manifests, m)
	}

	// Sort newest-first (Anthropic reverse-chronological order).
	sort.Slice(manifests, func(i, j int) bool {
		if !manifests[i].CreatedAt.Equal(manifests[j].CreatedAt) {
			return manifests[i].CreatedAt.After(manifests[j].CreatedAt)
		}
		return manifests[i].BatchID > manifests[j].BatchID
	})

	if afterID != "" {
		idx := -1
		for i, m := range manifests {
			if m.BatchID == afterID {
				idx = i
				break
			}
		}
		if idx >= 0 {
			manifests = manifests[idx+1:]
		}
	}
	if beforeID != "" {
		idx := -1
		for i, m := range manifests {
			if m.BatchID == beforeID {
				idx = i
				break
			}
		}
		if idx >= 0 {
			manifests = manifests[:idx]
		}
	}

	hasMore := len(manifests) > limit
	if hasMore {
		manifests = manifests[:limit]
	}

	now := c.now()
	data := make([]anthropicMessageBatch, 0, len(manifests))
	for _, m := range manifests {
		job, jobErr := c.getVertexBatchJob(ctx, m.Location, m.JobName)
		if jobErr != nil {
			var statusErr *provider.HTTPStatusError
			if errors.As(jobErr, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
				job = &vertexBatchJob{State: "JOB_STATE_EXPIRED"}
			} else {
				return nil, jobErr
			}
		}
		data = append(data, buildAnthropicBatchResponse(m, job, now))
	}

	var firstID, lastID *string
	if len(data) > 0 {
		f := data[0].ID
		l := data[len(data)-1].ID
		firstID = &f
		lastID = &l
	}

	return json.Marshal(anthropicBatchList{
		Data:    data,
		HasMore: hasMore,
		FirstID: firstID,
		LastID:  lastID,
	})
}

// CancelMessageBatch cancels the underlying Vertex AI BatchPredictionJob and returns
// the updated Anthropic Message Batch JSON object.
func (c *VertexBatchClient) CancelMessageBatch(ctx context.Context, batchID string, _ string) ([]byte, error) {
	if err := validateBatchID(batchID); err != nil {
		return nil, err
	}
	manifest, err := c.loadManifest(ctx, batchID)
	if err != nil {
		return nil, err
	}
	if err := c.cancelVertexBatchJob(ctx, manifest.Location, manifest.JobName); err != nil {
		return nil, err
	}

	job, err := c.getVertexBatchJob(ctx, manifest.Location, manifest.JobName)
	if err != nil {
		return nil, err
	}

	now := c.now()
	respObj := buildAnthropicBatchResponse(manifest, job, now)
	// If Vertex has not yet reflected the cancellation state on the immediate follow-up GET,
	// report "canceling" as expected by Anthropic batch callers.
	if respObj.ProcessingStatus == "in_progress" {
		respObj.ProcessingStatus = "canceling"
		if respObj.CancelInitiatedAt == nil {
			ts := now.Format(time.RFC3339)
			respObj.CancelInitiatedAt = &ts
		}
	}
	return json.Marshal(respObj)
}

// DeleteMessageBatch deletes all GCS objects under batches/{batchID}/ and returns
// Anthropic's deleted-batch confirmation JSON.
func (c *VertexBatchClient) DeleteMessageBatch(ctx context.Context, batchID string, _ string) ([]byte, error) {
	if err := validateBatchID(batchID); err != nil {
		return nil, err
	}

	objects, err := c.gcsListObjects(ctx, batchPrefix(batchID))
	if err != nil {
		return nil, err
	}
	if len(objects) == 0 {
		return nil, notFoundError(fmt.Sprintf("message batch not found: %s", batchID))
	}

	for _, name := range objects {
		if err := c.gcsDeleteObject(ctx, name); err != nil {
			return nil, err
		}
	}

	return json.Marshal(anthropicDeletedBatch{
		ID:   batchID,
		Type: "message_batch_deleted",
	})
}

// GetMessageBatchResults streams normalized Anthropic Message Batch result JSONL lines
// from GCS output shards for either Claude-on-Vertex or Gemini-on-Vertex jobs, and
// triggers the atomic single-billing callback once if not already billed.
func (c *VertexBatchClient) GetMessageBatchResults(ctx context.Context, batchID string, _ string) (io.ReadCloser, error) {
	if err := validateBatchID(batchID); err != nil {
		return nil, err
	}
	manifest, err := c.loadManifest(ctx, batchID)
	if err != nil {
		return nil, err
	}

	outputObjects, err := c.listPredictionObjects(ctx, batchID)
	if err != nil {
		return nil, err
	}

	if len(outputObjects) == 0 {
		job, jobErr := c.getVertexBatchJob(ctx, manifest.Location, manifest.JobName)
		if jobErr != nil {
			return nil, jobErr
		}
		if mapVertexStateToAnthropic(job.State) != "ended" {
			return nil, notFoundError(fmt.Sprintf("message batch results are not yet available: %s", batchID))
		}
		if c.cfg.OnBatchCompleted != nil && isVertexBillingEligibleState(job.State) {
			c.maybeBillCompletedBatch(ctx, manifest, job, nil)
		}
		synthetic := buildSyntheticTerminalResults(manifest, job)
		return io.NopCloser(bytes.NewReader(synthetic)), nil
	}

	// Open the first shard synchronously so auth/404/5xx GCS errors surface immediately.
	firstShard, err := c.gcsOpenObject(ctx, outputObjects[0])
	if err != nil {
		return nil, err
	}

	pr, pw := io.Pipe()
	go func() {
		var closeErr error
		defer func() {
			_ = pw.CloseWithError(closeErr)
		}()

		summary := BatchBillingSummary{
			BatchID:      manifest.BatchID,
			JobName:      manifest.JobName,
			Model:        manifest.Model,
			Kind:         manifest.Kind,
			Location:     manifest.Location,
			State:        "JOB_STATE_SUCCEEDED",
			RequestCount: manifest.RequestCount,
			CompletedAt:  c.now(),
		}

		streamShard := func(rc io.ReadCloser) error {
			defer provider.DrainAndClose(rc)
			reader := bufio.NewReaderSize(rc, 64*1024)
			for {
				line, readErr := reader.ReadBytes('\n')
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					outLine, rowUsage := normalizeVertexOutputLine(manifest, trimmed)
					accumulateSummary(&summary, rowUsage)
					if _, wErr := pw.Write(outLine); wErr != nil {
						return wErr
					}
					if _, wErr := pw.Write([]byte("\n")); wErr != nil {
						return wErr
					}
				}
				if readErr != nil {
					if errors.Is(readErr, io.EOF) {
						return nil
					}
					return readErr
				}
			}
		}

		if err := streamShard(firstShard); err != nil {
			closeErr = err
			return
		}

		for _, objName := range outputObjects[1:] {
			rc, openErr := c.gcsOpenObject(ctx, objName)
			if openErr != nil {
				closeErr = openErr
				return
			}
			if err := streamShard(rc); err != nil {
				closeErr = err
				return
			}
		}

		if c.cfg.OnBatchCompleted != nil {
			c.maybeBillCompletedBatch(ctx, manifest, nil, &summary)
		}
	}()

	return pr, nil
}

func (c *VertexBatchClient) listPredictionObjects(ctx context.Context, batchID string) ([]string, error) {
	all, err := c.gcsListObjects(ctx, batchOutputPrefix(batchID))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(all))
	for _, name := range all {
		if strings.HasSuffix(name, "/") {
			continue
		}
		base := path.Base(name)
		if strings.HasPrefix(base, "prediction.errors_stats") {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

func buildSyntheticTerminalResults(manifest *batchManifest, job *vertexBatchJob) []byte {
	state := ""
	if job != nil {
		state = strings.ToUpper(strings.TrimSpace(job.State))
	}
	var resultType string
	var errMsg string
	switch state {
	case "JOB_STATE_CANCELLED":
		resultType = "canceled"
	case "JOB_STATE_EXPIRED":
		resultType = "expired"
	case "JOB_STATE_FAILED":
		resultType = "errored"
		if job != nil && job.Error != nil && strings.TrimSpace(job.Error.Message) != "" {
			errMsg = strings.TrimSpace(job.Error.Message)
		} else {
			errMsg = "Vertex AI batch prediction job failed"
		}
	default:
		return nil
	}

	var buf bytes.Buffer
	for _, cid := range manifest.CustomIDs {
		var row []byte
		if resultType == "errored" {
			row = marshalErroredBatchResult(cid, "api_error", errMsg)
		} else {
			row, _ = json.Marshal(map[string]any{
				"custom_id": cid,
				"result": map[string]any{
					"type": resultType,
				},
			})
		}
		buf.Write(row)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// --- Atomic Single-Billing via GCS ifGenerationMatch=0 ---

func (c *VertexBatchClient) maybeBillCompletedBatch(ctx context.Context, manifest *batchManifest, job *vertexBatchJob, precomputed *BatchBillingSummary) {
	if c.cfg.OnBatchCompleted == nil {
		return
	}

	billedObj := batchBilledObject(manifest.BatchID)
	// Fast-path: skip scanning output shards when already billed.
	exists, err := c.gcsObjectExists(ctx, billedObj)
	if err != nil || exists {
		return
	}

	var summary BatchBillingSummary
	if precomputed != nil {
		summary = *precomputed
	} else {
		summary = c.computeBillingSummaryFromGCS(ctx, manifest, job)
	}
	if summary.CompletedAt.IsZero() {
		summary.CompletedAt = c.now()
	}

	markerPayload, err := json.Marshal(summary)
	if err != nil {
		return
	}

	created, err := c.gcsUploadObject(ctx, billedObj, "application/json", markerPayload, true)
	if err != nil || !created {
		// Fail closed on GCS error or 412 Precondition Failed (another pod already billed).
		return
	}
	c.cfg.OnBatchCompleted(ctx, summary)
}

func (c *VertexBatchClient) computeBillingSummaryFromGCS(ctx context.Context, manifest *batchManifest, job *vertexBatchJob) BatchBillingSummary {
	state := "JOB_STATE_SUCCEEDED"
	completedAt := c.now()
	if job != nil {
		if s := strings.ToUpper(strings.TrimSpace(job.State)); s != "" {
			state = s
		}
		if job.EndTime != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, job.EndTime); err == nil {
				completedAt = parsed.UTC()
			}
		}
	}

	summary := BatchBillingSummary{
		BatchID:      manifest.BatchID,
		JobName:      manifest.JobName,
		Model:        manifest.Model,
		Kind:         manifest.Kind,
		Location:     manifest.Location,
		State:        state,
		RequestCount: manifest.RequestCount,
		CompletedAt:  completedAt,
	}

	outputObjects, err := c.listPredictionObjects(ctx, manifest.BatchID)
	if err == nil && len(outputObjects) > 0 {
		for _, objName := range outputObjects {
			rc, openErr := c.gcsOpenObject(ctx, objName)
			if openErr != nil {
				continue
			}
			reader := bufio.NewReaderSize(rc, 64*1024)
			for {
				line, readErr := reader.ReadBytes('\n')
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					_, rowUsage := normalizeVertexOutputLine(manifest, trimmed)
					accumulateSummary(&summary, rowUsage)
				}
				if readErr != nil {
					break
				}
			}
			provider.DrainAndClose(rc)
		}
		return summary
	}

	// Fallback when output files are not present yet in GCS: populate counts from Vertex stats.
	if job != nil && job.CompletionStats != nil {
		summary.SucceededCount = int(job.CompletionStats.SuccessfulCount)
		summary.ErroredCount = int(job.CompletionStats.FailedCount)
	} else if state == "JOB_STATE_SUCCEEDED" {
		summary.SucceededCount = manifest.RequestCount
	}
	return summary
}

type rowUsageDelta struct {
	succeeded                bool
	errored                  bool
	inputTokens              int64
	outputTokens             int64
	cacheCreationInputTokens int64
	cacheReadInputTokens     int64
	reasoningTokens          int64
	totalTokens              int64
}

func accumulateSummary(summary *BatchBillingSummary, delta rowUsageDelta) {
	if delta.succeeded {
		summary.SucceededCount++
	}
	if delta.errored {
		summary.ErroredCount++
	}
	summary.InputTokens += delta.inputTokens
	summary.OutputTokens += delta.outputTokens
	summary.CacheCreationInputTokens += delta.cacheCreationInputTokens
	summary.CacheReadInputTokens += delta.cacheReadInputTokens
	summary.ReasoningTokens += delta.reasoningTokens
	summary.TotalTokens += delta.totalTokens
}

// --- Claude Input JSONL Builder ---

func buildClaudeBatchJSONLRow(customID string, params map[string]json.RawMessage) ([]byte, error) {
	cloned := make(map[string]json.RawMessage, len(params)+1)
	for k, v := range params {
		if k == "model" || k == "stream" {
			continue
		}
		cloned[k] = v
	}

	rawMsgs, hasMsgs := cloned["messages"]
	if !hasMsgs {
		return nil, fmt.Errorf("params.messages is required")
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil || len(msgs) == 0 {
		return nil, fmt.Errorf("params.messages must be a non-empty array")
	}

	versionJSON, _ := json.Marshal(VertexAnthropicVersion)
	cloned["anthropic_version"] = versionJSON

	return json.Marshal(struct {
		CustomID string                     `json:"custom_id"`
		Request  map[string]json.RawMessage `json:"request"`
	}{
		CustomID: customID,
		Request:  cloned,
	})
}

// --- Gemini Input JSONL Builder (supports BOTH OpenAI & Anthropic params) ---

type geminiBatchRequest struct {
	Contents          []geminiBatchContent         `json:"contents"`
	SystemInstruction *geminiBatchContent          `json:"systemInstruction,omitempty"`
	GenerationConfig  *geminiBatchGenerationConfig `json:"generationConfig,omitempty"`
	Tools             []geminiBatchTool            `json:"tools,omitempty"`
	ToolConfig        *geminiBatchToolConfig       `json:"toolConfig,omitempty"`
	SafetySettings    []geminiBatchSafetySetting   `json:"safetySettings,omitempty"`
}

type geminiBatchContent struct {
	Role  string            `json:"role,omitempty"`
	Parts []geminiBatchPart `json:"parts"`
}

type geminiBatchPart struct {
	Text             string                       `json:"text,omitempty"`
	Thought          bool                         `json:"thought,omitempty"`
	ThoughtSignature string                       `json:"thoughtSignature,omitempty"`
	InlineData       *geminiBatchInlineData       `json:"inlineData,omitempty"`
	FileData         *geminiBatchFileData         `json:"fileData,omitempty"`
	FunctionCall     *geminiBatchFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiBatchFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiBatchInlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiBatchFileData struct {
	MIMEType string `json:"mimeType,omitempty"`
	FileURI  string `json:"fileUri"`
}

type geminiBatchFunctionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type geminiBatchFunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiBatchGenerationConfig struct {
	Temperature        *float64                   `json:"temperature,omitempty"`
	TopP               *float64                   `json:"topP,omitempty"`
	TopK               *int32                     `json:"topK,omitempty"`
	Seed               *int32                     `json:"seed,omitempty"`
	PresencePenalty    *float64                   `json:"presencePenalty,omitempty"`
	FrequencyPenalty   *float64                   `json:"frequencyPenalty,omitempty"`
	CandidateCount     *int32                     `json:"candidateCount,omitempty"`
	MaxOutputTokens    *int32                     `json:"maxOutputTokens,omitempty"`
	StopSequences      []string                   `json:"stopSequences,omitempty"`
	ResponseMIMEType   string                     `json:"responseMimeType,omitempty"`
	ResponseJSONSchema map[string]any             `json:"responseJsonSchema,omitempty"`
	ThinkingConfig     *geminiBatchThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiBatchThinkingConfig struct {
	IncludeThoughts bool   `json:"includeThoughts"`
	ThinkingBudget  *int32 `json:"thinkingBudget,omitempty"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
}

type geminiBatchTool struct {
	FunctionDeclarations []geminiBatchFuncDecl `json:"functionDeclarations,omitempty"`
}

type geminiBatchFuncDecl struct {
	Name                 string         `json:"name"`
	Description          string         `json:"description,omitempty"`
	ParametersJSONSchema map[string]any `json:"parametersJsonSchema,omitempty"`
}

type geminiBatchToolConfig struct {
	FunctionCallingConfig *geminiBatchFuncCallingConfig `json:"functionCallingConfig,omitempty"`
}

type geminiBatchFuncCallingConfig struct {
	Mode                 string   `json:"mode,omitempty"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

type geminiBatchSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
	Method    string `json:"method,omitempty"`
}

type dualBatchParams struct {
	Model               string                     `json:"model"`
	System              json.RawMessage            `json:"system,omitempty"`
	Messages            []dualBatchMessage         `json:"messages,omitempty"`
	Contents            []geminiBatchContent       `json:"contents,omitempty"`
	SystemInstruction   *geminiBatchContent        `json:"systemInstruction,omitempty"`
	MaxTokens           *int32                     `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int32                     `json:"max_completion_tokens,omitempty"`
	MaxOutputTokens     *int32                     `json:"max_output_tokens,omitempty"`
	Temperature         *float64                   `json:"temperature,omitempty"`
	TopP                *float64                   `json:"top_p,omitempty"`
	TopK                *int32                     `json:"top_k,omitempty"`
	Seed                *int32                     `json:"seed,omitempty"`
	PresencePenalty     *float64                   `json:"presence_penalty,omitempty"`
	FrequencyPenalty    *float64                   `json:"frequency_penalty,omitempty"`
	N                   *int32                     `json:"n,omitempty"`
	Stop                json.RawMessage            `json:"stop,omitempty"`
	StopSequences       []string                   `json:"stop_sequences,omitempty"`
	ResponseFormat      *dualBatchResponseFormat   `json:"response_format,omitempty"`
	OutputConfig        *dualBatchOutputConfig     `json:"output_config,omitempty"`
	Thinking            *dualBatchThinking         `json:"thinking,omitempty"`
	ReasoningEffort     *string                    `json:"reasoning_effort,omitempty"`
	Tools               []json.RawMessage          `json:"tools,omitempty"`
	ToolChoice          json.RawMessage            `json:"tool_choice,omitempty"`
	SafetySettings      []geminiBatchSafetySetting `json:"safety_settings,omitempty"`
}

type dualBatchMessage struct {
	Role       string              `json:"role"`
	Content    json.RawMessage     `json:"content"`
	Name       string              `json:"name,omitempty"`
	ToolCallID string              `json:"tool_call_id,omitempty"`
	ToolCalls  []dualBatchToolCall `json:"tool_calls,omitempty"`
}

type dualBatchToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function *struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function,omitempty"`
}

type dualBatchResponseFormat struct {
	Type       string `json:"type"`
	JSONSchema *struct {
		Name   string         `json:"name,omitempty"`
		Schema map[string]any `json:"schema,omitempty"`
	} `json:"json_schema,omitempty"`
}

type dualBatchOutputConfig struct {
	Effort string `json:"effort,omitempty"`
	Format *struct {
		Type   string         `json:"type"`
		Schema map[string]any `json:"schema,omitempty"`
	} `json:"format,omitempty"`
}

type dualBatchThinking struct {
	Type            string `json:"type,omitempty"`
	BudgetTokens    *int32 `json:"budget_tokens,omitempty"`
	IncludeThoughts *bool  `json:"include_thoughts,omitempty"`
	ThinkingLevel   string `json:"thinking_level,omitempty"`
}

func buildGeminiBatchJSONLRow(customID string, resolvedModel string, rawParams json.RawMessage) ([]byte, error) {
	var params dualBatchParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid Gemini batch params: %w", err)
	}

	req := geminiBatchRequest{
		SafetySettings: params.SafetySettings,
	}

	var sysParts []geminiBatchPart
	if params.SystemInstruction != nil && len(params.SystemInstruction.Parts) > 0 {
		sysParts = append(sysParts, params.SystemInstruction.Parts...)
	}
	if len(bytes.TrimSpace(params.System)) > 0 && !bytes.Equal(bytes.TrimSpace(params.System), []byte("null")) {
		extracted, err := parseSystemParts(params.System)
		if err != nil {
			return nil, err
		}
		sysParts = append(sysParts, extracted...)
	}

	if len(params.Messages) > 0 {
		toolNameByID := make(map[string]string)
		prevWasToolResp := false
		for idx, msg := range params.Messages {
			role := strings.ToLower(strings.TrimSpace(msg.Role))
			if role == "" {
				return nil, fmt.Errorf("messages[%d].role is required", idx)
			}
			if isSystemRole(role) {
				parts, err := parseContentToGeminiParts(msg.Content, toolNameByID)
				if err != nil {
					return nil, fmt.Errorf("messages[%d]: %w", idx, err)
				}
				sysParts = append(sysParts, parts...)
				continue
			}

			for _, tc := range msg.ToolCalls {
				if tc.ID != "" && tc.Function != nil && tc.Function.Name != "" {
					toolNameByID[tc.ID] = tc.Function.Name
				}
			}

			if isToolResponseRole(role) {
				parts, err := buildToolResponseParts(msg, toolNameByID)
				if err != nil {
					return nil, fmt.Errorf("messages[%d]: %w", idx, err)
				}
				if prevWasToolResp && len(req.Contents) > 0 {
					req.Contents[len(req.Contents)-1].Parts = append(req.Contents[len(req.Contents)-1].Parts, parts...)
				} else {
					req.Contents = append(req.Contents, geminiBatchContent{
						Role:  "user",
						Parts: parts,
					})
				}
				prevWasToolResp = true
				continue
			}

			parts, err := parseContentToGeminiParts(msg.Content, toolNameByID)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", idx, err)
			}
			for _, tc := range msg.ToolCalls {
				if tc.Function == nil {
					continue
				}
				args := parseJSONObjectOrEmpty(tc.Function.Arguments)
				parts = append(parts, geminiBatchPart{
					FunctionCall: &geminiBatchFunctionCall{
						ID:   tc.ID,
						Name: tc.Function.Name,
						Args: args,
					},
				})
			}
			if len(parts) == 0 {
				return nil, fmt.Errorf("messages[%d] must contain content or tool_calls", idx)
			}

			geminiRole := "user"
			if role == "assistant" || role == "model" {
				geminiRole = "model"
			}
			req.Contents = append(req.Contents, geminiBatchContent{
				Role:  geminiRole,
				Parts: parts,
			})
			prevWasToolResp = false
		}
	} else if len(params.Contents) > 0 {
		req.Contents = params.Contents
	}

	if len(req.Contents) == 0 {
		return nil, fmt.Errorf("at least one non-system message is required")
	}

	if len(sysParts) > 0 {
		req.SystemInstruction = &geminiBatchContent{Parts: sysParts}
	}

	genCfg, err := buildGeminiGenerationConfig(resolvedModel, &params)
	if err != nil {
		return nil, err
	}
	req.GenerationConfig = genCfg

	if len(params.Tools) > 0 {
		tools, err := parseGeminiBatchTools(params.Tools)
		if err != nil {
			return nil, err
		}
		req.Tools = tools
	}
	if len(bytes.TrimSpace(params.ToolChoice)) > 0 && !bytes.Equal(bytes.TrimSpace(params.ToolChoice), []byte("null")) {
		tc, err := parseGeminiBatchToolChoice(params.ToolChoice)
		if err != nil {
			return nil, err
		}
		req.ToolConfig = tc
	}

	return json.Marshal(struct {
		CustomID string             `json:"custom_id"`
		Request  geminiBatchRequest `json:"request"`
	}{
		CustomID: customID,
		Request:  req,
	})
}

func parseSystemParts(raw json.RawMessage) ([]geminiBatchPart, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, fmt.Errorf("invalid system string: %w", err)
		}
		if text == "" {
			return nil, nil
		}
		return []geminiBatchPart{{Text: text}}, nil
	case '[':
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return nil, fmt.Errorf("invalid system blocks: %w", err)
		}
		parts := make([]geminiBatchPart, 0, len(blocks))
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, geminiBatchPart{Text: b.Text})
			}
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("system must be a string or an array of content blocks")
	}
}

func parseContentToGeminiParts(raw json.RawMessage, toolNameByID map[string]string) ([]geminiBatchPart, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, fmt.Errorf("invalid string content: %w", err)
		}
		return []geminiBatchPart{{Text: text}}, nil
	case '[':
		var rawBlocks []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawBlocks); err != nil {
			return nil, fmt.Errorf("invalid content array: %w", err)
		}
		parts := make([]geminiBatchPart, 0, len(rawBlocks))
		for _, rb := range rawBlocks {
			part, err := convertContentBlockToGeminiPart(rb, toolNameByID)
			if err != nil {
				return nil, err
			}
			if part != nil {
				parts = append(parts, *part)
			}
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("message content must be a string or an array of parts")
	}
}

func convertContentBlockToGeminiPart(raw json.RawMessage, toolNameByID map[string]string) (*geminiBatchPart, error) {
	var block struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url,omitempty"`
		Source *struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
		} `json:"source,omitempty"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     map[string]any  `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		return nil, fmt.Errorf("invalid content block: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(block.Type)) {
	case "", "text", "input_text", "output_text":
		return &geminiBatchPart{Text: block.Text}, nil
	case "thinking", "thought":
		t := block.Thinking
		if t == "" {
			t = block.Text
		}
		return &geminiBatchPart{Text: t, Thought: true}, nil
	case "image_url":
		if block.ImageURL == nil || strings.TrimSpace(block.ImageURL.URL) == "" {
			return nil, fmt.Errorf("image_url block requires image_url.url")
		}
		return convertMediaURIToGeminiPart(block.ImageURL.URL)
	case "image", "document":
		if block.Source == nil {
			return nil, fmt.Errorf("%s block requires source", block.Type)
		}
		switch strings.ToLower(strings.TrimSpace(block.Source.Type)) {
		case "base64":
			if strings.TrimSpace(block.Source.Data) == "" || strings.TrimSpace(block.Source.MediaType) == "" {
				return nil, fmt.Errorf("%s base64 source requires media_type and data", block.Type)
			}
			return &geminiBatchPart{
				InlineData: &geminiBatchInlineData{
					MIMEType: strings.TrimSpace(block.Source.MediaType),
					Data:     strings.TrimSpace(block.Source.Data),
				},
			}, nil
		case "url":
			return convertMediaURIToGeminiPart(block.Source.URL)
		case "text":
			return &geminiBatchPart{Text: block.Source.Data}, nil
		default:
			return nil, fmt.Errorf("unsupported %s source type: %q", block.Type, block.Source.Type)
		}
	case "tool_use":
		if block.ID != "" && block.Name != "" {
			toolNameByID[block.ID] = block.Name
		}
		args := block.Input
		if args == nil {
			args = map[string]any{}
		}
		return &geminiBatchPart{
			FunctionCall: &geminiBatchFunctionCall{
				ID:   block.ID,
				Name: block.Name,
				Args: args,
			},
		}, nil
	case "tool_result":
		name := toolNameByID[block.ToolUseID]
		if name == "" {
			name = block.Name
		}
		if name == "" {
			name = block.ToolUseID
		}
		payloadText := extractRawContentText(block.Content)
		return &geminiBatchPart{
			FunctionResponse: &geminiBatchFunctionResponse{
				ID:       block.ToolUseID,
				Name:     name,
				Response: parseToolResponsePayload(payloadText),
			},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported content block type: %q", block.Type)
	}
}

func convertMediaURIToGeminiPart(rawURI string) (*geminiBatchPart, error) {
	trimmed := strings.TrimSpace(rawURI)
	if isGeminiFileURI(trimmed) {
		return &geminiBatchPart{
			FileData: &geminiBatchFileData{
				MIMEType: inferMimeTypeFromURI(trimmed),
				FileURI:  trimmed,
			},
		}, nil
	}
	if isDataURI(trimmed) {
		mimeType, data, err := parseInlineDataURI(context.Background(), trimmed)
		if err != nil {
			return nil, err
		}
		return &geminiBatchPart{
			InlineData: &geminiBatchInlineData{
				MIMEType: mimeType,
				Data:     base64.StdEncoding.EncodeToString(data),
			},
		}, nil
	}
	return nil, fmt.Errorf("batch media URI must be a gs:// URI or data: URI")
}

func buildToolResponseParts(msg dualBatchMessage, toolNameByID map[string]string) ([]geminiBatchPart, error) {
	name := strings.TrimSpace(msg.Name)
	if name == "" && msg.ToolCallID != "" {
		name = toolNameByID[msg.ToolCallID]
	}
	if name == "" {
		name = msg.ToolCallID
	}
	if name == "" {
		return nil, fmt.Errorf("tool message requires tool_call_id or name")
	}
	payloadText := extractRawContentText(msg.Content)
	return []geminiBatchPart{
		{
			FunctionResponse: &geminiBatchFunctionResponse{
				ID:       msg.ToolCallID,
				Name:     name,
				Response: parseToolResponsePayload(payloadText),
			},
		},
	}, nil
}

func extractRawContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
	}
	if trimmed[0] == '[' {
		var blocks []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(trimmed, &blocks) == nil {
			var sb strings.Builder
			for _, b := range blocks {
				sb.WriteString(b.Text)
			}
			return sb.String()
		}
	}
	return string(trimmed)
}

func parseJSONObjectOrEmpty(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(trimmed), &out); err == nil && out != nil {
		return out
	}
	return map[string]any{"input": trimmed}
}

func parseStopSequences(rawStop json.RawMessage, anthropicStops []string) ([]string, error) {
	var stops []string
	trimmed := bytes.TrimSpace(rawStop)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		switch trimmed[0] {
		case '"':
			var single string
			if err := json.Unmarshal(trimmed, &single); err != nil {
				return nil, fmt.Errorf("invalid stop string: %w", err)
			}
			if single != "" {
				stops = append(stops, single)
			}
		case '[':
			var many []string
			if err := json.Unmarshal(trimmed, &many); err != nil {
				return nil, fmt.Errorf("invalid stop array: %w", err)
			}
			stops = append(stops, many...)
		default:
			return nil, fmt.Errorf("stop must be a string or an array of strings")
		}
	}
	if len(anthropicStops) > 0 {
		stops = append(stops, anthropicStops...)
	}
	return stops, nil
}

func buildGeminiGenerationConfig(resolvedModel string, params *dualBatchParams) (*geminiBatchGenerationConfig, error) {
	cfg := &geminiBatchGenerationConfig{}
	hasField := false

	if params.Temperature != nil {
		cfg.Temperature = params.Temperature
		hasField = true
	}
	if params.TopP != nil {
		cfg.TopP = params.TopP
		hasField = true
	}
	if params.TopK != nil {
		cfg.TopK = params.TopK
		hasField = true
	}
	if params.Seed != nil {
		cfg.Seed = params.Seed
		hasField = true
	}
	if params.PresencePenalty != nil {
		cfg.PresencePenalty = params.PresencePenalty
		hasField = true
	}
	if params.FrequencyPenalty != nil {
		cfg.FrequencyPenalty = params.FrequencyPenalty
		hasField = true
	}
	if params.N != nil {
		if *params.N < 1 || *params.N > 8 {
			return nil, fmt.Errorf("n must be between 1 and 8")
		}
		cfg.CandidateCount = params.N
		hasField = true
	}

	switch {
	case params.MaxOutputTokens != nil:
		cfg.MaxOutputTokens = params.MaxOutputTokens
		hasField = true
	case params.MaxCompletionTokens != nil:
		cfg.MaxOutputTokens = params.MaxCompletionTokens
		hasField = true
	case params.MaxTokens != nil:
		cfg.MaxOutputTokens = params.MaxTokens
		hasField = true
	}

	stops, err := parseStopSequences(params.Stop, params.StopSequences)
	if err != nil {
		return nil, err
	}
	if len(stops) > 0 {
		cfg.StopSequences = stops
		hasField = true
	}

	if params.ResponseFormat != nil {
		switch strings.ToLower(strings.TrimSpace(params.ResponseFormat.Type)) {
		case "json_object":
			cfg.ResponseMIMEType = "application/json"
			hasField = true
		case "json_schema":
			if params.ResponseFormat.JSONSchema == nil {
				return nil, fmt.Errorf("missing json_schema in response_format")
			}
			cfg.ResponseMIMEType = "application/json"
			if params.ResponseFormat.JSONSchema.Schema != nil {
				cfg.ResponseJSONSchema = params.ResponseFormat.JSONSchema.Schema
			}
			hasField = true
		case "text", "plain_text":
			cfg.ResponseMIMEType = "text/plain"
			hasField = true
		default:
			return nil, fmt.Errorf("unsupported response_format type: %q", params.ResponseFormat.Type)
		}
	} else if params.OutputConfig != nil && params.OutputConfig.Format != nil {
		switch strings.ToLower(strings.TrimSpace(params.OutputConfig.Format.Type)) {
		case "json_schema":
			cfg.ResponseMIMEType = "application/json"
			if params.OutputConfig.Format.Schema != nil {
				cfg.ResponseJSONSchema = params.OutputConfig.Format.Schema
			}
			hasField = true
		case "json_object":
			cfg.ResponseMIMEType = "application/json"
			hasField = true
		}
	}

	if tc := buildGeminiBatchThinkingConfig(resolvedModel, params.Thinking, params.ReasoningEffort); tc != nil {
		cfg.ThinkingConfig = tc
		hasField = true
	}

	if !hasField {
		return nil, nil
	}
	return cfg, nil
}

func buildGeminiBatchThinkingConfig(model string, thinking *dualBatchThinking, reasoningEffort *string) *geminiBatchThinkingConfig {
	if thinking != nil {
		t := strings.ToLower(strings.TrimSpace(thinking.Type))
		if t == "disabled" {
			zero := int32(0)
			return &geminiBatchThinkingConfig{
				IncludeThoughts: false,
				ThinkingBudget:  &zero,
			}
		}
		include := true
		if thinking.IncludeThoughts != nil {
			include = *thinking.IncludeThoughts
		}
		if level, ok := parseGeminiThinkingLevel(thinking.ThinkingLevel); ok {
			return &geminiBatchThinkingConfig{
				IncludeThoughts: include,
				ThinkingLevel:   string(level),
			}
		}
		if t == "enabled" || t == "adaptive" || thinking.BudgetTokens != nil || thinking.IncludeThoughts != nil {
			tc := &geminiBatchThinkingConfig{IncludeThoughts: include}
			if thinking.BudgetTokens != nil && *thinking.BudgetTokens > 0 {
				b := *thinking.BudgetTokens
				tc.ThinkingBudget = &b
			}
			return tc
		}
	}

	if reasoningEffort != nil {
		effort := strings.ToLower(strings.TrimSpace(*reasoningEffort))
		if usesGeminiThinkingLevel(model) {
			if effort == "none" {
				return &geminiBatchThinkingConfig{IncludeThoughts: false, ThinkingLevel: "MINIMAL"}
			}
			if level, ok := parseGeminiThinkingLevel(effort); ok {
				return &geminiBatchThinkingConfig{IncludeThoughts: true, ThinkingLevel: string(level)}
			}
			return nil
		}
		var budget int32
		switch effort {
		case "none":
			return &geminiBatchThinkingConfig{IncludeThoughts: false}
		case "minimal":
			budget = 512
		case "low":
			budget = 1024
		case "medium":
			budget = 8192
		case "high":
			budget = 24576
		case "xhigh":
			budget = 32768
		default:
			return nil
		}
		return &geminiBatchThinkingConfig{
			IncludeThoughts: true,
			ThinkingBudget:  &budget,
		}
	}
	return nil
}

func parseGeminiBatchTools(rawTools []json.RawMessage) ([]geminiBatchTool, error) {
	decls := make([]geminiBatchFuncDecl, 0, len(rawTools))
	for i, rt := range rawTools {
		var tool struct {
			Type        string         `json:"type"`
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"input_schema"`
			Function    *struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				Parameters  map[string]any `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(rt, &tool); err != nil {
			return nil, fmt.Errorf("invalid tools[%d]: %w", i, err)
		}
		if tool.Function != nil {
			if strings.TrimSpace(tool.Function.Name) == "" {
				return nil, fmt.Errorf("tools[%d].function.name is required", i)
			}
			decls = append(decls, geminiBatchFuncDecl{
				Name:                 tool.Function.Name,
				Description:          tool.Function.Description,
				ParametersJSONSchema: tool.Function.Parameters,
			})
			continue
		}
		if strings.TrimSpace(tool.Name) != "" {
			decls = append(decls, geminiBatchFuncDecl{
				Name:                 tool.Name,
				Description:          tool.Description,
				ParametersJSONSchema: tool.InputSchema,
			})
			continue
		}
		return nil, fmt.Errorf("unsupported tool definition at tools[%d]", i)
	}
	if len(decls) == 0 {
		return nil, nil
	}
	return []geminiBatchTool{{FunctionDeclarations: decls}}, nil
}

func parseGeminiBatchToolChoice(raw json.RawMessage) (*geminiBatchToolConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, fmt.Errorf("invalid tool_choice string: %w", err)
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "auto":
			return &geminiBatchToolConfig{FunctionCallingConfig: &geminiBatchFuncCallingConfig{Mode: "AUTO"}}, nil
		case "required", "any":
			return &geminiBatchToolConfig{FunctionCallingConfig: &geminiBatchFuncCallingConfig{Mode: "ANY"}}, nil
		case "none":
			return &geminiBatchToolConfig{FunctionCallingConfig: &geminiBatchFuncCallingConfig{Mode: "NONE"}}, nil
		default:
			return nil, fmt.Errorf("unsupported tool_choice: %q", s)
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("invalid tool_choice object: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(obj.Type)) {
	case "auto":
		return &geminiBatchToolConfig{FunctionCallingConfig: &geminiBatchFuncCallingConfig{Mode: "AUTO"}}, nil
	case "any", "required":
		return &geminiBatchToolConfig{FunctionCallingConfig: &geminiBatchFuncCallingConfig{Mode: "ANY"}}, nil
	case "none":
		return &geminiBatchToolConfig{FunctionCallingConfig: &geminiBatchFuncCallingConfig{Mode: "NONE"}}, nil
	case "tool", "function":
		fnName := strings.TrimSpace(obj.Name)
		if obj.Function != nil && strings.TrimSpace(obj.Function.Name) != "" {
			fnName = strings.TrimSpace(obj.Function.Name)
		}
		if fnName == "" {
			return nil, fmt.Errorf("tool_choice requires function name")
		}
		return &geminiBatchToolConfig{
			FunctionCallingConfig: &geminiBatchFuncCallingConfig{
				Mode:                 "ANY",
				AllowedFunctionNames: []string{fnName},
			},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported tool_choice type: %q", obj.Type)
	}
}

// --- Output JSONL Normalization (Claude + Gemini -> Anthropic Batch Result Envelope) ---

type vertexOutputRow struct {
	CustomID string          `json:"custom_id"`
	Key      string          `json:"key,omitempty"`
	Status   json.RawMessage `json:"status,omitempty"`
	Error    json.RawMessage `json:"error,omitempty"`
	Response json.RawMessage `json:"response,omitempty"`
}

func normalizeVertexOutputLine(manifest *batchManifest, line []byte) ([]byte, rowUsageDelta) {
	var row vertexOutputRow
	if err := json.Unmarshal(line, &row); err != nil {
		return marshalErroredBatchResult("", "api_error", "malformed Vertex batch output row"), rowUsageDelta{errored: true}
	}

	customID := strings.TrimSpace(row.CustomID)
	if customID == "" {
		customID = strings.TrimSpace(row.Key)
	}

	if errType, errMsg, hasErr := extractVertexRowError(row.Status, row.Error); hasErr {
		return marshalErroredBatchResult(customID, errType, errMsg), rowUsageDelta{errored: true}
	}

	trimmedResp := bytes.TrimSpace(row.Response)
	if len(trimmedResp) == 0 || bytes.Equal(trimmedResp, []byte("null")) {
		return marshalErroredBatchResult(customID, "api_error", "missing response in Vertex batch output row"), rowUsageDelta{errored: true}
	}

	if manifest.Kind == batchKindGemini {
		return normalizeGeminiOutputRow(customID, manifest.Model, trimmedResp)
	}
	return normalizeClaudeOutputRow(customID, manifest.Model, trimmedResp)
}

func extractVertexRowError(rawStatus, rawError json.RawMessage) (errType, errMsg string, hasErr bool) {
	if t, m, ok := parseVertexStatusField(rawStatus); ok {
		return t, m, true
	}
	if t, m, ok := parseVertexStatusField(rawError); ok {
		return t, m, true
	}
	return "", "", false
}

func parseVertexStatusField(raw json.RawMessage) (errType, errMsg string, hasErr bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			s = strings.TrimSpace(s)
			if s == "" || strings.EqualFold(s, "ok") {
				return "", "", false
			}
			return classifyAnthropicErrorType(s), s, true
		}
	}
	if trimmed[0] == '{' {
		var obj struct {
			Code    int    `json:"code"`
			Type    string `json:"type"`
			Status  string `json:"status"`
			Message string `json:"message"`
			Error   *struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			if obj.Error != nil && (obj.Error.Message != "" || obj.Error.Type != "" || obj.Error.Status != "") {
				msg := strings.TrimSpace(obj.Error.Message)
				if msg == "" {
					msg = strings.TrimSpace(obj.Error.Status)
				}
				et := strings.TrimSpace(obj.Error.Type)
				if et == "" {
					et = classifyAnthropicErrorType(obj.Error.Status + " " + msg)
				}
				return et, msg, true
			}
			if obj.Code == 0 && strings.TrimSpace(obj.Message) == "" && strings.TrimSpace(obj.Type) == "" && strings.TrimSpace(obj.Status) == "" {
				return "", "", false
			}
			msg := strings.TrimSpace(obj.Message)
			if msg == "" {
				msg = strings.TrimSpace(obj.Status)
			}
			if msg == "" {
				msg = fmt.Sprintf("Vertex AI batch row failed with code %d", obj.Code)
			}
			et := strings.TrimSpace(obj.Type)
			if et == "" {
				et = classifyAnthropicErrorType(obj.Status + " " + msg)
			}
			return et, msg, true
		}
	}
	return "api_error", strings.TrimSpace(string(trimmed)), true
}

func classifyAnthropicErrorType(detail string) string {
	lower := strings.ToLower(detail)
	switch {
	case strings.Contains(lower, "invalid_argument"), strings.Contains(lower, "invalidargument"), strings.Contains(lower, "invalid request"):
		return "invalid_request_error"
	case strings.Contains(lower, "resource_exhausted"), strings.Contains(lower, "quota"), strings.Contains(lower, "rate_limit"):
		return "rate_limit_error"
	case strings.Contains(lower, "permission_denied"), strings.Contains(lower, "unauthenticated"):
		return "permission_error"
	case strings.Contains(lower, "not_found"), strings.Contains(lower, "notfound"):
		return "not_found_error"
	case strings.Contains(lower, "overloaded"), strings.Contains(lower, "unavailable"):
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func marshalErroredBatchResult(customID, errType, errMsg string) []byte {
	if errType == "" {
		errType = "api_error"
	}
	if errMsg == "" {
		errMsg = "batch request failed"
	}
	out, _ := json.Marshal(map[string]any{
		"custom_id": customID,
		"result": map[string]any{
			"type": "errored",
			"error": map[string]any{
				"type": "error",
				"error": map[string]any{
					"type":    errType,
					"message": errMsg,
				},
			},
		},
	})
	return out
}

func normalizeClaudeOutputRow(customID, fallbackModel string, rawResp json.RawMessage) ([]byte, rowUsageDelta) {
	var probe struct {
		Type  string `json:"type"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
		Usage struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rawResp, &probe); err != nil {
		return marshalErroredBatchResult(customID, "api_error", "invalid Claude response payload"), rowUsageDelta{errored: true}
	}
	if probe.Type == "error" || probe.Error != nil {
		et := "api_error"
		msg := "Claude request failed"
		if probe.Error != nil {
			if probe.Error.Type != "" {
				et = probe.Error.Type
			}
			if probe.Error.Message != "" {
				msg = probe.Error.Message
			}
		}
		return marshalErroredBatchResult(customID, et, msg), rowUsageDelta{errored: true}
	}

	var msgObj map[string]any
	if err := json.Unmarshal(rawResp, &msgObj); err != nil || msgObj == nil {
		return marshalErroredBatchResult(customID, "api_error", "invalid Claude message object"), rowUsageDelta{errored: true}
	}
	if _, ok := msgObj["id"]; !ok || msgObj["id"] == "" {
		msgObj["id"] = "msg_vtx_" + customID
	}
	if _, ok := msgObj["type"]; !ok || msgObj["type"] == "" {
		msgObj["type"] = "message"
	}
	if _, ok := msgObj["role"]; !ok || msgObj["role"] == "" {
		msgObj["role"] = "assistant"
	}
	if _, ok := msgObj["model"]; !ok || msgObj["model"] == "" {
		msgObj["model"] = fallbackModel
	}
	if _, ok := msgObj["content"]; !ok || msgObj["content"] == nil {
		msgObj["content"] = []any{}
	}
	if _, ok := msgObj["stop_sequence"]; !ok {
		msgObj["stop_sequence"] = nil
	}

	out, _ := json.Marshal(map[string]any{
		"custom_id": customID,
		"result": map[string]any{
			"type":    "succeeded",
			"message": msgObj,
		},
	})

	total := probe.Usage.InputTokens + probe.Usage.OutputTokens + probe.Usage.CacheCreationInputTokens + probe.Usage.CacheReadInputTokens
	return out, rowUsageDelta{
		succeeded:                true,
		inputTokens:              probe.Usage.InputTokens,
		outputTokens:             probe.Usage.OutputTokens,
		cacheCreationInputTokens: probe.Usage.CacheCreationInputTokens,
		cacheReadInputTokens:     probe.Usage.CacheReadInputTokens,
		totalTokens:              total,
	}
}

type geminiOutputPayload struct {
	ResponseID     string                 `json:"responseId,omitempty"`
	ModelVersion   string                 `json:"modelVersion,omitempty"`
	Error          json.RawMessage        `json:"error,omitempty"`
	PromptFeedback *geminiPromptFeedback  `json:"promptFeedback,omitempty"`
	Candidates     []geminiOutputCand     `json:"candidates,omitempty"`
	UsageMetadata  *geminiOutputUsageMeta `json:"usageMetadata,omitempty"`
}

type geminiPromptFeedback struct {
	BlockReason string `json:"blockReason,omitempty"`
}

type geminiOutputCand struct {
	Content *struct {
		Role  string             `json:"role,omitempty"`
		Parts []geminiOutputPart `json:"parts,omitempty"`
	} `json:"content,omitempty"`
	FinishReason string `json:"finishReason,omitempty"`
}

type geminiOutputPart struct {
	Text             string `json:"text,omitempty"`
	Thought          bool   `json:"thought,omitempty"`
	ThoughtSignature string `json:"thoughtSignature,omitempty"`
	FunctionCall     *struct {
		ID   string         `json:"id,omitempty"`
		Name string         `json:"name"`
		Args map[string]any `json:"args,omitempty"`
	} `json:"functionCall,omitempty"`
	ExecutableCode *struct {
		Language string `json:"language,omitempty"`
		Code     string `json:"code,omitempty"`
	} `json:"executableCode,omitempty"`
	CodeExecutionResult *struct {
		Outcome string `json:"outcome,omitempty"`
		Output  string `json:"output,omitempty"`
	} `json:"codeExecutionResult,omitempty"`
}

type geminiOutputUsageMeta struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	TotalTokenCount         int64 `json:"totalTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
}

type batchNormalizedUsage struct {
	InputTokens          int64 `json:"input_tokens"`
	OutputTokens         int64 `json:"output_tokens"`
	CacheReadInputTokens int64 `json:"cache_read_input_tokens,omitempty"`
	// OpenAI-compatible usage aliases.
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens,omitempty"`
}

type batchNormalizedMessage struct {
	ID           string               `json:"id"`
	Type         string               `json:"type"`
	Role         string               `json:"role"`
	Model        string               `json:"model"`
	Content      []map[string]any     `json:"content"`
	StopReason   string               `json:"stop_reason"`
	StopSequence *string              `json:"stop_sequence"`
	Usage        batchNormalizedUsage `json:"usage"`
}

func normalizeGeminiOutputRow(customID, fallbackModel string, rawResp json.RawMessage) ([]byte, rowUsageDelta) {
	var resp geminiOutputPayload
	if err := json.Unmarshal(rawResp, &resp); err != nil {
		return marshalErroredBatchResult(customID, "api_error", "invalid Gemini response payload"), rowUsageDelta{errored: true}
	}
	if errType, errMsg, hasErr := parseVertexStatusField(resp.Error); hasErr {
		return marshalErroredBatchResult(customID, errType, errMsg), rowUsageDelta{errored: true}
	}

	var (
		inputTokens     int64
		outputTokens    int64
		cachedTokens    int64
		reasoningTokens int64
		totalTokens     int64
	)
	if resp.UsageMetadata != nil {
		inputTokens = resp.UsageMetadata.PromptTokenCount
		outputTokens = resp.UsageMetadata.CandidatesTokenCount
		cachedTokens = resp.UsageMetadata.CachedContentTokenCount
		reasoningTokens = resp.UsageMetadata.ThoughtsTokenCount
		totalTokens = resp.UsageMetadata.TotalTokenCount
		if totalTokens == 0 {
			totalTokens = inputTokens + outputTokens + reasoningTokens
		}
	}

	model := strings.TrimSpace(resp.ModelVersion)
	if model == "" {
		model = fallbackModel
	}
	msgID := strings.TrimSpace(resp.ResponseID)
	if msgID == "" {
		msgID = "msg_vtx_" + customID
	}

	blocks := make([]map[string]any, 0)
	var stopReason string
	sawToolUse := false

	if len(resp.Candidates) == 0 {
		if resp.PromptFeedback != nil && strings.TrimSpace(resp.PromptFeedback.BlockReason) != "" &&
			!strings.EqualFold(resp.PromptFeedback.BlockReason, "BLOCKED_REASON_UNSPECIFIED") {
			stopReason = "refusal"
		} else {
			return marshalErroredBatchResult(customID, "api_error", "empty candidates in Vertex Gemini batch response"), rowUsageDelta{errored: true}
		}
	} else {
		cand := resp.Candidates[0]
		if cand.Content != nil {
			for idx, part := range cand.Content.Parts {
				switch {
				case part.Thought:
					b := map[string]any{
						"type":     "thinking",
						"thinking": part.Text,
					}
					if part.ThoughtSignature != "" {
						b["signature"] = part.ThoughtSignature
					}
					blocks = append(blocks, b)
				case part.Text != "":
					blocks = append(blocks, map[string]any{
						"type": "text",
						"text": part.Text,
					})
				case part.FunctionCall != nil:
					sawToolUse = true
					callID := strings.TrimSpace(part.FunctionCall.ID)
					if callID == "" {
						callID = fmt.Sprintf("toolu_vtx_%s_%d", customID, idx)
					}
					args := part.FunctionCall.Args
					if args == nil {
						args = map[string]any{}
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    callID,
						"name":  part.FunctionCall.Name,
						"input": args,
					})
				case part.ExecutableCode != nil && part.ExecutableCode.Code != "":
					lang := strings.ToLower(strings.TrimSpace(part.ExecutableCode.Language))
					if lang == "language_unspecified" {
						lang = ""
					}
					blocks = append(blocks, map[string]any{
						"type": "text",
						"text": fmt.Sprintf("```%s\n%s\n```", lang, part.ExecutableCode.Code),
					})
				case part.CodeExecutionResult != nil && part.CodeExecutionResult.Output != "":
					blocks = append(blocks, map[string]any{
						"type": "text",
						"text": fmt.Sprintf("```output\n%s\n```", part.CodeExecutionResult.Output),
					})
				}
			}
		}
		stopReason = mapGeminiFinishReasonToAnthropic(cand.FinishReason, sawToolUse)
	}

	msg := batchNormalizedMessage{
		ID:         msgID,
		Type:       "message",
		Role:       "assistant",
		Model:      model,
		Content:    blocks,
		StopReason: stopReason,
		Usage: batchNormalizedUsage{
			InputTokens:          inputTokens,
			OutputTokens:         outputTokens,
			CacheReadInputTokens: cachedTokens,
			PromptTokens:         inputTokens,
			CompletionTokens:     outputTokens,
			TotalTokens:          totalTokens,
			ReasoningTokens:      reasoningTokens,
		},
	}

	out, _ := json.Marshal(map[string]any{
		"custom_id": customID,
		"result": map[string]any{
			"type":    "succeeded",
			"message": msg,
		},
	})

	return out, rowUsageDelta{
		succeeded:            true,
		inputTokens:          inputTokens,
		outputTokens:         outputTokens,
		cacheReadInputTokens: cachedTokens,
		reasoningTokens:      reasoningTokens,
		totalTokens:          totalTokens,
	}
}

func mapGeminiFinishReasonToAnthropic(finishReason string, sawToolUse bool) string {
	switch strings.ToUpper(strings.TrimSpace(finishReason)) {
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_RECITATION":
		return "refusal"
	case "STOP", "":
		if sawToolUse {
			return "tool_use"
		}
		return "end_turn"
	default:
		if sawToolUse {
			return "tool_use"
		}
		return "end_turn"
	}
}
