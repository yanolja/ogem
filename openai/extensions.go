package openai

import (
	"bytes"
	"fmt"
	"github.com/goccy/go-json"
	"math"
	"strconv"
	"strings"
)

// ProviderMaxPrice caps maximum accepted pricing in USD per 1,000,000 tokens
// (or per image/request) for OpenRouter-compatible per-request provider preferences.
// All fields accept either JSON numbers or numeric strings on unmarshal.
type ProviderMaxPrice struct {
	Prompt     float64 `json:"prompt,omitempty"`
	Completion float64 `json:"completion,omitempty"`
	Image      float64 `json:"image,omitempty"`
	Request    float64 `json:"request,omitempty"`
}

func parseFlexFloat64(raw json.RawMessage) (float64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, nil
	}
	var val float64
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, fmt.Errorf("invalid max_price value: expected number or numeric string")
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return 0, fmt.Errorf("invalid max_price value: expected number or numeric string")
		}
		val = parsed
	} else {
		if err := json.Unmarshal(trimmed, &val); err != nil {
			return 0, fmt.Errorf("invalid max_price value: expected number or numeric string")
		}
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("invalid max_price value: must be a finite number")
	}
	return val, nil
}

func (p *ProviderMaxPrice) UnmarshalJSON(data []byte) error {
	var raw struct {
		Prompt     json.RawMessage `json:"prompt"`
		Completion json.RawMessage `json:"completion"`
		Image      json.RawMessage `json:"image"`
		Request    json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid max_price: expected JSON object")
	}
	prompt, err := parseFlexFloat64(raw.Prompt)
	if err != nil {
		return err
	}
	completion, err := parseFlexFloat64(raw.Completion)
	if err != nil {
		return err
	}
	image, err := parseFlexFloat64(raw.Image)
	if err != nil {
		return err
	}
	req, err := parseFlexFloat64(raw.Request)
	if err != nil {
		return err
	}
	p.Prompt = prompt
	p.Completion = completion
	p.Image = image
	p.Request = req
	return nil
}

// PercentileThreshold represents an OpenRouter performance threshold that accepts
// either a scalar number or percentile-keyed values (p50, p75, p90, p99).
type PercentileThreshold struct {
	Value *float64 `json:"-"`
	P50   *float64 `json:"p50,omitempty"`
	P75   *float64 `json:"p75,omitempty"`
	P90   *float64 `json:"p90,omitempty"`
	P99   *float64 `json:"p99,omitempty"`
}

func (t PercentileThreshold) MarshalJSON() ([]byte, error) {
	if t.Value != nil && t.P50 == nil && t.P75 == nil && t.P90 == nil && t.P99 == nil {
		return json.Marshal(*t.Value)
	}
	type wirePercentileThreshold struct {
		P50 *float64 `json:"p50,omitempty"`
		P75 *float64 `json:"p75,omitempty"`
		P90 *float64 `json:"p90,omitempty"`
		P99 *float64 `json:"p99,omitempty"`
	}
	return json.Marshal(wirePercentileThreshold{
		P50: t.P50,
		P75: t.P75,
		P90: t.P90,
		P99: t.P99,
	})
}

func (t *PercentileThreshold) UnmarshalJSON(data []byte) error {
	t.Value = nil
	t.P50 = nil
	t.P75 = nil
	t.P90 = nil
	t.P99 = nil

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	if trimmed[0] == '{' {
		var obj struct {
			P50 *float64 `json:"p50,omitempty"`
			P75 *float64 `json:"p75,omitempty"`
			P90 *float64 `json:"p90,omitempty"`
			P99 *float64 `json:"p99,omitempty"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return fmt.Errorf("invalid percentile threshold: expected number or percentile object")
		}
		t.P50 = obj.P50
		t.P75 = obj.P75
		t.P90 = obj.P90
		t.P99 = obj.P99
		return nil
	}

	var scalar float64
	if err := json.Unmarshal(trimmed, &scalar); err != nil || math.IsNaN(scalar) || math.IsInf(scalar, 0) {
		return fmt.Errorf("invalid percentile threshold: expected number or percentile object")
	}
	t.Value = &scalar
	return nil
}

// ProviderRoutingPrefs carries OpenRouter-compatible per-request provider
// filtering and ranking preferences on ChatCompletionRequest.
// Sort accepts both string form ("price") and object form ({"by":"throughput","partition":"none"}).
type ProviderRoutingPrefs struct {
	Order                  []string             `json:"order,omitempty"`
	Only                   []string             `json:"only,omitempty"`
	Ignore                 []string             `json:"ignore,omitempty"`
	AllowFallbacks         *bool                `json:"allow_fallbacks,omitempty"`
	RequireParameters      bool                 `json:"require_parameters,omitempty"`
	Sort                   string               `json:"sort,omitempty"`
	SortPartition          string               `json:"-"`
	ZDR                    bool                 `json:"zdr,omitempty"`
	DataCollection         string               `json:"data_collection,omitempty"`
	Quantizations          []string             `json:"quantizations,omitempty"`
	MaxPrice               *ProviderMaxPrice    `json:"max_price,omitempty"`
	PreferredMinThroughput *PercentileThreshold `json:"preferred_min_throughput,omitempty"`
	PreferredMaxLatency    *PercentileThreshold `json:"preferred_max_latency,omitempty"`
}

func (p ProviderRoutingPrefs) MarshalJSON() ([]byte, error) {
	type wireProviderSort struct {
		By        string `json:"by,omitempty"`
		Partition string `json:"partition,omitempty"`
	}
	type wireProviderRoutingPrefs struct {
		Order                  []string             `json:"order,omitempty"`
		Only                   []string             `json:"only,omitempty"`
		Ignore                 []string             `json:"ignore,omitempty"`
		AllowFallbacks         *bool                `json:"allow_fallbacks,omitempty"`
		RequireParameters      bool                 `json:"require_parameters,omitempty"`
		Sort                   any                  `json:"sort,omitempty"`
		ZDR                    bool                 `json:"zdr,omitempty"`
		DataCollection         string               `json:"data_collection,omitempty"`
		Quantizations          []string             `json:"quantizations,omitempty"`
		MaxPrice               *ProviderMaxPrice    `json:"max_price,omitempty"`
		PreferredMinThroughput *PercentileThreshold `json:"preferred_min_throughput,omitempty"`
		PreferredMaxLatency    *PercentileThreshold `json:"preferred_max_latency,omitempty"`
	}
	var sortVal any
	if p.SortPartition != "" {
		sortVal = wireProviderSort{
			By:        p.Sort,
			Partition: p.SortPartition,
		}
	} else if p.Sort != "" {
		sortVal = p.Sort
	}
	return json.Marshal(wireProviderRoutingPrefs{
		Order:                  p.Order,
		Only:                   p.Only,
		Ignore:                 p.Ignore,
		AllowFallbacks:         p.AllowFallbacks,
		RequireParameters:      p.RequireParameters,
		Sort:                   sortVal,
		ZDR:                    p.ZDR,
		DataCollection:         p.DataCollection,
		Quantizations:          p.Quantizations,
		MaxPrice:               p.MaxPrice,
		PreferredMinThroughput: p.PreferredMinThroughput,
		PreferredMaxLatency:    p.PreferredMaxLatency,
	})
}

func (p *ProviderRoutingPrefs) UnmarshalJSON(data []byte) error {
	var raw struct {
		Order                  []string             `json:"order,omitempty"`
		Only                   []string             `json:"only,omitempty"`
		Ignore                 []string             `json:"ignore,omitempty"`
		AllowFallbacks         *bool                `json:"allow_fallbacks,omitempty"`
		RequireParameters      bool                 `json:"require_parameters,omitempty"`
		Sort                   json.RawMessage      `json:"sort,omitempty"`
		ZDR                    bool                 `json:"zdr,omitempty"`
		DataCollection         string               `json:"data_collection,omitempty"`
		Quantizations          []string             `json:"quantizations,omitempty"`
		MaxPrice               *ProviderMaxPrice    `json:"max_price,omitempty"`
		PreferredMinThroughput *PercentileThreshold `json:"preferred_min_throughput,omitempty"`
		PreferredMaxLatency    *PercentileThreshold `json:"preferred_max_latency,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid provider routing preferences: expected JSON object")
	}
	p.Order = raw.Order
	p.Only = raw.Only
	p.Ignore = raw.Ignore
	p.AllowFallbacks = raw.AllowFallbacks
	p.RequireParameters = raw.RequireParameters
	p.ZDR = raw.ZDR
	p.DataCollection = raw.DataCollection
	p.Quantizations = raw.Quantizations
	p.MaxPrice = raw.MaxPrice
	p.PreferredMinThroughput = raw.PreferredMinThroughput
	p.PreferredMaxLatency = raw.PreferredMaxLatency
	p.Sort = ""
	p.SortPartition = ""

	trimmedSort := bytes.TrimSpace(raw.Sort)
	if len(trimmedSort) == 0 || bytes.Equal(trimmedSort, []byte("null")) {
		return nil
	}
	switch trimmedSort[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmedSort, &s); err != nil {
			return fmt.Errorf("invalid provider sort: expected string or object")
		}
		p.Sort = s
	case '{':
		var sortObj struct {
			By        string `json:"by"`
			Partition string `json:"partition"`
		}
		if err := json.Unmarshal(trimmedSort, &sortObj); err != nil {
			return fmt.Errorf("invalid provider sort: expected string or object")
		}
		p.Sort = sortObj.By
		p.SortPartition = sortObj.Partition
	default:
		return fmt.Errorf("invalid provider sort: expected string or object")
	}
	return nil
}

// OpenRouterReasoning configures OpenRouter's unified reasoning extension.
type OpenRouterReasoning struct {
	Effort    string `json:"effort,omitempty"`
	MaxTokens *int32 `json:"max_tokens,omitempty"`
	Exclude   *bool  `json:"exclude,omitempty"`
	Enabled   *bool  `json:"enabled,omitempty"`
}

// OpenRouterPlugin configures an OpenRouter request plugin (e.g., "web", "file-parser").
type OpenRouterPlugin struct {
	ID           string                     `json:"id"`
	Enabled      *bool                      `json:"enabled,omitempty"`
	MaxResults   *int32                     `json:"max_results,omitempty"`
	SearchPrompt string                     `json:"search_prompt,omitempty"`
	Engine       string                     `json:"engine,omitempty"`
	PDF          json.RawMessage            `json:"pdf,omitempty"`
	Extra        map[string]json.RawMessage `json:"-"`
}

func (p OpenRouterPlugin) MarshalJSON() ([]byte, error) {
	if len(p.Extra) == 0 {
		type alias OpenRouterPlugin
		return json.Marshal(alias(p))
	}
	out := make(map[string]any, len(p.Extra)+6)
	for k, v := range p.Extra {
		out[k] = v
	}
	out["id"] = p.ID
	if p.Enabled != nil {
		out["enabled"] = *p.Enabled
	}
	if p.MaxResults != nil {
		out["max_results"] = *p.MaxResults
	}
	if p.SearchPrompt != "" {
		out["search_prompt"] = p.SearchPrompt
	}
	if p.Engine != "" {
		out["engine"] = p.Engine
	}
	if len(p.PDF) > 0 {
		out["pdf"] = p.PDF
	}
	return json.Marshal(out)
}

func (p *OpenRouterPlugin) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid plugin: expected JSON object")
	}
	*p = OpenRouterPlugin{}
	for k, v := range raw {
		switch k {
		case "id":
			if err := json.Unmarshal(v, &p.ID); err != nil {
				return fmt.Errorf("invalid plugin id: expected string")
			}
		case "enabled":
			var b bool
			if err := json.Unmarshal(v, &b); err != nil {
				return fmt.Errorf("invalid plugin enabled: expected boolean")
			}
			p.Enabled = &b
		case "max_results":
			var n int32
			if err := json.Unmarshal(v, &n); err != nil {
				return fmt.Errorf("invalid plugin max_results: expected integer")
			}
			p.MaxResults = &n
		case "search_prompt":
			if err := json.Unmarshal(v, &p.SearchPrompt); err != nil {
				return fmt.Errorf("invalid plugin search_prompt: expected string")
			}
		case "engine":
			if err := json.Unmarshal(v, &p.Engine); err != nil {
				return fmt.Errorf("invalid plugin engine: expected string")
			}
		case "pdf":
			p.PDF = append(json.RawMessage(nil), v...)
		default:
			if p.Extra == nil {
				p.Extra = make(map[string]json.RawMessage)
			}
			p.Extra[k] = append(json.RawMessage(nil), v...)
		}
	}
	return nil
}

// OpenRouterUsageConfig configures OpenRouter's per-request usage accounting extension.
type OpenRouterUsageConfig struct {
	Include bool `json:"include"`
}

// UsageCostDetails reports granular OpenRouter-compatible USD cost breakdowns.
type UsageCostDetails struct {
	UpstreamInferenceCost            *float64 `json:"upstream_inference_cost,omitempty"`
	UpstreamInferencePromptCost      *float64 `json:"upstream_inference_prompt_cost,omitempty"`
	UpstreamInferenceCompletionsCost *float64 `json:"upstream_inference_completions_cost,omitempty"`
}

// AnthropicRequestExtras carries internal Anthropic Messages API request parameters
// that do not have direct OpenAI ChatCompletions equivalents.
type AnthropicRequestExtras struct {
	Container         json.RawMessage            `json:"-"`
	ContextManagement json.RawMessage            `json:"-"`
	MCPServers        json.RawMessage            `json:"-"`
	OutputConfig      json.RawMessage            `json:"-"`
	InferenceGeo      string                     `json:"-"`
	Speed             string                     `json:"-"`
	Effort            string                     `json:"-"`
	RawExtra          map[string]json.RawMessage `json:"-"`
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
	MaxTokensPerDoc *int32           `json:"max_tokens_per_doc,omitempty"`
	RankFields      []string         `json:"rank_fields,omitempty"`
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
	InputFileID        string            `json:"input_file_id"`
	Endpoint           string            `json:"endpoint"`
	CompletionWindow   string            `json:"completion_window"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	OutputExpiresAfter json.RawMessage   `json:"output_expires_after,omitempty"`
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
	Usage            json.RawMessage    `json:"usage,omitempty"`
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
	Prompt   string    `json:"prompt,omitempty"`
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
	Model             string  `json:"model,omitempty"`
	Prompt            string  `json:"prompt"`
	N                 *int32  `json:"n,omitempty"`
	Size              *string `json:"size,omitempty"`
	ResponseFormat    *string `json:"response_format,omitempty"`
	User              *string `json:"user,omitempty"`
	Background        *string `json:"background,omitempty"`
	Quality           *string `json:"quality,omitempty"`
	InputFidelity     *string `json:"input_fidelity,omitempty"`
	OutputFormat      *string `json:"output_format,omitempty"`
	OutputCompression *int32  `json:"output_compression,omitempty"`

	ImageData            []byte   `json:"-"`
	ImageFilename        string   `json:"-"`
	MaskData             []byte   `json:"-"`
	MaskFilename         string   `json:"-"`
	AdditionalImages     [][]byte `json:"-"`
	AdditionalImageNames []string `json:"-"`
}
