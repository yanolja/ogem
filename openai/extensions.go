package openai

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ProviderMaxPrice caps maximum accepted pricing in USD per 1,000,000 tokens
// for OpenRouter-compatible per-request provider preferences.
type ProviderMaxPrice struct {
	Prompt     float64 `json:"prompt,omitempty"`
	Completion float64 `json:"completion,omitempty"`
}

// ProviderRoutingPrefs carries OpenRouter-compatible per-request provider
// filtering and ranking preferences on ChatCompletionRequest.
type ProviderRoutingPrefs struct {
	Order          []string          `json:"order,omitempty"`
	Only           []string          `json:"only,omitempty"`
	Ignore         []string          `json:"ignore,omitempty"`
	AllowFallbacks *bool             `json:"allow_fallbacks,omitempty"`
	Sort           string            `json:"sort,omitempty"`
	ZDR            bool              `json:"zdr,omitempty"`
	DataCollection string            `json:"data_collection,omitempty"`
	MaxPrice       *ProviderMaxPrice `json:"max_price,omitempty"`
}

// ModelPricingInfo reports USD per 1M token pricing metadata on GET /v1/models.
type ModelPricingInfo struct {
	Prompt     float64 `json:"prompt,omitempty"`
	Completion float64 `json:"completion,omitempty"`
	CachedRead float64 `json:"cached_read,omitempty"`
}

// ModelObject represents a single model entry returned by GET /v1/models.
type ModelObject struct {
	ID              string            `json:"id"`
	Object          string            `json:"object"`
	Created         int64             `json:"created"`
	OwnedBy         string            `json:"owned_by"`
	ContextLength   int               `json:"context_length,omitempty"`
	MaxOutputTokens int               `json:"max_output_tokens,omitempty"`
	Pricing         *ModelPricingInfo `json:"pricing,omitempty"`
}

// ModelListResponse represents the response payload for GET /v1/models.
type ModelListResponse struct {
	Object string        `json:"object"`
	Data   []ModelObject `json:"data"`
}

// LegacyCompletionRequest represents the request payload for POST /v1/completions.
type LegacyCompletionRequest struct {
	Model            string             `json:"model"`
	Prompt           any                `json:"prompt"`
	Suffix           *string            `json:"suffix,omitempty"`
	MaxTokens        *int32             `json:"max_tokens,omitempty"`
	Temperature      *float32           `json:"temperature,omitempty"`
	TopP             *float32           `json:"top_p,omitempty"`
	N                *int32             `json:"n,omitempty"`
	Stream           *bool              `json:"stream,omitempty"`
	StreamOptions    *StreamOptions     `json:"stream_options,omitempty"`
	Logprobs         *int32             `json:"logprobs,omitempty"`
	Echo             *bool              `json:"echo,omitempty"`
	Stop             *StopSequences     `json:"stop,omitempty"`
	PresencePenalty  *float32           `json:"presence_penalty,omitempty"`
	FrequencyPenalty *float32           `json:"frequency_penalty,omitempty"`
	BestOf           *int32             `json:"best_of,omitempty"`
	LogitBias        map[string]float32 `json:"logit_bias,omitempty"`
	Seed             *int32             `json:"seed,omitempty"`
	User             *string            `json:"user,omitempty"`
}

// PromptText extracts a plain text prompt from string or []string / []any JSON inputs.
func (r *LegacyCompletionRequest) PromptText() (string, error) {
	if r == nil || r.Prompt == nil {
		return "", fmt.Errorf("prompt is required")
	}
	switch v := r.Prompt.(type) {
	case string:
		return v, nil
	case []string:
		return strings.Join(v, "\n"), nil
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return "", fmt.Errorf("unsupported prompt element type %T", item)
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, "\n"), nil
	default:
		return "", fmt.Errorf("unsupported prompt type %T", r.Prompt)
	}
}

// LegacyCompletionChoice represents a choice in POST /v1/completions responses.
type LegacyCompletionChoice struct {
	Text         string  `json:"text"`
	Index        int32   `json:"index"`
	Logprobs     any     `json:"logprobs"`
	FinishReason *string `json:"finish_reason"`
}

// LegacyCompletionResponse represents the response payload for POST /v1/completions.
type LegacyCompletionResponse struct {
	ID                string                   `json:"id"`
	Object            string                   `json:"object"`
	Created           int64                    `json:"created"`
	Model             string                   `json:"model"`
	SystemFingerprint string                   `json:"system_fingerprint,omitempty"`
	Choices           []LegacyCompletionChoice `json:"choices"`
	Usage             Usage                    `json:"usage"`
}

// RerankDocument represents a document in POST /v1/rerank requests and responses.
// It accepts either a plain JSON string or an object with a "text" field.
type RerankDocument struct {
	Text string `json:"text"`
}

func (d *RerankDocument) UnmarshalJSON(data []byte) error {
	var plain string
	if err := json.Unmarshal(data, &plain); err == nil {
		d.Text = plain
		return nil
	}
	var obj struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("invalid rerank document: expected string or object")
	}
	d.Text = obj.Text
	return nil
}

// RerankRequest represents the request payload for POST /v1/rerank.
type RerankRequest struct {
	Model           string           `json:"model"`
	Query           string           `json:"query"`
	Documents       []RerankDocument `json:"documents"`
	TopN            *int32           `json:"top_n,omitempty"`
	ReturnDocuments *bool            `json:"return_documents,omitempty"`
	MaxChunksPerDoc *int32           `json:"max_chunks_per_doc,omitempty"`
}

// RerankResult represents a single ranked document result.
type RerankResult struct {
	Index          int32           `json:"index"`
	RelevanceScore float64         `json:"relevance_score"`
	Document       *RerankDocument `json:"document,omitempty"`
}

// RerankResponse represents the response payload for POST /v1/rerank.
type RerankResponse struct {
	ID      string         `json:"id,omitempty"`
	Object  string         `json:"object,omitempty"`
	Model   string         `json:"model,omitempty"`
	Results []RerankResult `json:"results"`
	Usage   *Usage         `json:"usage,omitempty"`
}

// BatchRequestCounts tracks per-status counts for an OpenAI Batch job.
type BatchRequestCounts struct {
	Total     int32 `json:"total"`
	Completed int32 `json:"completed"`
	Failed    int32 `json:"failed"`
}

// BatchError describes an individual error within a Batch job.
type BatchError struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Param   *string `json:"param,omitempty"`
	Line    *int32  `json:"line,omitempty"`
}

// BatchErrors wraps errors reported on a Batch job.
type BatchErrors struct {
	Object string       `json:"object,omitempty"`
	Data   []BatchError `json:"data,omitempty"`
}

// CreateBatchRequest represents the request payload for POST /v1/batches.
type CreateBatchRequest struct {
	InputFileID      string            `json:"input_file_id"`
	Endpoint         string            `json:"endpoint"`
	CompletionWindow string            `json:"completion_window"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

// BatchObject represents a Batch API resource (/v1/batches).
type BatchObject struct {
	ID               string             `json:"id"`
	Object           string             `json:"object"`
	Endpoint         string             `json:"endpoint"`
	Errors           *BatchErrors       `json:"errors,omitempty"`
	InputFileID      string             `json:"input_file_id"`
	CompletionWindow string             `json:"completion_window"`
	Status           string             `json:"status"`
	OutputFileID     *string            `json:"output_file_id,omitempty"`
	ErrorFileID      *string            `json:"error_file_id,omitempty"`
	CreatedAt        int64              `json:"created_at"`
	InProgressAt     *int64             `json:"in_progress_at,omitempty"`
	ExpiresAt        *int64             `json:"expires_at,omitempty"`
	FinalizingAt     *int64             `json:"finalizing_at,omitempty"`
	CompletedAt      *int64             `json:"completed_at,omitempty"`
	FailedAt         *int64             `json:"failed_at,omitempty"`
	ExpiredAt        *int64             `json:"expired_at,omitempty"`
	CancellingAt     *int64             `json:"cancelling_at,omitempty"`
	CancelledAt      *int64             `json:"cancelled_at,omitempty"`
	RequestCounts    BatchRequestCounts `json:"request_counts"`
	Metadata         map[string]string  `json:"metadata,omitempty"`
}

// BatchListResponse represents the paginated response for GET /v1/batches.
type BatchListResponse struct {
	Object  string        `json:"object"`
	Data    []BatchObject `json:"data"`
	FirstID *string       `json:"first_id,omitempty"`
	LastID  *string       `json:"last_id,omitempty"`
	HasMore bool          `json:"has_more"`
}

// TokenCountRequest represents the request payload for POST /v1/tokens/count.
type TokenCountRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages,omitempty"`
	Text     *string   `json:"text,omitempty"`
	Tools    []Tool    `json:"tools,omitempty"`
}

// TokenCountResponse represents the response payload for POST /v1/tokens/count.
type TokenCountResponse struct {
	Model       string `json:"model"`
	InputTokens int32  `json:"input_tokens"`
	TotalTokens int32  `json:"total_tokens"`
	Estimated   bool   `json:"estimated,omitempty"`
}

// ImageEditRequest represents the multipart payload for POST /v1/images/edits.
type ImageEditRequest struct {
	Model          string  `json:"model,omitempty"`
	Prompt         string  `json:"prompt"`
	N              *int32  `json:"n,omitempty"`
	Size           *string `json:"size,omitempty"`
	ResponseFormat *string `json:"response_format,omitempty"`
	User           *string `json:"user,omitempty"`

	ImageData     []byte `json:"-"`
	ImageFilename string `json:"-"`
	MaskData      []byte `json:"-"`
	MaskFilename  string `json:"-"`
}
