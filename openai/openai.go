package openai

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/utils/orderedmap"
)

// TODO(seungduk): Auto-generate this file from the OpenAI API reference.

// Reference: https://platform.openai.com/docs/api-reference/chat/create
type ChatCompletionRequest struct {
	// A list of messages comprising the conversation so far. Depending on the
	// [model](https://platform.openai.com/docs/models) you use, different message
	// types (modalities) are supported, like [text], [images], and [audio].
	Messages []Message `json:"messages"`

	Model string `json:"model"`

	// Should be between -2.0 and 2.0
	FrequencyPenalty *float32 `json:"frequency_penalty,omitempty"`

	// A JSON object that maps tokens (specified by their token ID in the
	// tokenizer) to an associated bias value from -100 to 100.
	// Values between -1 and 1 should decrease or increase likelihood of selection;
	// Values like -100 or 100 should result in a ban or exclusive selection of the relevant token.
	LogitBias map[string]float32 `json:"logit_bias,omitempty"`

	// If true, returns the log probabilities of each output token returned in the `content` of `message`.
	Logprobs *bool `json:"logprobs,omitempty"`

	// An integer between 0 and 20 specifying the number of most likely tokens to
	// return at each token position, `logprobs` must be set to `true` if this parameter is used.
	TopLogprobs *int32 `json:"top_logprobs,omitempty"`

	// Deprecated in the OpenAI API in favor of `max_completion_tokens`.
	// Not compatible with o1 series models.
	MaxTokens *int32 `json:"max_tokens,omitempty"`

	// An upper bound for the number of tokens that can be generated for a completion,
	// including visible output tokens and [reasoning tokens](https://platform.openai.com/docs/guides/reasoning).
	MaxCompletionTokens *int32 `json:"max_completion_tokens,omitempty"`

	// How many chat completion choices to generate for each input message.
	CandidateCount *int32 `json:"n,omitempty"`

	// Number between -2.0 and 2.0. Positive values penalize new tokens based on
	// whether they appear in the text so far, increasing the model's likelihood to talk about new topics.
	PresencePenalty *float32 `json:"presence_penalty,omitempty"`

	// An object specifying the format that the model must output.
	// Setting to `{ "type": "json_schema", "json_schema": {...} }` enables Structured
	// Outputs which ensures the model will match your supplied JSON schema.
	// Setting to `{ "type": "json_object" }` enables the older JSON mode, which ensures the message
	// is valid JSON. Using `json_schema` is preferred for models that support it.
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`

	Seed *int32 `json:"seed,omitempty"`

	// Specifies the latency tier to use for processing the request. This parameter is
	// relevant for customers subscribed to the scale tier service:
	// - If set to 'auto', and the Project is Scale tier enabled, the system will utilize scale tier credits until they are exhausted.
	// - If set to 'auto', and the Project is not Scale tier enabled, the request will be processed using the default service tier
	//   with a lower uptime SLA and no latency guarantee.
	// - If set to 'default', the request will be processed using the default service tier
	//   with a lower uptime SLA and no latency guarantee.
	// - When not set, the default behavior is 'auto'.
	// When this parameter is set, the response body will include the `service_tier` utilized.
	ServiceTier *string `json:"service_tier,omitempty"`

	// Up to 4 sequences where the API will stop generating further tokens. The returned text will not contain the stop sequence.
	StopSequences *StopSequences `json:"stop,omitempty"`

	// If set to true, the model response data will be streamed to the client as it is generated using server-sent events.
	Stream *bool `json:"stream,omitempty"`

	// Options for streaming response. Only set this when you set `stream: true`.
	StreamOptions *StreamOptions `json:"stream_options,omitempty"`

	// Between 0 and 2. Higher values like 0.8 will make the output more random,
	// while lower values like 0.2 will make it more focused and deterministic.
	// Generally recommend altering this or `top_p` but not both.
	Temperature *float32 `json:"temperature,omitempty"`

	// An alternative to sampling with temperature, the model considers the results of the tokens with top_p probability mass.
	// 0.1 means only the tokens comprising the top 10% probability mass are considered.
	// Generally recommend altering this or `temperature` but not both.
	TopP *float32 `json:"top_p,omitempty"`

	// Currently, only functions are supported as a tool.
	// This provides a list of functions the model may generate JSON inputs for.
	// Max of 128 functions are supported.
	Tools []Tool `json:"tools,omitempty"`

	// Controls which tool is called by the model. `none` means the model will
	// not call any tool and instead generates a message. `auto` means the model can
	// pick between generating a message or calling one or more tools. `required` means
	// the model must call one or more tools.
	// `auto` is the default if tools are present.
	ToolChoice *ToolChoice `json:"tool_choice,omitempty"`

	// Whether to enable parallel function calling during tool use.
	ParallelToolCalls *bool `json:"parallel_tool_calls,omitempty"`

	// A unique identifier representing your end-user, which can help OpenAI to monitor and detect abuse.
	User *string `json:"user,omitempty"`

	// Deprecated in favor of `tool_choice`.
	FunctionCall *LegacyFunctionChoice `json:"function_call,omitempty"`

	// Deprecated in favor of `tools`.
	Functions []LegacyFunction `json:"functions,omitempty"`

	// Required when audio output is requested with `modalities: ["audio"]`.
	Audio *Audio `json:"audio,omitempty"`

	// Maximum: 16 chars for key, 512 chars for value
	Metadata *orderedmap.Map `json:"metadata,omitempty"`

	// Output types that you would like the model to generate. Default: `["text"]`
	// To request that this model generate both text and audio responses, we can use: `["text", "audio"]`
	Modalities *[]string `json:"modalities,omitempty"`

	Prediction *Prediction `json:"prediction,omitempty"`

	// **o-series models only**
	// Constrains effort on reasoning for [reasoning models](https://platform.openai.com/docs/guides/reasoning).
	// Currently supported values are `low`, `medium`, and `high`.
	// Reducing reasoning effort can result in faster responses and fewer tokens used on reasoning in a response.
	ReasoningEffort *string `json:"reasoning_effort,omitempty"`

	// Whether or not to store the output of this chat completion request for use in
	// [model distillation](https://platform.openai.com/docs/guides/distillation)
	// or [evals](https://platform.openai.com/docs/guides/evals) products.
	Store *bool `json:"store,omitempty"`

	// OpenAI prompt caching, safety, and verbosity controls.
	PromptCacheKey       *string `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention *string `json:"prompt_cache_retention,omitempty"`
	SafetyIdentifier     *string `json:"safety_identifier,omitempty"`
	Verbosity            *string `json:"verbosity,omitempty"`

	// Sampling and modality extensions (Gemini / Anthropic / compatible providers).
	TopK               *float32 `json:"top_k,omitempty"`
	ResponseModalities []string `json:"response_modalities,omitempty"`

	// Optional prompt caching configuration (e.g., Anthropic ephemeral caching).
	CacheControl *CacheControl `json:"cache_control,omitempty"`

	// Optional extended thinking / reasoning budget configuration.
	Thinking *ThinkingConfig `json:"thinking,omitempty"`

	WebSearchOptions *WebSearchOptions `json:"web_search_options,omitempty"`

	// Optional safety threshold settings (e.g., Gemini safetySettings; stripped
	// by StripGatewayExtensions before dispatching to non-Gemini upstreams).
	SafetySettings []SafetySetting `json:"safety_settings,omitempty"`

	// OpenRouter-compatible gateway extensions (stripped before upstream dispatch).
	Models     []string               `json:"models,omitempty"`
	Provider   *ProviderRoutingPrefs  `json:"provider,omitempty"`
	Transforms []string               `json:"transforms,omitempty"`
	Reasoning  *OpenRouterReasoning   `json:"reasoning,omitempty"`
	Plugins    []OpenRouterPlugin     `json:"plugins,omitempty"`
	Route      string                 `json:"route,omitempty"`
	Usage      *OpenRouterUsageConfig `json:"usage,omitempty"`

	// Versioned prompt registry resolution extensions (stripped before upstream dispatch).
	PromptID        string            `json:"prompt_id,omitempty"`
	PromptVersion   int               `json:"prompt_version,omitempty"`
	PromptVariables map[string]string `json:"prompt_variables,omitempty"`

	// Internal Anthropic protocol pass-through metadata (never serialized on OpenAI wire).
	AnthropicBeta    string                  `json:"-"`
	AnthropicVersion string                  `json:"-"`
	AnthropicExtra   *AnthropicRequestExtras `json:"-"`
}

// SafetySetting configures provider-specific content safety blocking thresholds
// (for example, Gemini safetySettings forwarded via the canonical request).
type SafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
	Method    string `json:"method,omitempty"`
}

func (r *ChatCompletionRequest) hasGatewayExtensionsPreserveSafety() bool {
	return len(r.Models) > 0 ||
		r.Provider != nil ||
		len(r.Transforms) > 0 ||
		r.Reasoning != nil ||
		len(r.Plugins) > 0 ||
		r.Route != "" ||
		r.Usage != nil ||
		r.PromptID != "" ||
		r.PromptVersion != 0 ||
		len(r.PromptVariables) > 0
}

// StripGatewayExtensionsPreserveSafety returns a request with gateway-only
// routing, transform, and OpenRouter extension fields cleared while preserving
// SafetySettings for native Gemini upstreams (studio/vertex). Returns r directly
// without allocation when no gateway extension fields are set.
func (r *ChatCompletionRequest) StripGatewayExtensionsPreserveSafety() *ChatCompletionRequest {
	if r == nil {
		return nil
	}
	if !r.hasGatewayExtensionsPreserveSafety() {
		return r
	}
	cp := *r
	cp.Models = nil
	cp.Provider = nil
	cp.Transforms = nil
	cp.Reasoning = nil
	cp.Plugins = nil
	cp.Route = ""
	cp.Usage = nil
	cp.PromptID = ""
	cp.PromptVersion = 0
	cp.PromptVariables = nil
	return &cp
}

// StripGatewayExtensions returns a request with gateway-only routing, transform,
// and provider-specific extension fields cleared so upstream providers that
// reject unknown JSON keys never receive them. Returns r directly without
// allocation when no extension fields are set.
func (r *ChatCompletionRequest) StripGatewayExtensions() *ChatCompletionRequest {
	if r == nil {
		return nil
	}
	if !r.hasGatewayExtensionsPreserveSafety() && len(r.SafetySettings) == 0 {
		return r
	}
	cp := *r
	cp.Models = nil
	cp.Provider = nil
	cp.Transforms = nil
	cp.Reasoning = nil
	cp.Plugins = nil
	cp.Route = ""
	cp.Usage = nil
	cp.PromptID = ""
	cp.PromptVersion = 0
	cp.PromptVariables = nil
	cp.SafetySettings = nil
	return &cp
}

func (r *ChatCompletionRequest) messagesNeedOpenAIStrip() bool {
	for i := range r.Messages {
		m := &r.Messages[i]
		if m.ReasoningContent != nil || m.CacheControl != nil {
			return true
		}
		if m.Content != nil && len(m.Content.Parts) > 0 {
			for j := range m.Content.Parts {
				if m.Content.Parts[j].CacheControl != nil || m.Content.Parts[j].ThoughtSignature != "" {
					return true
				}
			}
		}
		if len(m.ToolCalls) > 0 {
			for j := range m.ToolCalls {
				if m.ToolCalls[j].ThoughtSignature != "" {
					return true
				}
			}
		}
	}
	return false
}

func (r *ChatCompletionRequest) toolsNeedOpenAIStrip() bool {
	for i := range r.Tools {
		if r.Tools[i].CacheControl != nil {
			return true
		}
	}
	return false
}

// StripOpenAIIncompatibleFields returns a request with gateway-only and
// non-OpenAI provider extension fields stripped across top-level fields,
// messages, parts, tool calls, and tools without mutating the original request.
// Returns r directly without allocation when no incompatible fields are present.
func (r *ChatCompletionRequest) StripOpenAIIncompatibleFields() *ChatCompletionRequest {
	if r == nil {
		return nil
	}
	hasTop := r.hasGatewayExtensionsPreserveSafety() ||
		len(r.SafetySettings) > 0 ||
		r.CacheControl != nil ||
		r.Thinking != nil ||
		r.TopK != nil ||
		len(r.ResponseModalities) > 0
	needMsgs := r.messagesNeedOpenAIStrip()
	needTools := r.toolsNeedOpenAIStrip()
	if !hasTop && !needMsgs && !needTools {
		return r
	}

	cp := *r
	cp.Models = nil
	cp.Provider = nil
	cp.Transforms = nil
	cp.Reasoning = nil
	cp.Plugins = nil
	cp.Route = ""
	cp.Usage = nil
	cp.PromptID = ""
	cp.PromptVersion = 0
	cp.PromptVariables = nil
	cp.SafetySettings = nil
	cp.CacheControl = nil
	cp.Thinking = nil
	cp.TopK = nil
	cp.ResponseModalities = nil

	if needMsgs {
		msgs := make([]Message, len(r.Messages))
		for i, msg := range r.Messages {
			msg.ReasoningContent = nil
			msg.CacheControl = nil
			if msg.Content != nil && len(msg.Content.Parts) > 0 {
				partNeedsStrip := false
				for j := range msg.Content.Parts {
					if msg.Content.Parts[j].CacheControl != nil || msg.Content.Parts[j].ThoughtSignature != "" {
						partNeedsStrip = true
						break
					}
				}
				if partNeedsStrip {
					contentCopy := *msg.Content
					parts := make([]Part, len(msg.Content.Parts))
					for j, part := range msg.Content.Parts {
						part.CacheControl = nil
						part.ThoughtSignature = ""
						parts[j] = part
					}
					contentCopy.Parts = parts
					msg.Content = &contentCopy
				}
			}
			if len(msg.ToolCalls) > 0 {
				tcNeedsStrip := false
				for j := range msg.ToolCalls {
					if msg.ToolCalls[j].ThoughtSignature != "" {
						tcNeedsStrip = true
						break
					}
				}
				if tcNeedsStrip {
					tcs := make([]ToolCall, len(msg.ToolCalls))
					for j, tc := range msg.ToolCalls {
						tc.ThoughtSignature = ""
						tcs[j] = tc
					}
					msg.ToolCalls = tcs
				}
			}
			msgs[i] = msg
		}
		cp.Messages = msgs
	}

	if needTools {
		tools := make([]Tool, len(r.Tools))
		for i, tool := range r.Tools {
			tool.CacheControl = nil
			tools[i] = tool
		}
		cp.Tools = tools
	}

	return &cp
}

// CacheControl configures prompt caching hints on requests or content parts.
type CacheControl struct {
	Type string  `json:"type"`
	TTL  *string `json:"ttl,omitempty"`
}

// ThinkingConfig configures extended thinking / reasoning token budgets.
type ThinkingConfig struct {
	Type            string `json:"type"`
	BudgetTokens    *int32 `json:"budget_tokens,omitempty"`
	ThinkingLevel   string `json:"thinking_level,omitempty"`
	IncludeThoughts *bool  `json:"include_thoughts,omitempty"`
	Display         string `json:"display,omitempty"`
}

type Prediction struct {
	Type    string          `json:"type"`
	Content *MessageContent `json:"content"`
}

func (p Prediction) MarshalJSON() ([]byte, error) {
	predType := p.Type
	if predType == "" {
		predType = "content"
	}
	type wirePrediction struct {
		Type    string          `json:"type"`
		Content *MessageContent `json:"content"`
	}
	return json.Marshal(wirePrediction{
		Type:    predType,
		Content: p.Content,
	})
}

func (p *Prediction) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid prediction: expected JSON object")
	}
	p.Type = raw.Type
	p.Content = nil
	trimmed := bytes.TrimSpace(raw.Content)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var content MessageContent
		if err := json.Unmarshal(trimmed, &content); err != nil {
			return fmt.Errorf("invalid prediction content: expected string or array of parts")
		}
		p.Content = &content
	}
	return nil
}

type Type string

type WebSearchOptions struct {
	SearchContextSize *string       `json:"search_context_size,omitempty"`
	UserLocation      *UserLocation `json:"user_location,omitempty"`
}

type UserLocation struct {
	Type        string       `json:"type"`
	Approximate *Approximate `json:"approximate,omitempty"`
}

func (u *UserLocation) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*u = UserLocation{}
		return nil
	}
	if trimmed[0] == '"' {
		var legacy string
		if err := json.Unmarshal(trimmed, &legacy); err != nil {
			return fmt.Errorf("invalid user_location: expected object or string")
		}
		*u = UserLocation{}
		if legacy != "" {
			country := legacy
			u.Type = "approximate"
			u.Approximate = &Approximate{Country: &country}
		}
		return nil
	}
	type alias UserLocation
	var obj alias
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return fmt.Errorf("invalid user_location: expected object or string")
	}
	*u = UserLocation(obj)
	return nil
}

type Approximate struct {
	City     *string `json:"city,omitempty"`
	Country  *string `json:"country,omitempty"`
	Region   *string `json:"region,omitempty"`
	Timezone *string `json:"timezone,omitempty"` // Use IANA (Internet Assigned Numbers Authority) timezone of the user
}

type StopSequences struct {
	Sequences []string `json:"tokens"`
}

func (ss *StopSequences) MarshalJSON() ([]byte, error) {
	return json.Marshal(ss.Sequences)
}

func (ss *StopSequences) UnmarshalJSON(data []byte) error {
	var sequences []string
	if err := json.Unmarshal(data, &sequences); err == nil {
		ss.Sequences = sequences
		return nil
	}

	var sequence string
	if err := json.Unmarshal(data, &sequence); err == nil {
		ss.Sequences = []string{sequence}
		return nil
	}
	return fmt.Errorf("invalid stop: expected string or array of strings")
}

type Tool struct {
	Type         string          `json:"type"`
	Function     FunctionTool    `json:"function"`
	CacheControl *CacheControl   `json:"cache_control,omitempty"`
	Custom       json.RawMessage `json:"custom,omitempty"`
	RawAnthropic json.RawMessage `json:"-"`
}

func (t Tool) MarshalJSON() ([]byte, error) {
	if len(t.Custom) > 0 && t.Function == (FunctionTool{}) {
		type wireCustomTool struct {
			Type         string          `json:"type"`
			CacheControl *CacheControl   `json:"cache_control,omitempty"`
			Custom       json.RawMessage `json:"custom,omitempty"`
		}
		return json.Marshal(wireCustomTool{
			Type:         t.Type,
			CacheControl: t.CacheControl,
			Custom:       t.Custom,
		})
	}
	type toolAlias Tool
	return json.Marshal(toolAlias(t))
}

type ToolChoice struct {
	Value  *ToolChoiceValue
	Struct *ToolChoiceStruct
}

type Audio struct {
	Format string `json:"format"` // Must be one of wav, mp3, flac, opus, or pcm16
	Voice  string `json:"voice"`  // Supported voices are alloy, ash, ballad, coral, echo, sage, and shimmer
}

type ToolChoiceValue string

const (
	ToolChoiceUnspecified ToolChoiceValue = ""
	ToolChoiceNone        ToolChoiceValue = "none"
	ToolChoiceAuto        ToolChoiceValue = "auto"
	ToolChoiceRequired    ToolChoiceValue = "required"
)

type ToolChoiceStruct struct {
	Type         string          `json:"type"`
	Function     *Function       `json:"function,omitempty"`
	AllowedTools json.RawMessage `json:"allowed_tools,omitempty"`
	Custom       json.RawMessage `json:"custom,omitempty"`
}

func (tc *ToolChoice) MarshalJSON() ([]byte, error) {
	if tc == nil {
		return []byte("null"), nil
	}
	if tc.Value != nil {
		return json.Marshal(tc.Value)
	}
	if tc.Struct != nil {
		return json.Marshal(tc.Struct)
	}
	return []byte("null"), nil
}

func (tc *ToolChoice) UnmarshalJSON(data []byte) error {
	tc.Value = nil
	tc.Struct = nil
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var stringValue string
	if err := json.Unmarshal(trimmed, &stringValue); err == nil {
		choiceValue := ToolChoiceValue(stringValue)
		tc.Value = &choiceValue
		return nil
	}

	var objectValue ToolChoiceStruct
	if err := json.Unmarshal(trimmed, &objectValue); err == nil {
		tc.Struct = &objectValue
		return nil
	}
	return fmt.Errorf("invalid tool_choice: expected string or object")
}

type LegacyFunction struct {
	Name        string          `json:"name"`
	Description *string         `json:"description,omitempty"`
	Parameters  *orderedmap.Map `json:"parameters,omitempty"`
}

type Function struct {
	Name string `json:"name"`
}

type LegacyFunctionChoice struct {
	Value    *string
	Function *Function
}

func (fc *LegacyFunctionChoice) MarshalJSON() ([]byte, error) {
	if fc == nil {
		return []byte("null"), nil
	}
	if fc.Value != nil {
		return json.Marshal(fc.Value)
	}
	if fc.Function != nil {
		return json.Marshal(fc.Function)
	}
	return []byte("null"), nil
}

func (fc *LegacyFunctionChoice) UnmarshalJSON(data []byte) error {
	fc.Value = nil
	fc.Function = nil
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var stringValue string
	if err := json.Unmarshal(trimmed, &stringValue); err == nil {
		fc.Value = &stringValue
		return nil
	}

	var objectValue Function
	if err := json.Unmarshal(trimmed, &objectValue); err == nil {
		fc.Function = &objectValue
		return nil
	}
	return fmt.Errorf("invalid function_call: expected string or object")
}

type FunctionTool struct {
	Name        string          `json:"name"`
	Description *string         `json:"description,omitempty"`
	Parameters  *orderedmap.Map `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// ThinkingBlock represents an Anthropic extended thinking or redacted thinking block.
type ThinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

type Message struct {
	Role string `json:"role"`
	// When the role is "tool" or "function", the content must be a JSON string.
	Content          *MessageContent `json:"content"`
	ReasoningContent *string         `json:"reasoning_content,omitempty"`
	ThinkingBlocks   []ThinkingBlock `json:"-"`
	IsError          *bool           `json:"-"`
	CacheControl     *CacheControl   `json:"cache_control,omitempty"`
	Name             *string         `json:"name,omitempty"`
	Refusal          *string         `json:"refusal,omitempty"`
	ToolCalls        []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallId       *string         `json:"tool_call_id,omitempty"`
	FunctionCall     *FunctionCall   `json:"function_call,omitempty"`
	Annotations      *[]Annotation   `json:"annotations,omitempty"`
	Audio            *AudioResponse  `json:"audio,omitempty"`
}

var reasoningJSONKey = []byte(`"reasoning"`)

func trimJSONSpace(b []byte) []byte {
	start := 0
	for start < len(b) {
		c := b[start]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			break
		}
		start++
	}
	end := len(b)
	for end > start {
		c := b[end-1]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			break
		}
		end--
	}
	return b[start:end]
}

// scanSimpleJSONStringBytes scans an unescaped printable ASCII JSON string
// starting at b[pos] == '"' without allocating a Go string copy.
func scanSimpleJSONStringBytes(b []byte, pos int) ([]byte, int, bool) {
	if pos >= len(b) || b[pos] != '"' {
		return nil, 0, false
	}
	start := pos + 1
	i := start
	for i < len(b) {
		c := b[i]
		if c == '"' {
			return b[start:i], i + 1, true
		}
		if c < 0x20 || c >= 0x7f || c == '\\' {
			return nil, 0, false
		}
		i++
	}
	return nil, 0, false
}

func internMessageRoleBytes(b []byte) string {
	switch string(b) {
	case "user":
		return "user"
	case "assistant":
		return "assistant"
	case "system":
		return "system"
	case "developer":
		return "developer"
	case "tool":
		return "tool"
	default:
		return string(b)
	}
}

type messageContentStringHolder struct {
	mc MessageContent
	s  string
}

func skipJSONWS(b []byte, pos int) int {
	for pos < len(b) {
		c := b[pos]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			break
		}
		pos++
	}
	return pos
}

// tryFastUnmarshalSimpleMessage decodes common {"role":"...","content":"..."}
// messages with unescaped ASCII strings in a single pass without nested JSON
// decoder state allocations. Falls back to full json.Unmarshal for any other shape.
func tryFastUnmarshalSimpleMessage(data []byte, m *Message) bool {
	pos := skipJSONWS(data, 0)
	if pos >= len(data) || data[pos] != '{' {
		return false
	}
	pos = skipJSONWS(data, pos+1)
	if pos >= len(data) {
		return false
	}

	var (
		roleBytes    []byte
		contentBytes []byte
		hasContent   bool
		hasRole      bool
	)
	if data[pos] == '}' {
		pos = skipJSONWS(data, pos+1)
		if pos != len(data) {
			return false
		}
		*m = Message{}
		return true
	}

	for {
		keyBytes, nextPos, ok := scanSimpleJSONStringBytes(data, pos)
		if !ok {
			return false
		}
		pos = skipJSONWS(data, nextPos)
		if pos >= len(data) || data[pos] != ':' {
			return false
		}
		pos = skipJSONWS(data, pos+1)
		valBytes, afterVal, ok := scanSimpleJSONStringBytes(data, pos)
		if !ok {
			return false
		}
		switch string(keyBytes) {
		case "role":
			roleBytes = valBytes
			hasRole = true
		case "content":
			contentBytes = valBytes
			hasContent = true
		default:
			return false
		}
		pos = skipJSONWS(data, afterVal)
		if pos >= len(data) {
			return false
		}
		if data[pos] == ',' {
			pos = skipJSONWS(data, pos+1)
			continue
		}
		if data[pos] == '}' {
			pos = skipJSONWS(data, pos+1)
			if pos != len(data) {
				return false
			}
			break
		}
		return false
	}

	*m = Message{}
	if hasRole {
		m.Role = internMessageRoleBytes(roleBytes)
	}
	if hasContent {
		holder := &messageContentStringHolder{s: string(contentBytes)}
		holder.mc.String = &holder.s
		m.Content = &holder.mc
	}
	return true
}

func (m *Message) UnmarshalJSON(data []byte) error {
	if tryFastUnmarshalSimpleMessage(data, m) {
		return nil
	}
	type messageAlias Message
	if !bytes.Contains(data, reasoningJSONKey) {
		var alias messageAlias
		if err := json.Unmarshal(data, &alias); err != nil {
			return err
		}
		*m = Message(alias)
		return nil
	}
	var raw struct {
		messageAlias
		Reasoning *string `json:"reasoning,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*m = Message(raw.messageAlias)
	if (m.ReasoningContent == nil || *m.ReasoningContent == "") && raw.Reasoning != nil {
		if m.ReasoningContent == nil || *raw.Reasoning != "" {
			m.ReasoningContent = raw.Reasoning
		}
	}
	return nil
}

type Annotation struct {
	Type        string       `json:"type"`
	UrlCitation *UrlCitation `json:"url_citation,omitempty"`
}

type UrlCitation struct {
	EndIndex   int    `json:"end_index"`
	StartIndex int    `json:"start_index"`
	Title      string `json:"title"`
	Url        string `json:"url"`
}

type AudioResponse struct {
	Data       *string `json:"data"`
	ExpiresAt  *int64  `json:"expires_at"`
	Id         *string `json:"id"`
	Transcript *string `json:"transcript"`
}

type MessageContent struct {
	String *string
	Parts  []Part
}

func (sop *MessageContent) MarshalJSON() ([]byte, error) {
	if sop.String != nil {
		return json.Marshal(sop.String)
	}
	return json.Marshal(sop.Parts)
}

func (sop *MessageContent) UnmarshalJSON(data []byte) error {
	trimmed := trimJSONSpace(data)
	if len(trimmed) == 0 {
		return fmt.Errorf("invalid message content: expected string or array of parts")
	}
	switch trimmed[0] {
	case '"':
		if rawBytes, end, ok := scanSimpleJSONStringBytes(trimmed, 0); ok && end == len(trimmed) {
			s := string(rawBytes)
			sop.String = &s
			return nil
		}
		var stringValue string
		if err := json.Unmarshal(trimmed, &stringValue); err == nil {
			sop.String = &stringValue
			return nil
		}
		return fmt.Errorf("invalid message content: expected string or array of parts")
	case '[':
		var parts []Part
		if err := json.Unmarshal(trimmed, &parts); err == nil {
			sop.Parts = parts
			return nil
		}
		return fmt.Errorf("invalid message content: expected string or array of parts")
	case 'n':
		if len(trimmed) == 4 && string(trimmed) == "null" {
			var empty string
			sop.String = &empty
			return nil
		}
	}
	return fmt.Errorf("invalid message content: expected string or array of parts")
}

// ImageURL represents the standard OpenAI image_url content payload.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// InputAudio represents the standard OpenAI input_audio content payload.
type InputAudio struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

// FilePart represents the standard OpenAI file content payload.
type FilePart struct {
	FileID   string `json:"file_id,omitempty"`
	FileData string `json:"file_data,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// DocumentPart represents a document content payload (e.g., PDF or plain-text document).
type DocumentPart struct {
	SourceType       string `json:"source_type,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	Data             string `json:"data,omitempty"`
	URL              string `json:"url,omitempty"`
	Text             string `json:"text,omitempty"`
	FileID           string `json:"file_id,omitempty"`
	Title            string `json:"title,omitempty"`
	Context          string `json:"context,omitempty"`
	CitationsEnabled *bool  `json:"citations_enabled,omitempty"`
}

type Part struct {
	Type             string        `json:"type"`
	Text             *string       `json:"text,omitempty"`
	ImageURL         *ImageURL     `json:"image_url,omitempty"`
	InputAudio       *InputAudio   `json:"input_audio,omitempty"`
	File             *FilePart     `json:"file,omitempty"`
	Refusal          *string       `json:"refusal,omitempty"`
	Document         *DocumentPart `json:"document,omitempty"`
	Content          Content       `json:"content,omitempty"`
	CacheControl     *CacheControl `json:"cache_control,omitempty"`
	ThoughtSignature string        `json:"thought_signature,omitempty"`
}

// GetText returns the text content from either the standard OpenAI "text" field
// or the legacy nested Content.TextContent field.
func (p Part) GetText() string {
	if p.Text != nil {
		return *p.Text
	}
	if p.Content.TextContent != nil {
		return p.Content.TextContent.Text
	}
	return ""
}

// SetText updates both the standard OpenAI Text field and the legacy nested
// Content.TextContent field so masking, transforms, and JSON serialization
// never diverge.
func (p *Part) SetText(text string) {
	if p == nil {
		return
	}
	t := text
	p.Text = &t
	p.Content.TextContent = &TextContent{Text: t}
}

// HasText reports whether this part carries text content.
func (p Part) HasText() bool {
	return p.Text != nil || p.Content.TextContent != nil
}

// GetImageURL returns the ImageURL from either the standard OpenAI "image_url"
// field or the legacy nested Content.ImageContent field.
func (p Part) GetImageURL() *ImageURL {
	if p.ImageURL != nil {
		return p.ImageURL
	}
	if p.Content.ImageContent != nil {
		return &ImageURL{
			URL:    p.Content.ImageContent.Url,
			Detail: p.Content.ImageContent.Detail,
		}
	}
	return nil
}

func (p Part) MarshalJSON() ([]byte, error) {
	switch p.Type {
	case "text":
		type wireTextPart struct {
			Type             string        `json:"type"`
			Text             string        `json:"text"`
			CacheControl     *CacheControl `json:"cache_control,omitempty"`
			ThoughtSignature string        `json:"thought_signature,omitempty"`
		}
		return json.Marshal(wireTextPart{
			Type:             "text",
			Text:             p.GetText(),
			CacheControl:     p.CacheControl,
			ThoughtSignature: p.ThoughtSignature,
		})
	case "thought":
		type wireThoughtPart struct {
			Type             string        `json:"type"`
			Text             *string       `json:"text,omitempty"`
			CacheControl     *CacheControl `json:"cache_control,omitempty"`
			ThoughtSignature string        `json:"thought_signature,omitempty"`
		}
		textPtr := p.Text
		if textPtr == nil && p.Content.TextContent != nil {
			t := p.Content.TextContent.Text
			textPtr = &t
		}
		return json.Marshal(wireThoughtPart{
			Type:             "thought",
			Text:             textPtr,
			CacheControl:     p.CacheControl,
			ThoughtSignature: p.ThoughtSignature,
		})
	case "image_url", "image":
		imgURL := p.GetImageURL()
		if imgURL == nil {
			return nil, fmt.Errorf("image part missing image_url")
		}
		type wireImagePart struct {
			Type             string        `json:"type"`
			ImageURL         *ImageURL     `json:"image_url"`
			CacheControl     *CacheControl `json:"cache_control,omitempty"`
			ThoughtSignature string        `json:"thought_signature,omitempty"`
		}
		return json.Marshal(wireImagePart{
			Type:             "image_url",
			ImageURL:         imgURL,
			CacheControl:     p.CacheControl,
			ThoughtSignature: p.ThoughtSignature,
		})
	case "input_audio":
		if p.InputAudio == nil {
			return nil, fmt.Errorf("input_audio part missing input_audio")
		}
		type wireInputAudioPart struct {
			Type             string        `json:"type"`
			InputAudio       *InputAudio   `json:"input_audio"`
			CacheControl     *CacheControl `json:"cache_control,omitempty"`
			ThoughtSignature string        `json:"thought_signature,omitempty"`
		}
		return json.Marshal(wireInputAudioPart{
			Type:             "input_audio",
			InputAudio:       p.InputAudio,
			CacheControl:     p.CacheControl,
			ThoughtSignature: p.ThoughtSignature,
		})
	case "file":
		if p.File == nil {
			return nil, fmt.Errorf("file part missing file")
		}
		type wireFilePart struct {
			Type             string        `json:"type"`
			File             *FilePart     `json:"file"`
			CacheControl     *CacheControl `json:"cache_control,omitempty"`
			ThoughtSignature string        `json:"thought_signature,omitempty"`
		}
		return json.Marshal(wireFilePart{
			Type:             "file",
			File:             p.File,
			CacheControl:     p.CacheControl,
			ThoughtSignature: p.ThoughtSignature,
		})
	case "refusal":
		if p.Refusal == nil {
			return nil, fmt.Errorf("refusal part missing refusal")
		}
		type wireRefusalPart struct {
			Type             string        `json:"type"`
			Refusal          string        `json:"refusal"`
			CacheControl     *CacheControl `json:"cache_control,omitempty"`
			ThoughtSignature string        `json:"thought_signature,omitempty"`
		}
		return json.Marshal(wireRefusalPart{
			Type:             "refusal",
			Refusal:          *p.Refusal,
			CacheControl:     p.CacheControl,
			ThoughtSignature: p.ThoughtSignature,
		})
	case "document":
		if p.Document == nil {
			return nil, fmt.Errorf("document part missing document")
		}
		type wireDocumentPart struct {
			Type             string        `json:"type"`
			Document         *DocumentPart `json:"document"`
			CacheControl     *CacheControl `json:"cache_control,omitempty"`
			ThoughtSignature string        `json:"thought_signature,omitempty"`
		}
		return json.Marshal(wireDocumentPart{
			Type:             "document",
			Document:         p.Document,
			CacheControl:     p.CacheControl,
			ThoughtSignature: p.ThoughtSignature,
		})
	default:
		type wireGenericPart struct {
			Type             string        `json:"type"`
			Text             *string       `json:"text,omitempty"`
			ImageURL         *ImageURL     `json:"image_url,omitempty"`
			InputAudio       *InputAudio   `json:"input_audio,omitempty"`
			File             *FilePart     `json:"file,omitempty"`
			Refusal          *string       `json:"refusal,omitempty"`
			Document         *DocumentPart `json:"document,omitempty"`
			CacheControl     *CacheControl `json:"cache_control,omitempty"`
			ThoughtSignature string        `json:"thought_signature,omitempty"`
		}
		return json.Marshal(wireGenericPart{
			Type:             p.Type,
			Text:             p.Text,
			ImageURL:         p.ImageURL,
			InputAudio:       p.InputAudio,
			File:             p.File,
			Refusal:          p.Refusal,
			Document:         p.Document,
			CacheControl:     p.CacheControl,
			ThoughtSignature: p.ThoughtSignature,
		})
	}
}

func (p *Part) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type             string          `json:"type"`
		Text             *string         `json:"text"`
		ImageURL         *ImageURL       `json:"image_url"`
		InputAudio       *InputAudio     `json:"input_audio"`
		File             *FilePart       `json:"file"`
		Refusal          *string         `json:"refusal"`
		Document         *DocumentPart   `json:"document"`
		Content          json.RawMessage `json:"content"`
		CacheControl     *CacheControl   `json:"cache_control"`
		ThoughtSignature string          `json:"thought_signature"`
		Source           *struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
			Text      string `json:"text"`
			FileID    string `json:"file_id"`
		} `json:"source"`
		Title     string `json:"title"`
		Context   string `json:"context"`
		Citations *struct {
			Enabled bool `json:"enabled"`
		} `json:"citations"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid content part: expected JSON object")
	}
	p.Type = raw.Type
	p.CacheControl = raw.CacheControl
	p.ThoughtSignature = raw.ThoughtSignature
	p.Text = nil
	p.ImageURL = nil
	p.InputAudio = nil
	p.File = nil
	p.Refusal = nil
	p.Document = nil
	p.Content = Content{}

	switch raw.Type {
	case "text":
		if raw.Text != nil {
			text := *raw.Text
			p.Text = &text
			p.Content.TextContent = &TextContent{Text: text}
			return nil
		}
		if len(raw.Content) > 0 && string(raw.Content) != "null" {
			var textContent TextContent
			if err := json.Unmarshal(raw.Content, &textContent); err != nil {
				return fmt.Errorf("invalid text content: expected object with non-empty text field")
			}
			text := textContent.Text
			p.Text = &text
			p.Content.TextContent = &textContent
			return nil
		}
		return fmt.Errorf("invalid text content: missing text field")
	case "thought":
		if raw.Text != nil {
			text := *raw.Text
			p.Text = &text
			p.Content.TextContent = &TextContent{Text: text}
			return nil
		}
		if len(raw.Content) > 0 && string(raw.Content) != "null" {
			var textContent TextContent
			if err := json.Unmarshal(raw.Content, &textContent); err != nil {
				return fmt.Errorf("invalid thought content: expected object with non-empty text field")
			}
			text := textContent.Text
			p.Text = &text
			p.Content.TextContent = &textContent
			return nil
		}
		if raw.ThoughtSignature != "" {
			return nil
		}
		return fmt.Errorf("invalid thought content: missing text or thought_signature")
	case "image_url":
		if raw.ImageURL == nil {
			return fmt.Errorf("invalid image_url content: missing image_url field")
		}
		if strings.TrimSpace(raw.ImageURL.URL) == "" {
			return fmt.Errorf("invalid image_url content: empty url")
		}
		p.ImageURL = raw.ImageURL
		p.Content.ImageContent = &ImageContent{
			Url:    raw.ImageURL.URL,
			Detail: raw.ImageURL.Detail,
		}
		return nil
	case "image":
		if raw.ImageURL != nil {
			if strings.TrimSpace(raw.ImageURL.URL) == "" {
				return fmt.Errorf("invalid image content: empty url")
			}
			p.ImageURL = raw.ImageURL
			p.Content.ImageContent = &ImageContent{
				Url:    raw.ImageURL.URL,
				Detail: raw.ImageURL.Detail,
			}
			return nil
		}
		var imageContent ImageContent
		if err := json.Unmarshal(raw.Content, &imageContent); err != nil {
			return fmt.Errorf("invalid image content: expected object with non-empty url field")
		}
		p.Content.ImageContent = &imageContent
		p.ImageURL = &ImageURL{
			URL:    imageContent.Url,
			Detail: imageContent.Detail,
		}
		return nil
	case "input_audio":
		if raw.InputAudio == nil {
			return fmt.Errorf("invalid input_audio content: missing input_audio field")
		}
		if strings.TrimSpace(raw.InputAudio.Data) == "" || strings.TrimSpace(raw.InputAudio.Format) == "" {
			return fmt.Errorf("invalid input_audio content: data and format are required")
		}
		p.InputAudio = raw.InputAudio
		return nil
	case "file":
		if raw.File == nil {
			return fmt.Errorf("invalid file content: missing file field")
		}
		if strings.TrimSpace(raw.File.FileID) == "" && strings.TrimSpace(raw.File.FileData) == "" {
			return fmt.Errorf("invalid file content: file_id or file_data is required")
		}
		p.File = raw.File
		return nil
	case "refusal":
		if raw.Refusal == nil {
			return fmt.Errorf("invalid refusal content: missing refusal field")
		}
		refusal := *raw.Refusal
		p.Refusal = &refusal
		return nil
	case "document":
		if raw.Document != nil {
			if strings.TrimSpace(raw.Document.Data) == "" &&
				strings.TrimSpace(raw.Document.URL) == "" &&
				strings.TrimSpace(raw.Document.Text) == "" &&
				strings.TrimSpace(raw.Document.FileID) == "" {
				return fmt.Errorf("invalid document content: missing document source")
			}
			p.Document = raw.Document
			return nil
		}
		if raw.Source != nil {
			doc := &DocumentPart{
				SourceType: raw.Source.Type,
				MediaType:  raw.Source.MediaType,
				Data:       raw.Source.Data,
				URL:        raw.Source.URL,
				Text:       raw.Source.Text,
				FileID:     raw.Source.FileID,
				Title:      raw.Title,
				Context:    raw.Context,
			}
			if raw.Citations != nil {
				enabled := raw.Citations.Enabled
				doc.CitationsEnabled = &enabled
			}
			if strings.TrimSpace(doc.Data) == "" &&
				strings.TrimSpace(doc.URL) == "" &&
				strings.TrimSpace(doc.Text) == "" &&
				strings.TrimSpace(doc.FileID) == "" {
				return fmt.Errorf("invalid document content: missing document source")
			}
			p.Document = doc
			return nil
		}
		return fmt.Errorf("invalid document content: missing document field")
	default:
		return fmt.Errorf("invalid content part: unsupported type")
	}
}

type Content struct {
	TextContent  *TextContent
	ImageContent *ImageContent
}

func (p *Content) MarshalJSON() ([]byte, error) {
	if p.TextContent != nil {
		return json.Marshal(p.TextContent)
	}
	return json.Marshal(p.ImageContent)
}

type TextContent struct {
	Text string `json:"text"`
}

func (tc *TextContent) UnmarshalJSON(data []byte) error {
	// New struct is needed so that the unmarshaler
	// does not return error when there are additional fields.
	var raw struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid text content: expected JSON object")
	}
	if raw.Text == "" {
		return fmt.Errorf("empty text content")
	}
	tc.Text = raw.Text
	return nil
}

type ImageContent struct {
	Url    string `json:"url"`
	Detail string `json:"detail"`
}

func (ic *ImageContent) UnmarshalJSON(data []byte) error {
	// New struct is needed so that the unmarshaler
	// does not return error when there are additional fields.
	var raw struct {
		Url    string `json:"url"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid image content: expected JSON object")
	}
	if raw.Url == "" {
		return fmt.Errorf("empty url content")
	}
	ic.Url = raw.Url
	ic.Detail = raw.Detail
	return nil
}

type ToolCall struct {
	Id               string        `json:"id"`
	Type             string        `json:"type"`
	Function         *FunctionCall `json:"function,omitempty"`
	ThoughtSignature string        `json:"thought_signature,omitempty"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ResponseFormat struct {
	Type       string      `json:"type"`
	JsonSchema *JsonSchema `json:"json_schema,omitempty"`
}

type JsonSchema struct {
	Description *string         `json:"description,omitempty"`
	Name        string          `json:"name"`
	Schema      *orderedmap.Map `json:"schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type ChatCompletionResponse struct {
	Id                string   `json:"id"`
	Choices           []Choice `json:"choices"`
	Created           int64    `json:"created"`
	Model             string   `json:"model"`
	ServiceTier       *string  `json:"service_tier,omitempty"`
	SystemFingerprint string   `json:"system_fingerprint"`
	Object            string   `json:"object"`
	Usage             Usage    `json:"usage"`
}

type Choice struct {
	Index         int32     `json:"index"`
	Message       Message   `json:"message"`
	Logprobs      *Logprobs `json:"logprobs"`
	FinishReason  string    `json:"finish_reason"`
	RawStopReason string    `json:"-"`
	StopSequence  *string   `json:"-"`
}

type Logprobs struct {
	Content []Logprob `json:"content,omitempty"`
	Refusal []Logprob `json:"refusal,omitempty"`
}

type Logprob struct {
	Token       string       `json:"token"`
	Logprob     float32      `json:"logprob"`
	Bytes       []int        `json:"bytes,omitempty"`
	TopLogprobs []TopLogprob `json:"top_logprobs,omitempty"`
}

type TopLogprob struct {
	Token   string  `json:"token"`
	Logprob float32 `json:"logprob"`
	Bytes   []int   `json:"bytes,omitempty"`
}

type Usage struct {
	PromptTokens            int32                    `json:"prompt_tokens"`
	CompletionTokens        int32                    `json:"completion_tokens"`
	TotalTokens             int32                    `json:"total_tokens"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	Cost                    *float64                 `json:"cost,omitempty"`
	CostDetails             *UsageCostDetails        `json:"cost_details,omitempty"`
	IsBYOK                  *bool                    `json:"is_byok,omitempty"`
}

type CompletionTokensDetails struct {
	ReasoningTokens          int32 `json:"reasoning_tokens,omitempty"`
	AcceptedPredictionTokens int32 `json:"accepted_prediction_tokens,omitempty"`
	AudioTokens              int32 `json:"audio_tokens,omitempty"`
	RejectedPredictionTokens int32 `json:"rejected_prediction_tokens,omitempty"`
}

type PromptTokensDetails struct {
	AudioTokens           int32 `json:"audio_tokens,omitempty"`
	CachedTokens          int32 `json:"cached_tokens,omitempty"`
	CacheCreationTokens   int32 `json:"cache_creation_tokens,omitempty"`
	CacheCreation5mTokens int32 `json:"cache_creation_5m_tokens,omitempty"`
	CacheCreation1hTokens int32 `json:"cache_creation_1h_tokens,omitempty"`
}

type StreamOptions struct {
	IncludeUsage       *bool `json:"include_usage,omitempty"`
	IncludeObfuscation *bool `json:"include_obfuscation,omitempty"`
}

type ChatCompletionStreamResponse struct {
	Id                string        `json:"id"`
	Object            string        `json:"object"`
	Created           int64         `json:"created"`
	Model             string        `json:"model"`
	ServiceTier       *string       `json:"service_tier,omitempty"`
	SystemFingerprint string        `json:"system_fingerprint"`
	Choices           []ChoiceDelta `json:"choices"`
	Usage             *Usage        `json:"usage,omitempty"`
}

type ChoiceDelta struct {
	Index         int32        `json:"index"`
	Delta         MessageDelta `json:"delta"`
	Logprobs      *Logprobs    `json:"logprobs,omitempty"`
	FinishReason  *string      `json:"finish_reason"`
	RawStopReason string       `json:"-"`
	StopSequence  *string      `json:"-"`
}

type MessageDelta struct {
	Role                 *string         `json:"role,omitempty"`
	Content              *string         `json:"content,omitempty"`
	ReasoningContent     *string         `json:"reasoning_content,omitempty"`
	ThoughtSignature     *string         `json:"thought_signature,omitempty"`
	Refusal              *string         `json:"refusal,omitempty"`
	ToolCalls            []ToolCallDelta `json:"tool_calls,omitempty"`
	FunctionCall         *FunctionCall   `json:"function_call,omitempty"`
	Audio                *AudioResponse  `json:"audio,omitempty"`
	RedactedThinkingData *string         `json:"-"`
}

func (d *MessageDelta) UnmarshalJSON(data []byte) error {
	type messageDeltaAlias MessageDelta
	var raw struct {
		messageDeltaAlias
		Reasoning *string `json:"reasoning,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*d = MessageDelta(raw.messageDeltaAlias)
	if (d.ReasoningContent == nil || *d.ReasoningContent == "") && raw.Reasoning != nil {
		if d.ReasoningContent == nil || *raw.Reasoning != "" {
			d.ReasoningContent = raw.Reasoning
		}
	}
	return nil
}

type ToolCallDelta struct {
	Index            *int32        `json:"index,omitempty"`
	Id               *string       `json:"id,omitempty"`
	Type             *string       `json:"type,omitempty"`
	Function         *FunctionCall `json:"function,omitempty"`
	ThoughtSignature string        `json:"thought_signature,omitempty"`
}

const openAIHexDigits = "0123456789abcdef"

var (
	chatcmplSeedOnce sync.Once
	chatcmplSeed     [8]byte
	chatcmplSeq      atomic.Uint64
)

func nextChatCompletionID() string {
	chatcmplSeedOnce.Do(func() {
		if _, err := rand.Read(chatcmplSeed[:]); err != nil {
			binary.LittleEndian.PutUint64(chatcmplSeed[:], uint64(time.Now().UnixNano())) // #nosec G115 -- fallback non-crypto seed
		}
	})
	var buf [41]byte
	copy(buf[:9], "chatcmpl-")
	for i := 0; i < 8; i++ {
		b := chatcmplSeed[i]
		buf[9+i*2] = openAIHexDigits[b>>4]
		buf[10+i*2] = openAIHexDigits[b&0x0f]
	}
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], chatcmplSeq.Add(1))
	for i := 0; i < 8; i++ {
		b := seqBuf[i]
		buf[25+i*2] = openAIHexDigits[b>>4]
		buf[26+i*2] = openAIHexDigits[b&0x0f]
	}
	return string(buf[:])
}

func appendOpenAIJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', openAIHexDigits[b>>4], openAIHexDigits[b&0x0f])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\ufffd`...)
			i += size
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, '\\', 'u', '2', '0', '2', openAIHexDigits[r&0x0f])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

// AppendStreamChunkJSON encodes common single-choice text/reasoning streaming
// chunks directly onto dst without reflection or json.Encoder allocations.
// Returns (dst, false) for chunks with complex fields (usage, tool_calls,
// function_call, logprobs, audio, refusal, service_tier, multiple choices) so
// callers can fall back to standard JSON encoding.
func AppendStreamChunkJSON(dst []byte, chunk *ChatCompletionStreamResponse) ([]byte, bool) {
	if chunk == nil || chunk.ServiceTier != nil || chunk.Usage != nil || len(chunk.Choices) != 1 {
		return dst, false
	}
	c := &chunk.Choices[0]
	d := &c.Delta
	if c.Logprobs != nil || d.ThoughtSignature != nil || d.Refusal != nil ||
		len(d.ToolCalls) > 0 || d.FunctionCall != nil || d.Audio != nil {
		return dst, false
	}

	dst = append(dst, `{"id":`...)
	dst = appendOpenAIJSONString(dst, chunk.Id)
	dst = append(dst, `,"object":`...)
	dst = appendOpenAIJSONString(dst, chunk.Object)
	dst = append(dst, `,"created":`...)
	dst = strconv.AppendInt(dst, chunk.Created, 10)
	dst = append(dst, `,"model":`...)
	dst = appendOpenAIJSONString(dst, chunk.Model)
	dst = append(dst, `,"system_fingerprint":`...)
	dst = appendOpenAIJSONString(dst, chunk.SystemFingerprint)
	dst = append(dst, `,"choices":[{"index":`...)
	dst = strconv.AppendInt(dst, int64(c.Index), 10)
	dst = append(dst, `,"delta":{`...)
	needComma := false
	if d.Role != nil {
		dst = append(dst, `"role":`...)
		dst = appendOpenAIJSONString(dst, *d.Role)
		needComma = true
	}
	if d.Content != nil {
		if needComma {
			dst = append(dst, ',')
		}
		dst = append(dst, `"content":`...)
		dst = appendOpenAIJSONString(dst, *d.Content)
		needComma = true
	}
	if d.ReasoningContent != nil {
		if needComma {
			dst = append(dst, ',')
		}
		dst = append(dst, `"reasoning_content":`...)
		dst = appendOpenAIJSONString(dst, *d.ReasoningContent)
	}
	dst = append(dst, `},"finish_reason":`...)
	if c.FinishReason != nil {
		dst = appendOpenAIJSONString(dst, *c.FinishReason)
	} else {
		dst = append(dst, "null"...)
	}
	dst = append(dst, `}]}`...)
	return dst, true
}

func FinalizeResponse(provider string, region string, model string, response *ChatCompletionResponse) *ChatCompletionResponse {
	response.Id = nextChatCompletionID()
	response.Created = time.Now().Unix()
	response.Model = model
	response.ServiceTier = nil
	response.SystemFingerprint = "open-gemini/" + provider + "/" + region + "/" + model
	response.Object = "chat.completion"
	return response
}

func FinalizeStreamResponse(provider string, region string, model string, response *ChatCompletionStreamResponse) *ChatCompletionStreamResponse {
	if response.Id == "" {
		response.Id = nextChatCompletionID()
	}
	if response.Created == 0 {
		response.Created = time.Now().Unix()
	}
	response.Model = model
	response.ServiceTier = nil
	response.SystemFingerprint = "open-gemini/" + provider + "/" + region + "/" + model
	response.Object = "chat.completion.chunk"
	return response
}

type EmbeddingRequest struct {
	Input          []string `json:"input"`
	InputTokens    [][]int  `json:"-"`
	Model          string   `json:"model"`
	EncodingFormat *string  `json:"encoding_format,omitempty"`
	Dimensions     *int32   `json:"dimensions,omitempty"`
	User           *string  `json:"user,omitempty"`

	singleTokenArray bool
}

// HasInput reports whether the embedding request carries at least one string
// input or token-ID input sequence.
func (r *EmbeddingRequest) HasInput() bool {
	if r == nil {
		return false
	}
	return len(r.Input) > 0 || len(r.InputTokens) > 0
}

// InputStrings returns the string inputs of the request (nil when token IDs were supplied).
func (r *EmbeddingRequest) InputStrings() []string {
	if r == nil {
		return nil
	}
	return r.Input
}

// TokenInputCount returns the total number of token IDs carried in InputTokens.
func (r *EmbeddingRequest) TokenInputCount() int {
	if r == nil {
		return 0
	}
	total := 0
	for _, seq := range r.InputTokens {
		total += len(seq)
	}
	return total
}

func (r EmbeddingRequest) MarshalJSON() ([]byte, error) {
	type wireEmbeddingRequest struct {
		Input          any     `json:"input"`
		Model          string  `json:"model"`
		EncodingFormat *string `json:"encoding_format,omitempty"`
		Dimensions     *int32  `json:"dimensions,omitempty"`
		User           *string `json:"user,omitempty"`
	}
	var inputField any = r.Input
	if len(r.InputTokens) > 0 {
		if len(r.InputTokens) == 1 && r.singleTokenArray {
			inputField = r.InputTokens[0]
		} else {
			inputField = r.InputTokens
		}
	}
	return json.Marshal(wireEmbeddingRequest{
		Input:          inputField,
		Model:          r.Model,
		EncodingFormat: r.EncodingFormat,
		Dimensions:     r.Dimensions,
		User:           r.User,
	})
}

func (r *EmbeddingRequest) UnmarshalJSON(data []byte) error {
	var raw struct {
		Input          json.RawMessage `json:"input"`
		Model          string          `json:"model"`
		EncodingFormat *string         `json:"encoding_format,omitempty"`
		Dimensions     *int32          `json:"dimensions,omitempty"`
		User           *string         `json:"user,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid embedding request: expected JSON object")
	}

	r.Model = raw.Model
	r.EncodingFormat = raw.EncodingFormat
	r.Dimensions = raw.Dimensions
	r.User = raw.User
	r.Input = nil
	r.InputTokens = nil
	r.singleTokenArray = false

	trimmed := bytes.TrimSpace(raw.Input)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	switch trimmed[0] {
	case '"':
		var single string
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return fmt.Errorf("invalid embedding input: expected string, array of strings, or array of token IDs")
		}
		r.Input = []string{single}
		return nil

	case '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(trimmed, &elems); err != nil {
			return fmt.Errorf("invalid embedding input: expected string, array of strings, or array of token IDs")
		}
		if len(elems) == 0 {
			r.Input = []string{}
			return nil
		}

		first := bytes.TrimSpace(elems[0])
		if len(first) == 0 {
			return fmt.Errorf("invalid embedding input: expected string, array of strings, or array of token IDs")
		}

		switch first[0] {
		case '"':
			var strs []string
			if err := json.Unmarshal(trimmed, &strs); err != nil {
				return fmt.Errorf("invalid embedding input: expected string, array of strings, or array of token IDs")
			}
			r.Input = strs
			return nil

		case '[':
			var tokenArrays [][]int
			if err := json.Unmarshal(trimmed, &tokenArrays); err != nil {
				return fmt.Errorf("invalid embedding input: expected string, array of strings, or array of token IDs")
			}
			for _, seq := range tokenArrays {
				for _, tok := range seq {
					if tok < 0 {
						return fmt.Errorf("invalid embedding input: token IDs must be non-negative")
					}
				}
			}
			r.InputTokens = tokenArrays
			return nil

		default:
			var tokens []int
			if err := json.Unmarshal(trimmed, &tokens); err != nil {
				return fmt.Errorf("invalid embedding input: expected string, array of strings, or array of token IDs")
			}
			for _, tok := range tokens {
				if tok < 0 {
					return fmt.Errorf("invalid embedding input: token IDs must be non-negative")
				}
			}
			r.InputTokens = [][]int{tokens}
			r.singleTokenArray = true
			return nil
		}

	default:
		return fmt.Errorf("invalid embedding input: expected string, array of strings, or array of token IDs")
	}
}

type EmbeddingResponse struct {
	Object string            `json:"object"`
	Data   []EmbeddingObject `json:"data"`
	Model  string            `json:"model"`
	Usage  EmbeddingUsage    `json:"usage"`
}

// ApplyEncodingFormat updates each EmbeddingObject in r.Data to serialize on
// the wire in the requested format ("base64" or "float").
func (r *EmbeddingResponse) ApplyEncodingFormat(format string) {
	if r == nil {
		return
	}
	normalized := strings.ToLower(strings.TrimSpace(format))
	for i := range r.Data {
		if normalized == "base64" {
			r.Data[i].EncodingFormat = "base64"
			r.Data[i].RawBase64 = r.Data[i].EncodeBase64()
		} else {
			r.Data[i].EncodingFormat = "float"
			r.Data[i].RawBase64 = ""
		}
	}
}

type EmbeddingObject struct {
	Object         string    `json:"object"`
	Embedding      []float32 `json:"embedding"`
	Index          int32     `json:"index"`
	RawBase64      string    `json:"-"`
	EncodingFormat string    `json:"-"`
}

// EncodeBase64Embedding encodes a float32 vector into OpenAI's IEEE-754
// little-endian standard base64 wire representation.
func EncodeBase64Embedding(vec []float32) string {
	if len(vec) == 0 {
		return ""
	}
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// DecodeBase64Embedding decodes OpenAI's IEEE-754 little-endian base64
// embedding representation into a []float32 slice, failing closed on invalid
// base64, misaligned byte length, or non-finite values.
func DecodeBase64Embedding(encoded string) ([]float32, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 embedding: malformed base64 encoding")
	}
	if len(raw)%4 != 0 {
		return nil, fmt.Errorf("invalid base64 embedding: byte length must be a multiple of 4")
	}
	count := len(raw) / 4
	vec := make([]float32, count)
	for i := 0; i < count; i++ {
		bits := binary.LittleEndian.Uint32(raw[i*4 : i*4+4])
		f := math.Float32frombits(bits)
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil, fmt.Errorf("invalid base64 embedding: non-finite float32 value")
		}
		vec[i] = f
	}
	return vec, nil
}

// EncodeBase64 returns the IEEE-754 little-endian base64 representation of o.
func (o EmbeddingObject) EncodeBase64() string {
	if len(o.Embedding) > 0 {
		return EncodeBase64Embedding(o.Embedding)
	}
	return o.RawBase64
}

func (o EmbeddingObject) MarshalJSON() ([]byte, error) {
	useBase64 := strings.EqualFold(strings.TrimSpace(o.EncodingFormat), "base64") ||
		(o.EncodingFormat == "" && o.RawBase64 != "")
	if useBase64 {
		type wireBase64EmbeddingObject struct {
			Object    string `json:"object"`
			Embedding string `json:"embedding"`
			Index     int32  `json:"index"`
		}
		b64 := o.EncodeBase64()
		return json.Marshal(wireBase64EmbeddingObject{
			Object:    o.Object,
			Embedding: b64,
			Index:     o.Index,
		})
	}
	type wireFloatEmbeddingObject struct {
		Object    string    `json:"object"`
		Embedding []float32 `json:"embedding"`
		Index     int32     `json:"index"`
	}
	return json.Marshal(wireFloatEmbeddingObject{
		Object:    o.Object,
		Embedding: o.Embedding,
		Index:     o.Index,
	})
}

func (o *EmbeddingObject) UnmarshalJSON(data []byte) error {
	var raw struct {
		Object    string          `json:"object"`
		Embedding json.RawMessage `json:"embedding"`
		Index     int32           `json:"index"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid embedding object: expected JSON object")
	}

	o.Object = raw.Object
	o.Index = raw.Index
	o.Embedding = nil
	o.RawBase64 = ""
	o.EncodingFormat = ""

	trimmed := bytes.TrimSpace(raw.Embedding)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	switch trimmed[0] {
	case '[':
		var vec []float32
		if err := json.Unmarshal(trimmed, &vec); err != nil {
			return fmt.Errorf("invalid embedding vector: expected array of floats or base64 string")
		}
		o.Embedding = vec
		o.EncodingFormat = "float"
		return nil
	case '"':
		var b64 string
		if err := json.Unmarshal(trimmed, &b64); err != nil {
			return fmt.Errorf("invalid embedding vector: expected array of floats or base64 string")
		}
		vec, err := DecodeBase64Embedding(b64)
		if err != nil {
			return err
		}
		o.Embedding = vec
		o.RawBase64 = b64
		o.EncodingFormat = "base64"
		return nil
	default:
		return fmt.Errorf("invalid embedding vector: expected array of floats or base64 string")
	}
}

type EmbeddingUsage struct {
	PromptTokens int32 `json:"prompt_tokens"`
	TotalTokens  int32 `json:"total_tokens"`
}

type ImageGenerationRequest struct {
	Prompt            string  `json:"prompt"`
	Model             *string `json:"model,omitempty"`
	N                 *int32  `json:"n,omitempty"`
	Quality           *string `json:"quality,omitempty"`
	ResponseFormat    *string `json:"response_format,omitempty"`
	Size              *string `json:"size,omitempty"`
	Style             *string `json:"style,omitempty"`
	User              *string `json:"user,omitempty"`
	Background        *string `json:"background,omitempty"`
	Moderation        *string `json:"moderation,omitempty"`
	OutputCompression *int32  `json:"output_compression,omitempty"`
	OutputFormat      *string `json:"output_format,omitempty"`
	PartialImages     *int32  `json:"partial_images,omitempty"`
	Stream            *bool   `json:"stream,omitempty"`
}

type ImageGenerationResponse struct {
	Created      int64           `json:"created"`
	Data         []ImageData     `json:"data"`
	Background   string          `json:"background,omitempty"`
	OutputFormat string          `json:"output_format,omitempty"`
	Quality      string          `json:"quality,omitempty"`
	Size         string          `json:"size,omitempty"`
	Usage        json.RawMessage `json:"usage,omitempty"`
}

type ImageData struct {
	URL           *string `json:"url,omitempty"`
	B64JSON       *string `json:"b64_json,omitempty"`
	RevisedPrompt *string `json:"revised_prompt,omitempty"`
}

type AudioTranscriptionRequest struct {
	File                   string   `json:"file"`
	AudioData              []byte   `json:"-"`
	Filename               string   `json:"-"`
	ContentType            string   `json:"-"`
	Model                  string   `json:"model"`
	Language               *string  `json:"language,omitempty"`
	Prompt                 *string  `json:"prompt,omitempty"`
	ResponseFormat         *string  `json:"response_format,omitempty"`
	Temperature            *float32 `json:"temperature,omitempty"`
	TimestampGranularities []string `json:"timestamp_granularities,omitempty"`
	Include                []string `json:"include,omitempty"`
	ChunkingStrategy       string   `json:"chunking_strategy,omitempty"`
}

type AudioTranscriptionResponse struct {
	Text        string          `json:"text"`
	Task        string          `json:"task,omitempty"`
	Language    string          `json:"language,omitempty"`
	Duration    *float64        `json:"duration,omitempty"`
	Words       json.RawMessage `json:"words,omitempty"`
	Segments    json.RawMessage `json:"segments,omitempty"`
	Usage       json.RawMessage `json:"usage,omitempty"`
	Logprobs    json.RawMessage `json:"logprobs,omitempty"`
	RawBody     []byte          `json:"-"`
	ContentType string          `json:"-"`
}

type AudioTranslationRequest struct {
	File           string   `json:"file"`
	AudioData      []byte   `json:"-"`
	Filename       string   `json:"-"`
	ContentType    string   `json:"-"`
	Model          string   `json:"model"`
	Prompt         *string  `json:"prompt,omitempty"`
	ResponseFormat *string  `json:"response_format,omitempty"`
	Temperature    *float32 `json:"temperature,omitempty"`
}

type AudioTranslationResponse struct {
	Text        string          `json:"text"`
	Task        string          `json:"task,omitempty"`
	Language    string          `json:"language,omitempty"`
	Duration    *float64        `json:"duration,omitempty"`
	Words       json.RawMessage `json:"words,omitempty"`
	Segments    json.RawMessage `json:"segments,omitempty"`
	Usage       json.RawMessage `json:"usage,omitempty"`
	Logprobs    json.RawMessage `json:"logprobs,omitempty"`
	RawBody     []byte          `json:"-"`
	ContentType string          `json:"-"`
}

type TextToSpeechRequest struct {
	Model          string   `json:"model"`
	Input          string   `json:"input"`
	Voice          string   `json:"voice"`
	ResponseFormat *string  `json:"response_format,omitempty"`
	Speed          *float32 `json:"speed,omitempty"`
	Instructions   *string  `json:"instructions,omitempty"`
	StreamFormat   *string  `json:"stream_format,omitempty"`
}

type TextToSpeechResponse struct {
	Data []byte `json:"-"` // Raw audio data
}

// ModerationInputPart represents a multimodal input item for omni-moderation models.
type ModerationInputPart struct {
	Type     string    `json:"type"`
	Text     *string   `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

type ModerationRequest struct {
	Input           []string              `json:"input"`
	MultiModalInput []ModerationInputPart `json:"-"`
	Model           *string               `json:"model,omitempty"`

	singleStringInput bool
}

// HasInput reports whether the moderation request carries at least one string
// or multimodal input item.
func (r *ModerationRequest) HasInput() bool {
	if r == nil {
		return false
	}
	return len(r.Input) > 0 || len(r.MultiModalInput) > 0
}

func (r ModerationRequest) MarshalJSON() ([]byte, error) {
	type wireModerationRequest struct {
		Input any     `json:"input"`
		Model *string `json:"model,omitempty"`
	}
	var inputField any = r.Input
	if len(r.MultiModalInput) > 0 {
		inputField = r.MultiModalInput
	} else if len(r.Input) == 1 && r.singleStringInput {
		inputField = r.Input[0]
	}
	return json.Marshal(wireModerationRequest{
		Input: inputField,
		Model: r.Model,
	})
}

func (r *ModerationRequest) UnmarshalJSON(data []byte) error {
	var raw struct {
		Input json.RawMessage `json:"input"`
		Model *string         `json:"model,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("invalid moderation request: expected JSON object")
	}
	r.Model = raw.Model
	r.Input = nil
	r.MultiModalInput = nil
	r.singleStringInput = false

	trimmed := bytes.TrimSpace(raw.Input)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	switch trimmed[0] {
	case '"':
		var single string
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return fmt.Errorf("invalid moderation input: expected string, array of strings, or array of input objects")
		}
		r.Input = []string{single}
		r.singleStringInput = true
		return nil
	case '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(trimmed, &elems); err != nil {
			return fmt.Errorf("invalid moderation input: expected string, array of strings, or array of input objects")
		}
		if len(elems) == 0 {
			r.Input = []string{}
			return nil
		}
		first := bytes.TrimSpace(elems[0])
		if len(first) == 0 {
			return fmt.Errorf("invalid moderation input: expected string, array of strings, or array of input objects")
		}
		switch first[0] {
		case '"':
			var strs []string
			if err := json.Unmarshal(trimmed, &strs); err != nil {
				return fmt.Errorf("invalid moderation input: expected string, array of strings, or array of input objects")
			}
			r.Input = strs
			return nil
		case '{':
			var parts []ModerationInputPart
			if err := json.Unmarshal(trimmed, &parts); err != nil {
				return fmt.Errorf("invalid moderation input: expected string, array of strings, or array of input objects")
			}
			for _, part := range parts {
				switch part.Type {
				case "text":
					if part.Text == nil {
						return fmt.Errorf("invalid moderation input part: missing text field")
					}
				case "image_url":
					if part.ImageURL == nil || strings.TrimSpace(part.ImageURL.URL) == "" {
						return fmt.Errorf("invalid moderation input part: missing image_url url")
					}
				default:
					return fmt.Errorf("invalid moderation input part: unsupported type")
				}
			}
			r.MultiModalInput = parts
			return nil
		default:
			return fmt.Errorf("invalid moderation input: expected string, array of strings, or array of input objects")
		}
	default:
		return fmt.Errorf("invalid moderation input: expected string, array of strings, or array of input objects")
	}
}

type ModerationResponse struct {
	ID      string             `json:"id"`
	Model   string             `json:"model"`
	Results []ModerationResult `json:"results"`
}

type ModerationResult struct {
	Categories                ModerationCategories     `json:"categories"`
	CategoryScores            ModerationCategoryScores `json:"category_scores"`
	CategoryAppliedInputTypes map[string][]string      `json:"category_applied_input_types,omitempty"`
	Flagged                   bool                     `json:"flagged"`
}

type ModerationCategories struct {
	Sexual                bool `json:"sexual"`
	Hate                  bool `json:"hate"`
	Harassment            bool `json:"harassment"`
	SelfHarm              bool `json:"self-harm"`
	SexualMinors          bool `json:"sexual/minors"`
	HateThreatening       bool `json:"hate/threatening"`
	ViolenceGraphic       bool `json:"violence/graphic"`
	SelfHarmIntent        bool `json:"self-harm/intent"`
	SelfHarmInstructions  bool `json:"self-harm/instructions"`
	HarassmentThreatening bool `json:"harassment/threatening"`
	Violence              bool `json:"violence"`
	Illicit               bool `json:"illicit,omitempty"`
	IllicitViolent        bool `json:"illicit/violent,omitempty"`
}

type ModerationCategoryScores struct {
	Sexual                float32 `json:"sexual"`
	Hate                  float32 `json:"hate"`
	Harassment            float32 `json:"harassment"`
	SelfHarm              float32 `json:"self-harm"`
	SexualMinors          float32 `json:"sexual/minors"`
	HateThreatening       float32 `json:"hate/threatening"`
	ViolenceGraphic       float32 `json:"violence/graphic"`
	SelfHarmIntent        float32 `json:"self-harm/intent"`
	SelfHarmInstructions  float32 `json:"self-harm/instructions"`
	HarassmentThreatening float32 `json:"harassment/threatening"`
	Violence              float32 `json:"violence"`
	Illicit               float32 `json:"illicit,omitempty"`
	IllicitViolent        float32 `json:"illicit/violent,omitempty"`
}

// Fine-tuning types
type FineTuningJobRequest struct {
	TrainingFile    string                     `json:"training_file"`
	ValidationFile  *string                    `json:"validation_file,omitempty"`
	Model           string                     `json:"model"`
	Hyperparameters *FineTuningHyperparameters `json:"hyperparameters,omitempty"`
	Suffix          *string                    `json:"suffix,omitempty"`
	Integrations    []FineTuningIntegration    `json:"integrations,omitempty"`
	Seed            *int32                     `json:"seed,omitempty"`
	Method          json.RawMessage            `json:"method,omitempty"`
	Metadata        map[string]string          `json:"metadata,omitempty"`
}

// HyperparameterValue represents an OpenAI fine-tuning hyperparameter value
// that may be either a string (such as "auto") or a JSON int/float.
type HyperparameterValue struct {
	String *string
	Int    *int64
	Float  *float64
}

func (v HyperparameterValue) MarshalJSON() ([]byte, error) {
	if v.String != nil {
		return json.Marshal(*v.String)
	}
	if v.Int != nil {
		return json.Marshal(*v.Int)
	}
	if v.Float != nil {
		return json.Marshal(*v.Float)
	}
	return []byte("null"), nil
}

func (v *HyperparameterValue) UnmarshalJSON(data []byte) error {
	v.String = nil
	v.Int = nil
	v.Float = nil

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return fmt.Errorf("invalid hyperparameter value: expected string or number")
		}
		v.String = &s
		return nil
	}

	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return fmt.Errorf("invalid hyperparameter value: expected string or number")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("invalid hyperparameter value: expected string or number")
	}
	rawStr := num.String()
	if !strings.ContainsAny(rawStr, ".eE") {
		if i, err := num.Int64(); err == nil {
			v.Int = &i
			return nil
		}
	}
	f, err := num.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("invalid hyperparameter value: expected string or number")
	}
	v.Float = &f
	return nil
}

type FineTuningHyperparameters struct {
	BatchSize              *HyperparameterValue `json:"batch_size,omitempty"`
	LearningRateMultiplier *HyperparameterValue `json:"learning_rate_multiplier,omitempty"`
	NEpochs                *HyperparameterValue `json:"n_epochs,omitempty"`
}

type FineTuningIntegration struct {
	Type  string                      `json:"type"`
	Wandb *FineTuningWandbIntegration `json:"wandb,omitempty"`
}

type FineTuningWandbIntegration struct {
	Project *string  `json:"project,omitempty"`
	Name    *string  `json:"name,omitempty"`
	Entity  *string  `json:"entity,omitempty"`
	Tags    []string `json:"tags,omitempty"`
}

type FineTuningJob struct {
	ID              string                    `json:"id"`
	Object          string                    `json:"object"`
	CreatedAt       int64                     `json:"created_at"`
	FinishedAt      *int64                    `json:"finished_at"`
	Model           string                    `json:"model"`
	FineTunedModel  *string                   `json:"fine_tuned_model"`
	OrganizationID  string                    `json:"organization_id"`
	Status          string                    `json:"status"`
	Hyperparameters FineTuningHyperparameters `json:"hyperparameters"`
	TrainingFile    string                    `json:"training_file"`
	ValidationFile  *string                   `json:"validation_file"`
	ResultFiles     []string                  `json:"result_files"`
	TrainedTokens   *int32                    `json:"trained_tokens"`
	Integrations    []FineTuningIntegration   `json:"integrations,omitempty"`
	Seed            *int32                    `json:"seed"`
	EstimatedFinish *int64                    `json:"estimated_finish"`
	Error           *FineTuningError          `json:"error,omitempty"`
	Method          json.RawMessage           `json:"method,omitempty"`
	Metadata        map[string]string         `json:"metadata,omitempty"`
}

type FineTuningError struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Param   *string `json:"param,omitempty"`
}

type FineTuningJobList struct {
	Object  string          `json:"object"`
	Data    []FineTuningJob `json:"data"`
	HasMore bool            `json:"has_more"`
}

type FineTuningJobEvent struct {
	ID        string                  `json:"id"`
	Object    string                  `json:"object"`
	CreatedAt int64                   `json:"created_at"`
	Level     string                  `json:"level"`
	Message   string                  `json:"message"`
	Data      *FineTuningJobEventData `json:"data,omitempty"`
	Type      string                  `json:"type"`
}

type FineTuningJobEventData struct {
	Step    *int32                  `json:"step,omitempty"`
	Metrics *map[string]interface{} `json:"metrics,omitempty"`
}

type FineTuningJobEventList struct {
	Object  string               `json:"object"`
	Data    []FineTuningJobEvent `json:"data"`
	HasMore bool                 `json:"has_more"`
}

type FineTuningJobCheckpoint struct {
	ID              string                         `json:"id"`
	Object          string                         `json:"object"`
	CreatedAt       int64                          `json:"created_at"`
	FineTunedModel  string                         `json:"fine_tuned_model_checkpoint"`
	FineTuningJobID string                         `json:"fine_tuning_job_id"`
	Metrics         FineTuningJobCheckpointMetrics `json:"metrics"`
	StepNumber      int32                          `json:"step_number"`
}

type FineTuningJobCheckpointMetrics struct {
	Step                       *int32   `json:"step,omitempty"`
	TrainLoss                  *float32 `json:"train_loss,omitempty"`
	TrainMeanTokenAccuracy     *float32 `json:"train_mean_token_accuracy,omitempty"`
	ValidLoss                  *float32 `json:"valid_loss,omitempty"`
	ValidMeanTokenAccuracy     *float32 `json:"valid_mean_token_accuracy,omitempty"`
	FullValidLoss              *float32 `json:"full_valid_loss,omitempty"`
	FullValidMeanTokenAccuracy *float32 `json:"full_valid_mean_token_accuracy,omitempty"`
}

type FineTuningJobCheckpointList struct {
	Object  string                    `json:"object"`
	Data    []FineTuningJobCheckpoint `json:"data"`
	HasMore bool                      `json:"has_more"`
	FirstID *string                   `json:"first_id,omitempty"`
	LastID  *string                   `json:"last_id,omitempty"`
}

// File represents an uploaded file
type File struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	Bytes         int64  `json:"bytes"`
	CreatedAt     int64  `json:"created_at"`
	ExpiresAt     *int64 `json:"expires_at,omitempty"`
	Filename      string `json:"filename"`
	Purpose       string `json:"purpose"`
	Status        string `json:"status,omitempty"`
	StatusDetails string `json:"status_details,omitempty"`
}

// FileList represents a list of files
type FileList struct {
	Object  string `json:"object"`
	Data    []File `json:"data"`
	FirstID string `json:"first_id,omitempty"`
	LastID  string `json:"last_id,omitempty"`
	HasMore bool   `json:"has_more"`
}

// FileDeleteResponse represents the response when deleting a file
type FileDeleteResponse struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Deleted bool   `json:"deleted"`
}
