package mistral

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	REGION                 = "mistral"
	defaultBaseURL         = "https://api.mistral.ai/v1"
	pingModel              = "mistral-small-2603"
	defaultModerationModel = "mistral-moderation-latest"
	defaultAudioModel      = "voxtral-mini-latest"
	base62Alphabet         = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

var (
	_ provider.AiEndpoint             = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable = (*Endpoint)(nil)
)

type Endpoint struct {
	apiKey       string
	baseUrl      *url.URL
	client       *http.Client
	streamClient *http.Client
	region       string
}

type mistralEmbeddingRequest struct {
	Model           string   `json:"model"`
	Input           []string `json:"input"`
	Encoding        string   `json:"encoding_format,omitempty"`
	OutputDimension *int32   `json:"output_dimension,omitempty"`
}

type mistralModerationRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type mistralModerationResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Results []struct {
		Categories     map[string]bool    `json:"categories"`
		CategoryScores map[string]float32 `json:"category_scores"`
		Flagged        *bool              `json:"flagged,omitempty"`
	} `json:"results"`
}

func NewEndpoint(region string, baseUrl string, apiKey string) (*Endpoint, error) {
	if baseUrl == "" {
		baseUrl = defaultBaseURL
	}

	parsedBaseUrl, err := url.Parse(baseUrl)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint: %w", err)
	}
	if parsedBaseUrl.Scheme != "http" && parsedBaseUrl.Scheme != "https" {
		return nil, fmt.Errorf("invalid endpoint: URL must use http or https scheme, got: %s", baseUrl)
	}

	return &Endpoint{
		region:       region,
		apiKey:       apiKey,
		baseUrl:      parsedBaseUrl,
		client:       provider.NewHTTPClient(),
		streamClient: provider.NewStreamHTTPClient(),
	}, nil
}

// SetHTTPClients replaces the endpoint's standard and/or streaming HTTP clients.
// Nil arguments are ignored so callers can replace either or both clients safely.
func (p *Endpoint) SetHTTPClients(client, streamClient *http.Client) {
	if p == nil {
		return
	}
	if client != nil && p.client != client {
		provider.CloseIdleConnectionsIfDedicated(p.client)
		p.client = client
	}
	if streamClient != nil && p.streamClient != streamClient {
		provider.CloseIdleConnectionsIfDedicated(p.streamClient)
		p.streamClient = streamClient
	}
}

func (p *Endpoint) endpointURL(elem ...string) (string, error) {
	base := strings.TrimRight(p.baseUrl.String(), "/")
	return url.JoinPath(base, elem...)
}

func isValidMistralToolCallID(id string) bool {
	if len(id) != 9 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// remapMistralToolCallID deterministically converts any non-compliant tool_call_id
// (anything not matching ^[a-zA-Z0-9]{9}$) into a 9-character alphanumeric ID.
func remapMistralToolCallID(id string) string {
	if id == "" || isValidMistralToolCallID(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	var out [9]byte
	for i := range out {
		out[i] = base62Alphabet[int(sum[i])%len(base62Alphabet)]
	}
	return string(out[:])
}

func sanitizeMistralChatRequest(openaiRequest *openai.ChatCompletionRequest, stream bool) (*openai.ChatCompletionRequest, map[string]string) {
	stripped := openaiRequest.StripOpenAIIncompatibleFields()
	cpVal := *stripped
	cp := &cpVal

	if cp.MaxCompletionTokens != nil {
		maxTok := *cp.MaxCompletionTokens
		cp.MaxTokens = &maxTok
	}

	// Strip non-Mistral fields that trigger Mistral's extra_forbidden 422 errors.
	cp.MaxCompletionTokens = nil
	cp.StreamOptions = nil
	cp.Thinking = nil
	cp.CacheControl = nil
	cp.WebSearchOptions = nil
	cp.ServiceTier = nil
	cp.Store = nil
	cp.LogitBias = nil
	cp.User = nil
	cp.PromptCacheKey = nil
	cp.PromptCacheRetention = nil
	cp.SafetyIdentifier = nil
	cp.Verbosity = nil
	cp.TopK = nil
	cp.ResponseModalities = nil
	cp.SafetySettings = nil
	cp.Stream = &stream

	var reverseIDs map[string]string
	remapID := func(orig string) string {
		mapped := remapMistralToolCallID(orig)
		if mapped != orig {
			if reverseIDs == nil {
				reverseIDs = make(map[string]string)
			}
			reverseIDs[mapped] = orig
		}
		return mapped
	}

	if len(cp.Messages) > 0 {
		msgsCloned := false
		ensureMsgsCloned := func() {
			if !msgsCloned {
				cloned := make([]openai.Message, len(cp.Messages))
				copy(cloned, cp.Messages)
				cp.Messages = cloned
				msgsCloned = true
			}
		}
		for i := range cp.Messages {
			if cp.Messages[i].ToolCallId != nil && *cp.Messages[i].ToolCallId != "" {
				ensureMsgsCloned()
				mapped := remapID(*cp.Messages[i].ToolCallId)
				cp.Messages[i].ToolCallId = &mapped
			}
			if len(cp.Messages[i].ToolCalls) > 0 {
				ensureMsgsCloned()
				tcs := make([]openai.ToolCall, len(cp.Messages[i].ToolCalls))
				copy(tcs, cp.Messages[i].ToolCalls)
				for j := range tcs {
					if tcs[j].Id != "" {
						tcs[j].Id = remapID(tcs[j].Id)
					}
				}
				cp.Messages[i].ToolCalls = tcs
			}
		}
	}

	return cp, reverseIDs
}

func extractMistralContent(raw json.RawMessage) (content string, hasContent bool, reasoning string, hasReasoning bool, isArray bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false, "", false, false, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false, "", false, false, err
		}
		return s, true, "", false, false, nil
	}
	if trimmed[0] != '[' {
		return "", false, "", false, false, fmt.Errorf("unexpected Mistral content JSON token")
	}

	var blocks []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking json.RawMessage `json:"thinking"`
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return "", false, "", false, true, err
	}

	var contentSB strings.Builder
	var reasoningSB strings.Builder
	for _, b := range blocks {
		switch b.Type {
		case "thinking":
			tTrim := bytes.TrimSpace(b.Thinking)
			if len(tTrim) == 0 || bytes.Equal(tTrim, []byte("null")) {
				continue
			}
			switch tTrim[0] {
			case '"':
				var s string
				if err := json.Unmarshal(tTrim, &s); err == nil && s != "" {
					reasoningSB.WriteString(s)
					hasReasoning = true
				}
			case '[':
				var parts []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if err := json.Unmarshal(tTrim, &parts); err == nil {
					for _, p := range parts {
						if p.Text != "" {
							reasoningSB.WriteString(p.Text)
							hasReasoning = true
						}
					}
				}
			}
		case "text", "":
			if b.Text != "" || b.Type == "text" {
				contentSB.WriteString(b.Text)
				hasContent = true
			}
		}
	}

	return contentSB.String(), hasContent, reasoningSB.String(), hasReasoning, true, nil
}

func decodeMistralChatResponse(body []byte, reverseIDs map[string]string) (*openai.ChatCompletionResponse, error) {
	var rawResp struct {
		Id                string       `json:"id"`
		Created           int64        `json:"created"`
		Model             string       `json:"model"`
		ServiceTier       *string      `json:"service_tier,omitempty"`
		SystemFingerprint string       `json:"system_fingerprint"`
		Object            string       `json:"object"`
		Usage             openai.Usage `json:"usage"`
		Choices           []struct {
			Index        int32            `json:"index"`
			Logprobs     *openai.Logprobs `json:"logprobs"`
			FinishReason string           `json:"finish_reason"`
			Message      struct {
				Role             string                `json:"role"`
				Content          json.RawMessage       `json:"content"`
				ReasoningContent *string               `json:"reasoning_content,omitempty"`
				Reasoning        *string               `json:"reasoning,omitempty"`
				Name             *string               `json:"name,omitempty"`
				Refusal          *string               `json:"refusal,omitempty"`
				ToolCalls        []openai.ToolCall     `json:"tool_calls,omitempty"`
				ToolCallId       *string               `json:"tool_call_id,omitempty"`
				FunctionCall     *openai.FunctionCall  `json:"function_call,omitempty"`
				Annotations      *[]openai.Annotation  `json:"annotations,omitempty"`
				Audio            *openai.AudioResponse `json:"audio,omitempty"`
			} `json:"message"`
		} `json:"choices"`
	}

	if err := json.Unmarshal(body, &rawResp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	choices := make([]openai.Choice, len(rawResp.Choices))
	for i, ch := range rawResp.Choices {
		text, hasContent, reasoning, hasReasoning, _, err := extractMistralContent(ch.Message.Content)
		if err != nil {
			return nil, fmt.Errorf("failed to decode response: %w", err)
		}

		msg := openai.Message{
			Role:             ch.Message.Role,
			ReasoningContent: ch.Message.ReasoningContent,
			Name:             ch.Message.Name,
			Refusal:          ch.Message.Refusal,
			ToolCalls:        ch.Message.ToolCalls,
			ToolCallId:       ch.Message.ToolCallId,
			FunctionCall:     ch.Message.FunctionCall,
			Annotations:      ch.Message.Annotations,
			Audio:            ch.Message.Audio,
		}
		if hasContent {
			t := text
			msg.Content = &openai.MessageContent{String: &t}
		}
		if hasReasoning {
			r := reasoning
			msg.ReasoningContent = &r
		} else if (msg.ReasoningContent == nil || *msg.ReasoningContent == "") && ch.Message.Reasoning != nil {
			msg.ReasoningContent = ch.Message.Reasoning
		}
		if len(reverseIDs) > 0 {
			for j := range msg.ToolCalls {
				if orig, ok := reverseIDs[msg.ToolCalls[j].Id]; ok {
					msg.ToolCalls[j].Id = orig
				}
			}
		}

		choices[i] = openai.Choice{
			Index:        ch.Index,
			Message:      msg,
			Logprobs:     ch.Logprobs,
			FinishReason: ch.FinishReason,
		}
	}

	return &openai.ChatCompletionResponse{
		Id:                rawResp.Id,
		Choices:           choices,
		Created:           rawResp.Created,
		Model:             rawResp.Model,
		ServiceTier:       rawResp.ServiceTier,
		SystemFingerprint: rawResp.SystemFingerprint,
		Object:            rawResp.Object,
		Usage:             rawResp.Usage,
	}, nil
}

type sseTransformReader struct {
	rc        io.ReadCloser
	br        *bufio.Reader
	buf       []byte
	eof       bool
	transform func(line []byte) []byte
}

func newSSETransformReader(rc io.ReadCloser, transform func(line []byte) []byte) *sseTransformReader {
	return &sseTransformReader{
		rc:        rc,
		br:        bufio.NewReaderSize(rc, provider.InitialSSEScannerBytes),
		transform: transform,
	}
}

func (r *sseTransformReader) Close() error {
	return r.rc.Close()
}

func (r *sseTransformReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.eof {
			return 0, io.EOF
		}
		line, err := r.br.ReadBytes('\n')
		if len(line) > 0 {
			r.buf = r.transform(line)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				r.eof = true
				if len(r.buf) == 0 {
					return 0, io.EOF
				}
			} else {
				return 0, err
			}
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func normalizeMistralSSELine(line []byte, reverseIDs map[string]string) []byte {
	trimmedRight := bytes.TrimRight(line, "\r\n")
	ending := line[len(trimmedRight):]

	var payload []byte
	switch {
	case bytes.HasPrefix(trimmedRight, []byte("data: ")):
		payload = bytes.TrimSpace(trimmedRight[len("data: "):])
	case bytes.HasPrefix(trimmedRight, []byte("data:")):
		payload = bytes.TrimSpace(trimmedRight[len("data:"):])
	default:
		return line
	}

	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return line
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil {
		return line
	}
	rawChoices, ok := obj["choices"]
	if !ok {
		return line
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(rawChoices, &choices); err != nil {
		return line
	}

	modified := false
	for i := range choices {
		rawDelta, hasDelta := choices[i]["delta"]
		if !hasDelta {
			continue
		}
		var delta map[string]json.RawMessage
		if err := json.Unmarshal(rawDelta, &delta); err != nil {
			continue
		}
		deltaChanged := false

		if rawContent, hasC := delta["content"]; hasC {
			text, hasText, reasoning, hasReasoning, isArr, err := extractMistralContent(rawContent)
			if err == nil && isArr {
				if hasText {
					b, _ := json.Marshal(text)
					delta["content"] = b
				} else {
					delete(delta, "content")
				}
				if hasReasoning {
					b, _ := json.Marshal(reasoning)
					delta["reasoning_content"] = b
				}
				deltaChanged = true
			}
		}

		if len(reverseIDs) > 0 {
			if rawTCs, hasTCs := delta["tool_calls"]; hasTCs {
				var tcs []map[string]json.RawMessage
				if err := json.Unmarshal(rawTCs, &tcs); err == nil {
					tcChanged := false
					for j := range tcs {
						if rawID, hasID := tcs[j]["id"]; hasID {
							var idStr string
							if err := json.Unmarshal(rawID, &idStr); err == nil {
								if orig, found := reverseIDs[idStr]; found {
									b, _ := json.Marshal(orig)
									tcs[j]["id"] = b
									tcChanged = true
								}
							}
						}
					}
					if tcChanged {
						b, _ := json.Marshal(tcs)
						delta["tool_calls"] = b
						deltaChanged = true
					}
				}
			}
		}

		if deltaChanged {
			b, _ := json.Marshal(delta)
			choices[i]["delta"] = b
			modified = true
		}
	}

	if !modified {
		return line
	}
	bChoices, err := json.Marshal(choices)
	if err != nil {
		return line
	}
	obj["choices"] = bChoices
	reEncoded, err := json.Marshal(obj)
	if err != nil {
		return line
	}

	out := make([]byte, 0, len("data: ")+len(reEncoded)+len(ending))
	out = append(out, "data: "...)
	out = append(out, reEncoded...)
	out = append(out, ending...)
	return out
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	sanitized, reverseIDs := sanitizeMistralChatRequest(openaiRequest, false)

	jsonData, err := json.Marshal(sanitized)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.endpointURL("chat", "completions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	body, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	return decodeMistralChatResponse(body, reverseIDs)
}

func (p *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	responseCh := make(chan *openai.ChatCompletionStreamResponse, 32)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if openaiRequest == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}

		streamRequest, reverseIDs := sanitizeMistralChatRequest(openaiRequest, true)

		jsonData, err := json.Marshal(streamRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		endpointPath, err := p.endpointURL("chat", "completions")
		if err != nil {
			errorCh <- fmt.Errorf("failed to build endpoint path: %w", err)
			return
		}

		httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
		if err != nil {
			errorCh <- fmt.Errorf("failed to create request: %w", err)
			return
		}
		httpRequest.Header.Set("Content-Type", "application/json")
		httpRequest.Header.Set("Accept", "text/event-stream")
		httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

		httpResponse, err := p.streamClient.Do(httpRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to send request: %w", err)
			return
		}
		defer func() { _ = httpResponse.Body.Close() }()

		if err := provider.CheckHTTPStatus(httpResponse); err != nil {
			provider.DrainAndClose(httpResponse.Body)
			errorCh <- err
			return
		}

		wrappedBody := newSSETransformReader(httpResponse.Body, func(line []byte) []byte {
			return normalizeMistralSSELine(line, reverseIDs)
		})
		provider.StreamOpenAICompatibleSSE(ctx, wrappedBody, responseCh, errorCh)
	}()

	return responseCh, errorCh
}

func (p *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	mistralRequest := &mistralEmbeddingRequest{
		Model:           embeddingRequest.Model,
		Input:           embeddingRequest.Input,
		OutputDimension: embeddingRequest.Dimensions,
	}
	if embeddingRequest.EncodingFormat != nil {
		mistralRequest.Encoding = *embeddingRequest.EncodingFormat
	}

	jsonData, err := json.Marshal(mistralRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.endpointURL("embeddings")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	body, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var resp openai.EmbeddingResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	if embeddingRequest.EncodingFormat != nil && strings.TrimSpace(*embeddingRequest.EncodingFormat) != "" {
		resp.ApplyEncodingFormat(*embeddingRequest.EncodingFormat)
	}
	return &resp, nil
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation not supported by Mistral provider")
}

func isPlainTextAudioFormat(reqFormat *string) bool {
	if reqFormat == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(*reqFormat)) {
	case "text", "srt", "vtt":
		return true
	default:
		return false
	}
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := provider.WriteAudioFormFile(writer, "file", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}

	model := strings.TrimSpace(request.Model)
	if model == "" {
		model = defaultAudioModel
	}
	fields := [][2]string{{"model", model}}
	if request.Language != nil {
		fields = append(fields, [2]string{"language", *request.Language})
	}
	if request.Prompt != nil {
		fields = append(fields, [2]string{"prompt", *request.Prompt})
	}
	if request.ResponseFormat != nil {
		fields = append(fields, [2]string{"response_format", *request.ResponseFormat})
	}
	if request.Temperature != nil {
		fields = append(fields, [2]string{"temperature", strconv.FormatFloat(float64(*request.Temperature), 'f', -1, 32)})
	}
	for _, g := range request.TimestampGranularities {
		if strings.TrimSpace(g) != "" {
			fields = append(fields, [2]string{"timestamp_granularities[]", g})
		}
	}
	for _, kv := range fields {
		if err := writer.WriteField(kv[0], kv[1]); err != nil {
			return nil, fmt.Errorf("failed to write %s field: %w", kv[0], err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "transcriptions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	respCT := httpResponse.Header.Get("Content-Type")
	if isPlainTextAudioFormat(request.ResponseFormat) {
		if respCT == "" {
			respCT = "text/plain; charset=utf-8"
		}
		return &openai.AudioTranscriptionResponse{
			Text:        string(responseBody),
			RawBody:     responseBody,
			ContentType: respCT,
		}, nil
	}

	var resp openai.AudioTranscriptionResponse
	if err := json.Unmarshal(responseBody, &resp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	resp.ContentType = respCT
	return &resp, nil
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by Mistral provider")
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation not supported by Mistral provider")
}

func (p *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	if !request.HasInput() {
		return nil, fmt.Errorf("moderation input is required")
	}

	model := defaultModerationModel
	if request.Model != nil && strings.TrimSpace(*request.Model) != "" {
		model = strings.TrimSpace(*request.Model)
	}

	inputs := request.Input
	if len(inputs) == 0 && len(request.MultiModalInput) > 0 {
		for _, part := range request.MultiModalInput {
			if part.Text != nil && *part.Text != "" {
				inputs = append(inputs, *part.Text)
			}
		}
		if len(inputs) == 0 {
			return nil, fmt.Errorf("mistral moderation requires text input")
		}
	}

	payload := mistralModerationRequest{
		Model: model,
		Input: inputs,
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal moderation request: %w", err)
	}

	endpointPath, err := p.endpointURL("moderations")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+p.apiKey)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	body, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var raw mistralModerationResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("failed to decode moderation response: %w", err)
	}

	results := make([]openai.ModerationResult, len(raw.Results))
	for i, r := range raw.Results {
		var cats openai.ModerationCategories
		var scores openai.ModerationCategoryScores
		anyFlagged := false

		for k, v := range r.Categories {
			if v {
				anyFlagged = true
			}
			switch k {
			case "sexual":
				cats.Sexual = cats.Sexual || v
			case "hate", "hate_and_discrimination":
				cats.Hate = cats.Hate || v
			case "harassment":
				cats.Harassment = cats.Harassment || v
			case "self-harm", "selfharm":
				cats.SelfHarm = cats.SelfHarm || v
			case "sexual/minors":
				cats.SexualMinors = cats.SexualMinors || v
			case "hate/threatening":
				cats.HateThreatening = cats.HateThreatening || v
			case "violence/graphic":
				cats.ViolenceGraphic = cats.ViolenceGraphic || v
			case "self-harm/intent":
				cats.SelfHarmIntent = cats.SelfHarmIntent || v
			case "self-harm/instructions":
				cats.SelfHarmInstructions = cats.SelfHarmInstructions || v
			case "harassment/threatening":
				cats.HarassmentThreatening = cats.HarassmentThreatening || v
			case "violence", "violence_and_threats":
				cats.Violence = cats.Violence || v
			case "illicit", "dangerous_and_criminal_content":
				cats.Illicit = cats.Illicit || v
			case "illicit/violent":
				cats.IllicitViolent = cats.IllicitViolent || v
			}
		}

		for k, s := range r.CategoryScores {
			switch k {
			case "sexual":
				scores.Sexual = max(scores.Sexual, s)
			case "hate", "hate_and_discrimination":
				scores.Hate = max(scores.Hate, s)
			case "harassment":
				scores.Harassment = max(scores.Harassment, s)
			case "self-harm", "selfharm":
				scores.SelfHarm = max(scores.SelfHarm, s)
			case "sexual/minors":
				scores.SexualMinors = max(scores.SexualMinors, s)
			case "hate/threatening":
				scores.HateThreatening = max(scores.HateThreatening, s)
			case "violence/graphic":
				scores.ViolenceGraphic = max(scores.ViolenceGraphic, s)
			case "self-harm/intent":
				scores.SelfHarmIntent = max(scores.SelfHarmIntent, s)
			case "self-harm/instructions":
				scores.SelfHarmInstructions = max(scores.SelfHarmInstructions, s)
			case "harassment/threatening":
				scores.HarassmentThreatening = max(scores.HarassmentThreatening, s)
			case "violence", "violence_and_threats":
				scores.Violence = max(scores.Violence, s)
			case "illicit", "dangerous_and_criminal_content":
				scores.Illicit = max(scores.Illicit, s)
			case "illicit/violent":
				scores.IllicitViolent = max(scores.IllicitViolent, s)
			}
		}

		flagged := anyFlagged
		if r.Flagged != nil {
			flagged = *r.Flagged
		}

		results[i] = openai.ModerationResult{
			Categories:     cats,
			CategoryScores: scores,
			Flagged:        flagged,
		}
	}

	respModel := raw.Model
	if respModel == "" {
		respModel = model
	}

	return &openai.ModerationResponse{
		ID:      raw.ID,
		Model:   respModel,
		Results: results,
	}, nil
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Mistral provider")
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Mistral provider")
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Mistral provider")
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Mistral provider")
}

func (p *Endpoint) Provider() string {
	return "mistral"
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	maxTokens := int32(1)
	pingText := "ping"
	payload := &openai.ChatCompletionRequest{
		Model:     pingModel,
		MaxTokens: &maxTokens,
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &pingText}},
		},
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal ping request: %w", err)
	}

	endpointPath, err := p.endpointURL("chat", "completions")
	if err != nil {
		return 0, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (p *Endpoint) Shutdown() error {
	provider.CloseIdleConnectionsIfDedicated(p.client)
	provider.CloseIdleConnectionsIfDedicated(p.streamClient)
	return nil
}
