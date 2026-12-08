// Package ogem provides a Go SDK for the Ogem AI proxy server
package ogem

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultStreamBufferSize = 64 * 1024
	maxStreamTokenSize      = 4 * 1024 * 1024
)

// Client manages authenticated requests to an Ogem AI proxy server instance
type Client struct {
	baseURL    string
	apiKey     string
	tenantID   string
	httpClient *http.Client
	userAgent  string
	debug      bool
}

// Config specifies connection parameters and behavior for Ogem client instances
type Config struct {
	BaseURL   string        // Ogem server base URL
	APIKey    string        // API key for authentication
	TenantID  string        // Tenant ID for multi-tenancy
	Timeout   time.Duration // Request timeout
	UserAgent string        // Custom user agent
	Debug     bool          // Enable debug logging
}

// NewClient creates a new Ogem client with the provided configuration
func NewClient(config Config) (*Client, error) {
	if config.BaseURL == "" {
		return nil, fmt.Errorf("base URL is required")
	}
	if config.APIKey == "" {
		return nil, fmt.Errorf("API key is required")
	}

	// Set defaults
	if config.Timeout == 0 {
		config.Timeout = 30 * time.Second
	}
	if config.UserAgent == "" {
		config.UserAgent = "ogem-go-sdk/1.0.0"
	}

	// Normalize base URL
	baseURL := strings.TrimRight(config.BaseURL, "/")

	client := &Client{
		baseURL:  baseURL,
		apiKey:   config.APIKey,
		tenantID: config.TenantID,
		httpClient: &http.Client{
			Timeout: config.Timeout,
		},
		userAgent: config.UserAgent,
		debug:     config.Debug,
	}

	return client, nil
}

// ChatCompletion creates a chat completion request
func (c *Client) ChatCompletion(ctx context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
	endpoint := "/v1/chat/completions"

	var response ChatCompletionResponse
	if err := c.makeRequest(ctx, "POST", endpoint, req, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// ChatCompletionStream creates a streaming chat completion request
func (c *Client) ChatCompletionStream(ctx context.Context, req ChatCompletionRequest) (*ChatCompletionStream, error) {
	req.Stream = true
	endpoint := "/v1/chat/completions"

	httpReq, err := c.createRequest(ctx, "POST", endpoint, req)
	if err != nil {
		return nil, err
	}

	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		err := c.handleHTTPError(resp)
		_ = resp.Body.Close()
		return nil, err
	}

	return newChatCompletionStream(resp.Body), nil
}

// CreateResponse creates a response using the OpenAI Responses API (/v1/responses)
func (c *Client) CreateResponse(ctx context.Context, req ResponsesRequest) (*ResponsesResponse, error) {
	endpoint := "/v1/responses"

	var response ResponsesResponse
	if err := c.makeRequest(ctx, "POST", endpoint, req, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// Rerank scores and orders documents against a query (/v1/rerank)
func (c *Client) Rerank(ctx context.Context, req RerankRequest) (*RerankResponse, error) {
	endpoint := "/v1/rerank"

	var response RerankResponse
	if err := c.makeRequest(ctx, "POST", endpoint, req, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// CountTokens estimates token usage for a model and messages/input (/v1/tokens/count)
func (c *Client) CountTokens(ctx context.Context, req TokenCountRequest) (*TokenCountResponse, error) {
	endpoint := "/v1/tokens/count"

	var response TokenCountResponse
	if err := c.makeRequest(ctx, "POST", endpoint, req, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// Embeddings creates embeddings for the given input
func (c *Client) Embeddings(ctx context.Context, req EmbeddingsRequest) (*EmbeddingsResponse, error) {
	endpoint := "/v1/embeddings"

	var response EmbeddingsResponse
	if err := c.makeRequest(ctx, "POST", endpoint, req, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// Models lists available models
func (c *Client) Models(ctx context.Context) (*ModelsResponse, error) {
	endpoint := "/v1/models"

	var response ModelsResponse
	if err := c.makeRequest(ctx, "GET", endpoint, nil, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// ListModels lists available models (alias for Models)
func (c *Client) ListModels(ctx context.Context) (*ModelsResponse, error) {
	return c.Models(ctx)
}

// GetModel retrieves information about a specific model
func (c *Client) GetModel(ctx context.Context, modelID string) (*Model, error) {
	endpoint := fmt.Sprintf("/v1/models/%s", modelID)

	var response Model
	if err := c.makeRequest(ctx, "GET", endpoint, nil, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// Health checks the health status of the Ogem server
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	endpoint := "/health"

	var response HealthResponse
	if err := c.makeRequest(ctx, "GET", endpoint, nil, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// Stats retrieves server statistics (requires appropriate permissions)
func (c *Client) Stats(ctx context.Context) (*StatsResponse, error) {
	endpoint := "/stats"

	var response StatsResponse
	if err := c.makeRequest(ctx, "GET", endpoint, nil, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// CacheStats retrieves cache statistics (requires appropriate permissions)
func (c *Client) CacheStats(ctx context.Context) (*CacheStatsResponse, error) {
	endpoint := "/cache/stats"

	var response CacheStatsResponse
	if err := c.makeRequest(ctx, "GET", endpoint, nil, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// TenantUsage retrieves tenant usage metrics (requires appropriate permissions)
func (c *Client) TenantUsage(ctx context.Context, tenantID string) (*TenantUsageResponse, error) {
	if tenantID == "" {
		tenantID = c.tenantID
	}
	if tenantID == "" {
		return nil, fmt.Errorf("tenant ID is required")
	}

	endpoint := fmt.Sprintf("/tenants/%s/usage", tenantID)

	var response TenantUsageResponse
	if err := c.makeRequest(ctx, "GET", endpoint, nil, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// SetTenantID updates the tenant ID for subsequent requests
func (c *Client) SetTenantID(tenantID string) {
	c.tenantID = tenantID
}

// SetDebug enables or disables debug logging
func (c *Client) SetDebug(debug bool) {
	c.debug = debug
}

// makeRequest is a helper method for making HTTP requests
func (c *Client) makeRequest(ctx context.Context, method, endpoint string, body interface{}, response interface{}) error {
	req, err := c.createRequest(ctx, method, endpoint, body)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if c.debug {
		fmt.Printf("DEBUG: %s %s -> %d\n", method, endpoint, resp.StatusCode)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.handleHTTPError(resp)
	}

	if response != nil {
		return json.NewDecoder(resp.Body).Decode(response)
	}

	return nil
}

// createRequest creates an HTTP request with proper headers
func (c *Client) createRequest(ctx context.Context, method, endpoint string, body interface{}) (*http.Request, error) {
	url := strings.TrimRight(c.baseURL, "/") + "/" + strings.TrimLeft(endpoint, "/")

	var reqBody io.Reader
	if body != nil {
		jsonData, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewBuffer(jsonData)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		return nil, err
	}

	// Set headers
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("User-Agent", c.userAgent)

	// Set tenant ID header if provided
	if c.tenantID != "" {
		req.Header.Set("X-Tenant-ID", c.tenantID)
	}

	return req, nil
}

// handleHTTPError handles HTTP error responses
func (c *Client) handleHTTPError(resp *http.Response) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("HTTP %d: failed to read error response", resp.StatusCode)
	}

	var errorResp ErrorResponse
	if err := json.Unmarshal(body, &errorResp); err != nil || errorResp.Error.Message == "" {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &APIError{
			StatusCode: resp.StatusCode,
			Type:       "api_error",
			Message:    msg,
		}
	}

	return &APIError{
		StatusCode: resp.StatusCode,
		Type:       errorResp.Error.Type,
		Message:    errorResp.Error.Message,
		Code:       errorResp.Error.Code,
	}
}

// APIError represents an API error
type APIError struct {
	StatusCode int    `json:"status_code"`
	Type       string `json:"type"`
	Message    string `json:"message"`
	Code       string `json:"code,omitempty"`
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("ogem API error (%d): %s [%s] - %s", e.StatusCode, e.Type, e.Code, e.Message)
	}
	return fmt.Sprintf("ogem API error (%d): %s - %s", e.StatusCode, e.Type, e.Message)
}

// ErrorResponse represents an error response from the API
type ErrorResponse struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Code    string `json:"code,omitempty"`
	} `json:"error"`
}

// ChatCompletionRequest represents a chat completion request
type ChatCompletionRequest struct {
	Model               string          `json:"model"`
	Messages            []Message       `json:"messages"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	N                   *int            `json:"n,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	Stop                []string        `json:"stop,omitempty"`
	PresencePenalty     *float64        `json:"presence_penalty,omitempty"`
	FrequencyPenalty    *float64        `json:"frequency_penalty,omitempty"`
	LogitBias           map[string]int  `json:"logit_bias,omitempty"`
	User                string          `json:"user,omitempty"`
	Functions           []Function      `json:"functions,omitempty"`
	FunctionCall        interface{}     `json:"function_call,omitempty"`
	Tools               []Tool          `json:"tools,omitempty"`
	ToolChoice          interface{}     `json:"tool_choice,omitempty"`
	ResponseFormat      *ResponseFormat `json:"response_format,omitempty"`
	Seed                *int            `json:"seed,omitempty"`
	LogProbs            *bool           `json:"logprobs,omitempty"`
	TopLogProbs         *int            `json:"top_logprobs,omitempty"`
}

// Message represents a chat message
type Message struct {
	Role         string        `json:"role"`
	Content      interface{}   `json:"content"` // Can be string or []MessagePart
	Name         string        `json:"name,omitempty"`
	FunctionCall *FunctionCall `json:"function_call,omitempty"`
	ToolCalls    []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID   string        `json:"tool_call_id,omitempty"`
}

// MessagePart represents a part of a multimodal message
type MessagePart struct {
	Type     string           `json:"type"`
	Text     string           `json:"text,omitempty"`
	ImageURL *MessageImageURL `json:"image_url,omitempty"`
}

// MessageImageURL represents an image URL in a message
type MessageImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// Function represents a function definition
type Function struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	Parameters  map[string]interface{} `json:"parameters,omitempty"`
}

// FunctionCall represents a function call
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool represents a tool definition
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// ToolCall represents a tool call
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// ResponseFormat specifies the format of the response
type ResponseFormat struct {
	Type string `json:"type"`
}

// ChatCompletionResponse represents a chat completion response
type ChatCompletionResponse struct {
	ID                string   `json:"id"`
	Object            string   `json:"object"`
	Created           int64    `json:"created"`
	Model             string   `json:"model"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
	Choices           []Choice `json:"choices"`
	Usage             Usage    `json:"usage"`
}

// Choice represents a completion choice
type Choice struct {
	Index        int       `json:"index"`
	Message      Message   `json:"message"`
	Delta        *Message  `json:"delta,omitempty"`
	LogProbs     *LogProbs `json:"logprobs,omitempty"`
	FinishReason *string   `json:"finish_reason"`
}

// LogProbs represents log probabilities
type LogProbs struct {
	Tokens        []string             `json:"tokens"`
	TokenLogProbs []float64            `json:"token_logprobs"`
	TopLogProbs   []map[string]float64 `json:"top_logprobs"`
}

// Usage represents token usage information
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatCompletionStream represents a streaming chat completion response
type ChatCompletionStream struct {
	reader  io.ReadCloser
	scanner *bufio.Scanner
	done    bool
}

func newChatCompletionStream(rc io.ReadCloser) *ChatCompletionStream {
	scanner := bufio.NewScanner(rc)
	scanner.Buffer(make([]byte, 0, defaultStreamBufferSize), maxStreamTokenSize)
	return &ChatCompletionStream{
		reader:  rc,
		scanner: scanner,
	}
}

// Recv receives the next chunk from the stream.
// Uses a persistent bufio.Scanner (up to 4 MiB per SSE frame) so buffered bytes
// and lines split across network reads are preserved across calls.
func (s *ChatCompletionStream) Recv() (*ChatCompletionStreamResponse, error) {
	if s.reader == nil {
		return nil, fmt.Errorf("stream is closed")
	}
	if s.done {
		return nil, io.EOF
	}
	if s.scanner == nil {
		s.scanner = bufio.NewScanner(s.reader)
		s.scanner.Buffer(make([]byte, 0, defaultStreamBufferSize), maxStreamTokenSize)
	}

	for s.scanner.Scan() {
		line := strings.TrimSpace(s.scanner.Text())

		// Skip empty lines and SSE comment lines
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}

		if !strings.HasPrefix(line, "data:") {
			continue
		}

		dataContent := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if dataContent == "" {
			continue
		}

		if dataContent == "[DONE]" {
			s.done = true
			return nil, io.EOF
		}

		var chunk ChatCompletionStreamResponse
		if err := json.Unmarshal([]byte(dataContent), &chunk); err != nil {
			continue
		}

		return &chunk, nil
	}

	if err := s.scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read from stream: %w", err)
	}

	s.done = true
	return nil, io.EOF
}

// Close closes the stream
func (s *ChatCompletionStream) Close() error {
	if s.reader == nil {
		return nil
	}
	s.done = true
	err := s.reader.Close()
	s.reader = nil
	return err
}

// ChatCompletionStreamResponse represents a streaming response chunk
type ChatCompletionStreamResponse struct {
	ID                string   `json:"id"`
	Object            string   `json:"object"`
	Created           int64    `json:"created"`
	Model             string   `json:"model"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
	Choices           []Choice `json:"choices"`
	Usage             *Usage   `json:"usage,omitempty"`
}

// ResponsesRequest represents a request to the OpenAI Responses API (/v1/responses)
type ResponsesRequest struct {
	Model           string                   `json:"model"`
	Input           interface{}              `json:"input"`
	Instructions    string                   `json:"instructions,omitempty"`
	MaxOutputTokens *int                     `json:"max_output_tokens,omitempty"`
	Temperature     *float64                 `json:"temperature,omitempty"`
	TopP            *float64                 `json:"top_p,omitempty"`
	Tools           []map[string]interface{} `json:"tools,omitempty"`
	Stream          bool                     `json:"stream,omitempty"`
	Metadata        map[string]string        `json:"metadata,omitempty"`
}

// ResponsesResponse represents a response from /v1/responses
type ResponsesResponse struct {
	ID         string                 `json:"id"`
	Object     string                 `json:"object"`
	CreatedAt  int64                  `json:"created_at"`
	Status     string                 `json:"status"`
	Model      string                 `json:"model"`
	Output     []ResponseOutputItem   `json:"output"`
	OutputText string                 `json:"output_text,omitempty"`
	Usage      *ResponsesUsage        `json:"usage,omitempty"`
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
}

// ResponseOutputItem represents an item in a Responses API output array
type ResponseOutputItem struct {
	ID      string                 `json:"id,omitempty"`
	Type    string                 `json:"type"`
	Role    string                 `json:"role,omitempty"`
	Status  string                 `json:"status,omitempty"`
	Content []ResponseContentBlock `json:"content,omitempty"`
}

// ResponseContentBlock represents a content block inside a ResponseOutputItem
type ResponseContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// ResponsesUsage represents token usage reported by /v1/responses
type ResponsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// RerankRequest represents a request to /v1/rerank
type RerankRequest struct {
	Model           string   `json:"model"`
	Query           string   `json:"query"`
	Documents       []string `json:"documents"`
	TopN            *int     `json:"top_n,omitempty"`
	ReturnDocuments *bool    `json:"return_documents,omitempty"`
}

// RerankResponse represents a response from /v1/rerank
type RerankResponse struct {
	ID      string         `json:"id,omitempty"`
	Model   string         `json:"model"`
	Results []RerankResult `json:"results"`
	Usage   *Usage         `json:"usage,omitempty"`
}

// RerankResult represents a single ranked document result
type RerankResult struct {
	Index          int         `json:"index"`
	RelevanceScore float64     `json:"relevance_score"`
	Document       interface{} `json:"document,omitempty"`
}

// TokenCountRequest represents a request to /v1/tokens/count
type TokenCountRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages,omitempty"`
	Input    string    `json:"input,omitempty"`
	Text     string    `json:"text,omitempty"`
	Tools    []Tool    `json:"tools,omitempty"`
}

// TokenCountResponse represents a response from /v1/tokens/count
type TokenCountResponse struct {
	Model       string `json:"model,omitempty"`
	InputTokens int    `json:"input_tokens"`
	TotalTokens int    `json:"total_tokens,omitempty"`
}

// EmbeddingsRequest represents an embeddings request
type EmbeddingsRequest struct {
	Model          string      `json:"model"`
	Input          interface{} `json:"input"` // Can be string, []string, []int, or [][]int
	EncodingFormat string      `json:"encoding_format,omitempty"`
	Dimensions     *int        `json:"dimensions,omitempty"`
	User           string      `json:"user,omitempty"`
}

// EmbeddingsResponse represents an embeddings response
type EmbeddingsResponse struct {
	Object string      `json:"object"`
	Data   []Embedding `json:"data"`
	Model  string      `json:"model"`
	Usage  Usage       `json:"usage"`
}

// Embedding represents a single embedding
type Embedding struct {
	Object    string    `json:"object"`
	Embedding []float64 `json:"embedding"`
	Index     int       `json:"index"`
}

// ModelsResponse represents a models list response
type ModelsResponse struct {
	Object string  `json:"object"`
	Data   []Model `json:"data"`
}

// Model represents a model
type Model struct {
	ID         string `json:"id"`
	Object     string `json:"object"`
	Created    int64  `json:"created"`
	OwnedBy    string `json:"owned_by"`
	Permission []struct {
		ID                 string  `json:"id"`
		Object             string  `json:"object"`
		Created            int64   `json:"created"`
		AllowCreateEngine  bool    `json:"allow_create_engine"`
		AllowSampling      bool    `json:"allow_sampling"`
		AllowLogProbs      bool    `json:"allow_logprobs"`
		AllowSearchIndices bool    `json:"allow_search_indices"`
		AllowView          bool    `json:"allow_view"`
		AllowFineTuning    bool    `json:"allow_fine_tuning"`
		Organization       string  `json:"organization"`
		Group              *string `json:"group"`
		IsBlocking         bool    `json:"is_blocking"`
	} `json:"permission"`
}

// HealthResponse represents a health check response
type HealthResponse struct {
	Status    string                 `json:"status"`
	Version   string                 `json:"version"`
	Uptime    string                 `json:"uptime"`
	Timestamp string                 `json:"timestamp"`
	Services  map[string]interface{} `json:"services,omitempty"`
}

// StatsResponse represents server statistics
type StatsResponse struct {
	Requests    RequestStats           `json:"requests"`
	Performance PerformanceStats       `json:"performance"`
	Providers   map[string]interface{} `json:"providers"`
	Cache       map[string]interface{} `json:"cache,omitempty"`
	Tenants     map[string]interface{} `json:"tenants,omitempty"`
	GeneratedAt string                 `json:"generated_at"`
}

// RequestStats represents request statistics
type RequestStats struct {
	Total       int64   `json:"total"`
	Successful  int64   `json:"successful"`
	Failed      int64   `json:"failed"`
	SuccessRate float64 `json:"success_rate"`
}

// PerformanceStats represents performance statistics
type PerformanceStats struct {
	AverageLatency string  `json:"average_latency"`
	ThroughputRPM  float64 `json:"throughput_rpm"`
	ErrorRate      float64 `json:"error_rate"`
}

// CacheStatsResponse represents cache statistics
type CacheStatsResponse struct {
	Hits          int64                  `json:"hits"`
	Misses        int64                  `json:"misses"`
	HitRate       float64                `json:"hit_rate"`
	TotalEntries  int64                  `json:"total_entries"`
	MemoryUsageMB float64                `json:"memory_usage_mb"`
	ExactHits     int64                  `json:"exact_hits"`
	SemanticHits  int64                  `json:"semantic_hits"`
	TokenHits     int64                  `json:"token_hits"`
	TenantStats   map[string]interface{} `json:"tenant_stats,omitempty"`
	LastUpdated   string                 `json:"last_updated"`
}

// TenantUsageResponse represents tenant usage metrics
type TenantUsageResponse struct {
	TenantID          string  `json:"tenant_id"`
	RequestsThisHour  int64   `json:"requests_this_hour"`
	RequestsThisDay   int64   `json:"requests_this_day"`
	RequestsThisMonth int64   `json:"requests_this_month"`
	TokensThisHour    int64   `json:"tokens_this_hour"`
	TokensThisDay     int64   `json:"tokens_this_day"`
	TokensThisMonth   int64   `json:"tokens_this_month"`
	CostThisHour      float64 `json:"cost_this_hour"`
	CostThisDay       float64 `json:"cost_this_day"`
	CostThisMonth     float64 `json:"cost_this_month"`
	StorageUsedGB     int64   `json:"storage_used_gb"`
	FilesCount        int64   `json:"files_count"`
	ActiveUsers       int     `json:"active_users"`
	TeamsCount        int     `json:"teams_count"`
	ProjectsCount     int     `json:"projects_count"`
	LastUpdated       string  `json:"last_updated"`
}

// Helper functions for creating requests

// NewChatCompletionRequest creates a new chat completion request with sensible defaults
func NewChatCompletionRequest(model string, messages []Message) ChatCompletionRequest {
	return ChatCompletionRequest{
		Model:    model,
		Messages: messages,
	}
}

// NewUserMessage creates a new user message
func NewUserMessage(content string) Message {
	return Message{
		Role:    "user",
		Content: content,
	}
}

// NewSystemMessage creates a new system message
func NewSystemMessage(content string) Message {
	return Message{
		Role:    "system",
		Content: content,
	}
}

// NewAssistantMessage creates a new assistant message
func NewAssistantMessage(content string) Message {
	return Message{
		Role:    "assistant",
		Content: content,
	}
}

// NewEmbeddingsRequest creates a new embeddings request
func NewEmbeddingsRequest(model string, input interface{}) EmbeddingsRequest {
	return EmbeddingsRequest{
		Model: model,
		Input: input,
	}
}

// WithMaxTokens sets the max tokens for a chat completion request
func (r ChatCompletionRequest) WithMaxTokens(maxTokens int) ChatCompletionRequest {
	r.MaxTokens = &maxTokens
	return r
}

// WithTemperature sets the temperature for a chat completion request
func (r ChatCompletionRequest) WithTemperature(temperature float64) ChatCompletionRequest {
	r.Temperature = &temperature
	return r
}

// WithTopP sets the top_p for a chat completion request
func (r ChatCompletionRequest) WithTopP(topP float64) ChatCompletionRequest {
	r.TopP = &topP
	return r
}

// WithStream enables streaming for a chat completion request
func (r ChatCompletionRequest) WithStream(stream bool) ChatCompletionRequest {
	r.Stream = stream
	return r
}

// WithUser sets the user identifier for a chat completion request
func (r ChatCompletionRequest) WithUser(user string) ChatCompletionRequest {
	r.User = user
	return r
}

// WithTools sets the tools for a chat completion request
func (r ChatCompletionRequest) WithTools(tools []Tool) ChatCompletionRequest {
	r.Tools = tools
	return r
}

// WithResponseFormat sets the response format for a chat completion request
func (r ChatCompletionRequest) WithResponseFormat(format ResponseFormat) ChatCompletionRequest {
	r.ResponseFormat = &format
	return r
}

// Model constants (December 2026 frontier models)
const (
	// OpenAI Models
	ModelGPT62Astra      = "gpt-6.2-astra"
	ModelGPT62Sol        = "gpt-6.2-sol"
	ModelGPT6Luna        = "gpt-6-luna"
	ModelGPT54           = "gpt-5.4"
	ModelGPT54Mini       = "gpt-5.4-mini"
	ModelGPTImage15      = "gpt-image-1.5"
	ModelGPT4oTranscribe = "gpt-4o-transcribe"
	ModelGPT4oMiniTTS    = "gpt-4o-mini-tts"

	// Anthropic Claude Models
	ModelClaudeFable52  = "claude-fable-5-2"
	ModelClaudeOpus55   = "claude-opus-5-5"
	ModelClaudeSonnet55 = "claude-sonnet-5-5"
	ModelClaudeHaiku55  = "claude-haiku-5-5"
	ModelClaudeSonnet46 = "claude-sonnet-4-6"
	ModelClaudeHaiku45  = "claude-haiku-4-5"

	// Google Gemini / Vertex Models
	ModelGemini4Carbon     = "gemini-4-carbon"
	ModelGemini4Neon       = "gemini-4-neon"
	ModelGemini38Flash     = "gemini-3.8-flash"
	ModelGemini35FlashLite = "gemini-3.5-flash-lite"
	ModelGeminiEmbedding2  = "gemini-embedding-2"

	// xAI Grok Models
	ModelGrok47           = "grok-4.7"
	ModelGrok420Reasoning = "grok-4.20-reasoning"
	ModelGrokCodeFast     = "grok-code-fast"

	// Mistral Models
	ModelMistralLarge40   = "mistral-large-4-0"
	ModelMistralMedium35  = "mistral-medium-3-5"
	ModelMistralSmall2603 = "mistral-small-2603"

	// Cohere Models
	ModelCommandAPlus052026 = "command-a-plus-05-2026"
	ModelCommandA032025     = "command-a-03-2025"
	ModelCohereEmbedV4      = "embed-v4.0"
	ModelRerankV4Pro        = "rerank-v4.0-pro"
	ModelRerankV4Fast       = "rerank-v4.0-fast"

	// Groq Models
	ModelGroqGPTOSS120B      = "openai/gpt-oss-120b"
	ModelGroqGPTOSS20B       = "openai/gpt-oss-20b"
	ModelGroqQwen3827B       = "qwen/qwen3.8-27b"
	ModelWhisperLargeV3Turbo = "whisper-large-v3-turbo"

	// Embedding Models
	ModelEmbedding3Small = "text-embedding-3-small"
	ModelEmbedding3Large = "text-embedding-3-large"
)

// Response format constants
const (
	ResponseFormatText = "text"
	ResponseFormatJSON = "json_object"
)

// Message role constants
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
	RoleFunction  = "function"
)
