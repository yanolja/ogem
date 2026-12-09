package vertex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/vclaude" //nolint:staticcheck // SA1019: vertex delegates claude-* models to the internal Vertex Claude backend.
	"github.com/yanolja/ogem/utils"
	"github.com/yanolja/ogem/utils/orderedmap"
)

const (
	pingModel             = "gemini-3.8-flash"
	defaultEmbeddingModel = "gemini-embedding-2"
	defaultImageModel     = "imagen-4.0-generate-001"
	maxSchemaDepth        = 32
	maxSchemaNodes        = 2048
	maxInlineMediaBytes   = 50 << 20
)

var (
	_ provider.AiEndpoint = (*Endpoint)(nil)
	_ vertexClaudeBackend = (*vclaude.Endpoint)(nil)
)

type geminiModels interface {
	GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error)
	GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error]
	EmbedContent(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
	GenerateImages(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error)
}

type vertexClaudeBackend interface {
	GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	SetImageDownloader(downloader *image.Downloader)
	Shutdown() error
}

type Endpoint struct {
	client          *genai.Client
	models          geminiModels
	claudeEndpoint  vertexClaudeBackend
	region          string
	imageDownloader *image.Downloader
}

func isVertexClaudeModel(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	name = strings.TrimPrefix(name, "publishers/anthropic/models/")
	name = strings.TrimPrefix(name, "anthropic/")
	return strings.HasPrefix(name, "claude-") || strings.HasPrefix(name, "claude_") || name == "claude"
}

func NewEndpoint(projectId string, region string) (*Endpoint, error) {
	if strings.TrimSpace(projectId) == "" {
		return nil, fmt.Errorf("vertex project ID is required")
	}
	if strings.TrimSpace(region) == "" {
		return nil, fmt.Errorf("vertex region is required")
	}

	ctx := context.Background()
	cc := &genai.ClientConfig{
		Project:    projectId,
		Location:   region,
		Backend:    genai.BackendVertexAI,
		HTTPClient: provider.NewHTTPClient(),
	}
	if err := cc.UseDefaultCredentials(); err != nil {
		return nil, err
	}
	client, err := genai.NewClient(ctx, cc)
	if err != nil {
		return nil, err
	}
	claudeEp, err := vclaude.NewEndpoint(projectId, region)
	if err != nil {
		return nil, err
	}
	return &Endpoint{
		client:         client,
		models:         client.Models,
		claudeEndpoint: claudeEp,
		region:         region,
	}, nil
}

func (ep *Endpoint) SetImageDownloader(downloader *image.Downloader) {
	ep.imageDownloader = downloader
	if ep.claudeEndpoint != nil {
		ep.claudeEndpoint.SetImageDownloader(downloader)
	}
}

func (ep *Endpoint) withImageBudget(ctx context.Context) context.Context {
	if ep.imageDownloader != nil && image.BudgetFromContext(ctx) == nil {
		return image.WithBudget(ctx, ep.imageDownloader.NewRequestBudget())
	}
	return ctx
}

func (ep *Endpoint) getModels() (geminiModels, error) {
	if ep.models != nil {
		return ep.models, nil
	}
	if ep.client != nil && ep.client.Models != nil {
		return ep.client.Models, nil
	}
	return nil, fmt.Errorf("vertex client is not initialized")
}

type wrappedGenAIError struct {
	statusErr *provider.HTTPStatusError
	cause     error
}

func (e *wrappedGenAIError) Error() string {
	return e.statusErr.Error()
}

func (e *wrappedGenAIError) Unwrap() []error {
	return []error{e.statusErr, e.cause}
}

func wrapGenAIError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return &wrappedGenAIError{
			statusErr: &provider.HTTPStatusError{
				StatusCode: apiErr.Code,
				Code:       apiErr.Status,
				Message:    apiErr.Message,
			},
			cause: err,
		}
	}
	var apiErrPtr *genai.APIError
	if errors.As(err, &apiErrPtr) && apiErrPtr != nil {
		return &wrappedGenAIError{
			statusErr: &provider.HTTPStatusError{
				StatusCode: apiErrPtr.Code,
				Code:       apiErrPtr.Status,
				Message:    apiErrPtr.Message,
			},
			cause: err,
		}
	}
	return err
}

func (ep *Endpoint) processImageURL(ctx context.Context, imageURL *openai.ImageURL) (*genai.Part, error) {
	if imageURL == nil || strings.TrimSpace(imageURL.URL) == "" {
		return nil, fmt.Errorf("image url is required")
	}

	rawURL := strings.TrimSpace(imageURL.URL)
	if isGeminiFileURI(rawURL) {
		return &genai.Part{
			FileData: &genai.FileData{
				MIMEType: inferMimeTypeFromURI(rawURL),
				FileURI:  rawURL,
			},
		}, nil
	}

	if isDataURI(rawURL) {
		mimeType, data, err := parseInlineDataURI(ctx, rawURL)
		if err != nil {
			return nil, fmt.Errorf("failed to process image: %w", err)
		}
		return &genai.Part{
			InlineData: &genai.Blob{
				MIMEType: mimeType,
				Data:     data,
			},
		}, nil
	}

	if ep.imageDownloader == nil {
		return nil, fmt.Errorf("image downloader is not configured")
	}

	imageData, err := ep.imageDownloader.Download(ctx, rawURL)
	if err != nil {
		return nil, fmt.Errorf("failed to process image: %w", err)
	}
	if !image.IsImageMimeType(imageData.MimeType) {
		return nil, fmt.Errorf("invalid image format: %s", imageData.MimeType)
	}

	return &genai.Part{
		InlineData: &genai.Blob{
			MIMEType: imageData.MimeType,
			Data:     imageData.Data,
		},
	}, nil
}

func isGeminiFileURI(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "gs://") {
		return len(trimmed) > len("gs://")
	}
	if strings.HasPrefix(lower, "https://generativelanguage.googleapis.com/") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return false
		}
		return strings.EqualFold(u.Scheme, "https") &&
			strings.EqualFold(u.Host, "generativelanguage.googleapis.com") &&
			strings.Contains(u.Path, "/files/")
	}
	return false
}

func isDataURI(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "data:")
}

func isSupportedInlineMimeType(rawMime string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(rawMime))
	if err != nil {
		return "", false
	}
	mediaType = strings.ToLower(mediaType)
	switch {
	case mediaType == "application/pdf",
		mediaType == "application/json",
		mediaType == "application/xml",
		mediaType == "application/rtf":
		return mediaType, true
	case strings.HasPrefix(mediaType, "image/"):
		return mediaType, mediaType != "image/svg+xml"
	case strings.HasPrefix(mediaType, "audio/"),
		strings.HasPrefix(mediaType, "video/"),
		strings.HasPrefix(mediaType, "text/"):
		return mediaType, true
	default:
		return "", false
	}
}

func decodeBoundedBase64(encoded string, maxBytes int64) ([]byte, error) {
	cleaned := strings.TrimSpace(encoded)
	if cleaned == "" {
		return nil, fmt.Errorf("empty base64 data")
	}
	if int64(base64.StdEncoding.DecodedLen(len(cleaned))) > maxBytes+3 {
		return nil, fmt.Errorf("inline media exceeds maximum size of %d bytes", maxBytes)
	}
	data, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return nil, fmt.Errorf("failed to decode base64 data: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty base64 data")
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("inline media exceeds maximum size of %d bytes", maxBytes)
	}
	return data, nil
}

func parseInlineDataURI(ctx context.Context, rawURI string) (string, []byte, error) {
	trimmed := strings.TrimSpace(rawURI)
	commaIdx := strings.IndexByte(trimmed, ',')
	if commaIdx < 0 {
		return "", nil, fmt.Errorf("invalid data URI format")
	}

	header := trimmed[len("data:"):commaIdx]
	payload := trimmed[commaIdx+1:]

	headerParts := strings.Split(header, ";")
	rawMime := strings.TrimSpace(headerParts[0])
	isBase64 := false
	for _, param := range headerParts[1:] {
		if strings.EqualFold(strings.TrimSpace(param), "base64") {
			isBase64 = true
		}
	}

	mediaType, ok := isSupportedInlineMimeType(rawMime)
	if !ok {
		return "", nil, fmt.Errorf("unsupported media type: %q", rawMime)
	}

	budget := image.BudgetFromContext(ctx)
	if budget != nil {
		if remItems, _ := budget.Remaining(); remItems <= 0 {
			return "", nil, fmt.Errorf("%w: media count limit exceeded", image.ErrImageBudgetExceeded)
		}
	}

	var data []byte
	var err error
	if isBase64 {
		data, err = decodeBoundedBase64(payload, maxInlineMediaBytes)
		if err != nil {
			return "", nil, err
		}
	} else {
		if int64(len(payload)) > maxInlineMediaBytes {
			return "", nil, fmt.Errorf("inline media exceeds maximum size of %d bytes", maxInlineMediaBytes)
		}
		unescaped, uErr := url.PathUnescape(payload)
		if uErr == nil {
			data = []byte(unescaped)
		} else {
			data = []byte(payload)
		}
		if int64(len(data)) > maxInlineMediaBytes {
			return "", nil, fmt.Errorf("inline media exceeds maximum size of %d bytes", maxInlineMediaBytes)
		}
	}

	if budget != nil {
		if err := budget.Consume(int64(len(data))); err != nil {
			return "", nil, err
		}
	}

	return mediaType, data, nil
}

func inferMimeTypeFromURI(rawURI string) string {
	return inferMimeTypeFromFilenameOrURI("", rawURI)
}

var extensionMimeTypes = map[string]string{
	".pdf":      "application/pdf",
	".png":      "image/png",
	".jpg":      "image/jpeg",
	".jpeg":     "image/jpeg",
	".gif":      "image/gif",
	".webp":     "image/webp",
	".bmp":      "image/bmp",
	".tif":      "image/tiff",
	".tiff":     "image/tiff",
	".avif":     "image/avif",
	".heic":     "image/heic",
	".heif":     "image/heif",
	".mp3":      "audio/mpeg",
	".wav":      "audio/wav",
	".ogg":      "audio/ogg",
	".opus":     "audio/ogg",
	".flac":     "audio/flac",
	".aac":      "audio/aac",
	".m4a":      "audio/mp4",
	".mp4":      "video/mp4",
	".webm":     "video/webm",
	".mov":      "video/quicktime",
	".avi":      "video/x-msvideo",
	".mpg":      "video/mpeg",
	".mpeg":     "video/mpeg",
	".txt":      "text/plain",
	".csv":      "text/csv",
	".html":     "text/html",
	".htm":      "text/html",
	".md":       "text/markdown",
	".markdown": "text/markdown",
	".json":     "application/json",
	".xml":      "application/xml",
}

var inputAudioMimeTypes = map[string]string{
	"wav":   "audio/wav",
	"mp3":   "audio/mpeg",
	"mpeg":  "audio/mpeg",
	"ogg":   "audio/ogg",
	"opus":  "audio/ogg",
	"flac":  "audio/flac",
	"aac":   "audio/aac",
	"aiff":  "audio/aiff",
	"m4a":   "audio/mp4",
	"mp4":   "audio/mp4",
	"pcm":   "audio/L16",
	"pcm16": "audio/L16",
	"l16":   "audio/L16",
	"webm":  "audio/webm",
}

func inferMimeTypeFromFilenameOrURI(filename, rawURI string) string {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(filename)))
	if ext == "" && rawURI != "" {
		if u, err := url.Parse(strings.TrimSpace(rawURI)); err == nil && u.Path != "" {
			ext = strings.ToLower(path.Ext(u.Path))
		}
	}
	return extensionMimeTypes[ext]
}

func inputAudioFormatToMime(format string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(format))
	if strings.HasPrefix(normalized, "audio/") {
		return normalized, nil
	}
	if mimeType, ok := inputAudioMimeTypes[normalized]; ok {
		return mimeType, nil
	}
	return "", fmt.Errorf("unsupported input_audio format: %s", format)
}

func processInputAudioPart(ctx context.Context, audio *openai.InputAudio, sig []byte) (*genai.Part, error) {
	if audio == nil {
		return nil, fmt.Errorf("input_audio part missing input_audio")
	}
	raw := strings.TrimSpace(audio.Data)
	if raw == "" {
		return nil, fmt.Errorf("input_audio data is required")
	}
	if isDataURI(raw) {
		mimeType, data, err := parseInlineDataURI(ctx, raw)
		if err != nil {
			return nil, fmt.Errorf("failed to process input_audio: %w", err)
		}
		return &genai.Part{
			InlineData:       &genai.Blob{MIMEType: mimeType, Data: data},
			ThoughtSignature: sig,
		}, nil
	}
	mimeType, err := inputAudioFormatToMime(audio.Format)
	if err != nil {
		return nil, err
	}
	data, err := decodeBoundedBase64(raw, maxInlineMediaBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to decode input_audio: %w", err)
	}
	return &genai.Part{
		InlineData:       &genai.Blob{MIMEType: mimeType, Data: data},
		ThoughtSignature: sig,
	}, nil
}

func processFilePart(ctx context.Context, file *openai.FilePart, sig []byte) (*genai.Part, error) {
	if file == nil {
		return nil, fmt.Errorf("file part missing file")
	}
	if rawData := strings.TrimSpace(file.FileData); rawData != "" {
		if isDataURI(rawData) {
			mimeType, data, err := parseInlineDataURI(ctx, rawData)
			if err != nil {
				return nil, fmt.Errorf("failed to process file data: %w", err)
			}
			return &genai.Part{
				InlineData:       &genai.Blob{MIMEType: mimeType, Data: data},
				ThoughtSignature: sig,
			}, nil
		}
		data, err := decodeBoundedBase64(rawData, maxInlineMediaBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to decode file data: %w", err)
		}
		mimeType := inferMimeTypeFromFilenameOrURI(file.Filename, "")
		if mimeType == "" {
			detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
			if validated, ok := isSupportedInlineMimeType(detected); ok {
				mimeType = validated
			} else {
				mimeType = "application/pdf"
			}
		}
		return &genai.Part{
			InlineData:       &genai.Blob{MIMEType: mimeType, Data: data},
			ThoughtSignature: sig,
		}, nil
	}
	if fileID := strings.TrimSpace(file.FileID); fileID != "" {
		if isGeminiFileURI(fileID) {
			return &genai.Part{
				FileData: &genai.FileData{
					MIMEType: inferMimeTypeFromFilenameOrURI(file.Filename, fileID),
					FileURI:  fileID,
				},
				ThoughtSignature: sig,
			}, nil
		}
		return nil, fmt.Errorf("unsupported file_id URI: %s", fileID)
	}
	return nil, fmt.Errorf("file part requires file_data or file_id")
}

func processDocumentPart(ctx context.Context, doc *openai.DocumentPart, sig []byte) (*genai.Part, error) {
	if doc == nil {
		return nil, fmt.Errorf("document part missing document")
	}
	if doc.Text != "" {
		return &genai.Part{
			Text:             doc.Text,
			ThoughtSignature: sig,
		}, nil
	}
	if rawData := strings.TrimSpace(doc.Data); rawData != "" {
		if isDataURI(rawData) {
			mimeType, data, err := parseInlineDataURI(ctx, rawData)
			if err != nil {
				return nil, fmt.Errorf("failed to process document data: %w", err)
			}
			return &genai.Part{
				InlineData:       &genai.Blob{MIMEType: mimeType, Data: data},
				ThoughtSignature: sig,
			}, nil
		}
		data, err := decodeBoundedBase64(rawData, maxInlineMediaBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to decode document data: %w", err)
		}
		mimeType := strings.TrimSpace(doc.MediaType)
		if mimeType != "" {
			validated, ok := isSupportedInlineMimeType(mimeType)
			if !ok {
				return nil, fmt.Errorf("unsupported document media_type: %s", mimeType)
			}
			mimeType = validated
		} else {
			detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
			if validated, ok := isSupportedInlineMimeType(detected); ok {
				mimeType = validated
			} else {
				mimeType = "application/pdf"
			}
		}
		return &genai.Part{
			InlineData:       &genai.Blob{MIMEType: mimeType, Data: data},
			ThoughtSignature: sig,
		}, nil
	}
	if docURL := strings.TrimSpace(doc.URL); docURL != "" {
		if isGeminiFileURI(docURL) {
			mimeType := strings.TrimSpace(doc.MediaType)
			if mimeType == "" {
				mimeType = inferMimeTypeFromURI(docURL)
			}
			return &genai.Part{
				FileData: &genai.FileData{
					MIMEType: mimeType,
					FileURI:  docURL,
				},
				ThoughtSignature: sig,
			}, nil
		}
		if isDataURI(docURL) {
			mimeType, data, err := parseInlineDataURI(ctx, docURL)
			if err != nil {
				return nil, fmt.Errorf("failed to process document url: %w", err)
			}
			return &genai.Part{
				InlineData:       &genai.Blob{MIMEType: mimeType, Data: data},
				ThoughtSignature: sig,
			}, nil
		}
		return nil, fmt.Errorf("unsupported document URL: %s", docURL)
	}
	if fileID := strings.TrimSpace(doc.FileID); fileID != "" {
		if isGeminiFileURI(fileID) {
			mimeType := strings.TrimSpace(doc.MediaType)
			if mimeType == "" {
				mimeType = inferMimeTypeFromURI(fileID)
			}
			return &genai.Part{
				FileData: &genai.FileData{
					MIMEType: mimeType,
					FileURI:  fileID,
				},
				ThoughtSignature: sig,
			}, nil
		}
		return nil, fmt.Errorf("unsupported document file_id: %s", fileID)
	}
	return nil, fmt.Errorf("document part requires data, text, url, or file_id")
}

func isSystemRole(role string) bool {
	return strings.EqualFold(role, "system") || strings.EqualFold(role, "developer")
}

func isToolResponseRole(role string) bool {
	return strings.EqualFold(role, "tool") || strings.EqualFold(role, "function")
}

func extractToolMessageContent(content *openai.MessageContent) (string, bool) {
	if content == nil {
		return "", false
	}
	if content.String != nil {
		return *content.String, true
	}
	if len(content.Parts) == 0 {
		return "", false
	}
	var sb strings.Builder
	hasText := false
	for _, p := range content.Parts {
		if p.HasText() {
			sb.WriteString(p.GetText())
			hasText = true
		}
	}
	if !hasText {
		return "", false
	}
	return sb.String(), true
}

func parseToolResponsePayload(raw string) map[string]any {
	if obj, err := utils.JsonToMap(raw); err == nil && obj != nil {
		return obj
	}
	var val any
	if err := json.Unmarshal([]byte(raw), &val); err == nil {
		if m, ok := val.(map[string]any); ok && m != nil {
			return m
		}
		return map[string]any{"output": val}
	}
	return map[string]any{"output": raw}
}

func (ep *Endpoint) toGeminiMessages(ctx context.Context, openAiMessages []openai.Message) ([]*genai.Content, *genai.Content, error) {
	messageCount := len(openAiMessages)
	if messageCount == 0 {
		return nil, nil, nil
	}

	ctx = ep.withImageBudget(ctx)

	toolMap := make(map[string]string)
	geminiMessages := make([]*genai.Content, 0, messageCount)
	prevWasToolResponse := false
	for _, message := range openAiMessages {
		if isSystemRole(message.Role) {
			continue
		}

		for _, toolCall := range message.ToolCalls {
			if toolCall.Function != nil {
				toolMap[toolCall.Id] = toolCall.Function.Name
			}
		}
		parts, err := ep.toGeminiParts(ctx, message, toolMap)
		if err != nil {
			return nil, nil, err
		}
		isToolResp := isToolResponseRole(message.Role)
		if isToolResp && prevWasToolResponse && len(geminiMessages) > 0 {
			last := geminiMessages[len(geminiMessages)-1]
			last.Parts = append(last.Parts, parts...)
		} else {
			role := provider.ToGeminiRole(message.Role)
			if isToolResp {
				role = genai.RoleUser
			}
			geminiMessages = append(geminiMessages, &genai.Content{
				Role:  role,
				Parts: parts,
			})
		}
		prevWasToolResponse = isToolResp
	}
	if len(geminiMessages) == 0 {
		return nil, nil, fmt.Errorf("at least one non-system message is required")
	}
	lastIndex := len(geminiMessages) - 1
	history, last := geminiMessages[:lastIndex], geminiMessages[lastIndex]
	return history, last, nil
}

func (ep *Endpoint) toGeminiParts(ctx context.Context, message openai.Message, toolMap map[string]string) ([]*genai.Part, error) {
	if strings.EqualFold(message.Role, "tool") {
		rawContent, ok := extractToolMessageContent(message.Content)
		if !ok {
			return nil, fmt.Errorf("tool message must contain string content")
		}
		if message.ToolCallId == nil {
			return nil, fmt.Errorf("tool message must contain tool_call_id")
		}
		functionName, exists := toolMap[*message.ToolCallId]
		if !exists {
			if message.Name != nil && strings.TrimSpace(*message.Name) != "" {
				functionName = strings.TrimSpace(*message.Name)
			} else {
				return nil, fmt.Errorf("tool call ID %s not found in the previous messages", *message.ToolCallId)
			}
		}
		return []*genai.Part{
			{
				FunctionResponse: &genai.FunctionResponse{
					ID:       *message.ToolCallId,
					Name:     functionName,
					Response: parseToolResponsePayload(rawContent),
				},
			},
		}, nil
	}
	if strings.EqualFold(message.Role, "function") {
		rawContent, ok := extractToolMessageContent(message.Content)
		if !ok {
			return nil, fmt.Errorf("function message must contain string content")
		}
		if message.Name == nil {
			return nil, fmt.Errorf("function message must contain name")
		}
		return []*genai.Part{
			{
				FunctionResponse: &genai.FunctionResponse{
					Name:     *message.Name,
					Response: parseToolResponsePayload(rawContent),
				},
			},
		}, nil
	}

	var parts []*genai.Part
	if message.Content != nil {
		if message.Content.String != nil {
			parts = append(parts, &genai.Part{Text: *message.Content.String})
		} else if len(message.Content.Parts) > 0 {
			for _, part := range message.Content.Parts {
				sig, err := decodeThoughtSignature(part.ThoughtSignature)
				if err != nil {
					return nil, err
				}
				switch {
				case strings.EqualFold(part.Type, "thought"):
					parts = append(parts, &genai.Part{
						Text:             part.GetText(),
						Thought:          true,
						ThoughtSignature: sig,
					})
				case strings.EqualFold(part.Type, "input_audio") || part.InputAudio != nil:
					audioPart, err := processInputAudioPart(ctx, part.InputAudio, sig)
					if err != nil {
						return nil, err
					}
					parts = append(parts, audioPart)
				case strings.EqualFold(part.Type, "file") || part.File != nil:
					filePart, err := processFilePart(ctx, part.File, sig)
					if err != nil {
						return nil, err
					}
					parts = append(parts, filePart)
				case strings.EqualFold(part.Type, "document") || part.Document != nil:
					docPart, err := processDocumentPart(ctx, part.Document, sig)
					if err != nil {
						return nil, err
					}
					parts = append(parts, docPart)
				case strings.EqualFold(part.Type, "refusal") && part.Refusal != nil:
					parts = append(parts, &genai.Part{
						Text:             *part.Refusal,
						ThoughtSignature: sig,
					})
				case part.HasText():
					parts = append(parts, &genai.Part{
						Text:             part.GetText(),
						ThoughtSignature: sig,
					})
				case part.GetImageURL() != nil:
					imagePart, err := ep.processImageURL(ctx, part.GetImageURL())
					if err != nil {
						return nil, fmt.Errorf("failed to process image content: %w", err)
					}
					imagePart.ThoughtSignature = sig
					parts = append(parts, imagePart)
				case (part.Type == "" || strings.EqualFold(part.Type, "text")) && len(sig) > 0:
					parts = append(parts, &genai.Part{
						ThoughtSignature: sig,
					})
				default:
					return nil, fmt.Errorf("unsupported content part type: %s", part.Type)
				}
			}
		}
	}

	if message.FunctionCall != nil {
		var arguments map[string]any
		if strings.TrimSpace(message.FunctionCall.Arguments) == "" {
			arguments = map[string]any{}
		} else {
			var err error
			arguments, err = utils.JsonToMap(message.FunctionCall.Arguments)
			if err != nil {
				return nil, err
			}
		}
		parts = append(parts, &genai.Part{
			FunctionCall: &genai.FunctionCall{
				Name: message.FunctionCall.Name,
				Args: arguments,
			},
		})
	}

	if len(message.ToolCalls) > 0 {
		for _, toolCall := range message.ToolCalls {
			if toolCall.Type != "function" {
				return nil, fmt.Errorf("unsupported tool call type: %s", toolCall.Type)
			}
			if toolCall.Function == nil {
				return nil, fmt.Errorf("tool call %s missing function definition", toolCall.Id)
			}
			var arguments map[string]any
			if strings.TrimSpace(toolCall.Function.Arguments) == "" {
				arguments = map[string]any{}
			} else {
				var err error
				arguments, err = utils.JsonToMap(toolCall.Function.Arguments)
				if err != nil {
					return nil, err
				}
			}
			sig, err := decodeThoughtSignature(toolCall.ThoughtSignature)
			if err != nil {
				return nil, err
			}
			parts = append(parts, &genai.Part{
				FunctionCall: &genai.FunctionCall{
					ID:   toolCall.Id,
					Name: toolCall.Function.Name,
					Args: arguments,
				},
				ThoughtSignature: sig,
			})
		}
	}

	if len(parts) == 0 && message.Refusal != nil {
		parts = append(parts, &genai.Part{Text: *message.Refusal})
	}

	if len(parts) == 0 {
		return nil, fmt.Errorf("message must have content, refusal, function_call, or tool_calls")
	}
	return parts, nil
}

func (ep *Endpoint) buildContents(ctx context.Context, messages []openai.Message) ([]*genai.Content, error) {
	history, messageToSend, err := ep.toGeminiMessages(ctx, messages)
	if err != nil {
		return nil, err
	}
	if messageToSend == nil {
		return nil, fmt.Errorf("at least one non-system message is required")
	}
	contents := make([]*genai.Content, 0, len(history)+1)
	contents = append(contents, history...)
	contents = append(contents, messageToSend)
	return contents, nil
}

func (ep *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if isVertexClaudeModel(openaiRequest.Model) {
		if ep.claudeEndpoint == nil {
			return nil, fmt.Errorf("vertex claude backend is not initialized")
		}
		return ep.claudeEndpoint.GenerateChatCompletion(ctx, openaiRequest)
	}
	models, err := ep.getModels()
	if err != nil {
		return nil, err
	}

	config, err := toGeminiConfig(openaiRequest)
	if err != nil {
		return nil, err
	}

	contents, err := ep.buildContents(ctx, openaiRequest.Messages)
	if err != nil {
		return nil, err
	}

	geminiResponse, err := models.GenerateContent(ctx, openaiRequest.Model, contents, config)
	if err != nil {
		return nil, wrapGenAIError(err)
	}

	openaiResponse, err := toOpenAiResponse(geminiResponse)
	if err != nil {
		return nil, err
	}

	return openai.FinalizeResponse(ep.Provider(), ep.Region(), openaiRequest.Model, openaiResponse), nil
}

func (ep *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if openaiRequest != nil && isVertexClaudeModel(openaiRequest.Model) {
		if ep.claudeEndpoint == nil {
			responseCh := make(chan *openai.ChatCompletionStreamResponse)
			errorCh := make(chan error, 1)
			errorCh <- fmt.Errorf("vertex claude backend is not initialized")
			close(responseCh)
			close(errorCh)
			return responseCh, errorCh
		}
		return ep.claudeEndpoint.GenerateChatCompletionStream(ctx, openaiRequest)
	}

	responseCh := make(chan *openai.ChatCompletionStreamResponse)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if openaiRequest == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}
		models, err := ep.getModels()
		if err != nil {
			errorCh <- err
			return
		}

		config, err := toGeminiConfig(openaiRequest)
		if err != nil {
			errorCh <- err
			return
		}

		contents, err := ep.buildContents(ctx, openaiRequest.Messages)
		if err != nil {
			errorCh <- err
			return
		}

		streamID := ""
		created := time.Now().Unix()
		sentRole := false
		var nextToolIdx int32
		sawToolCall := make(map[int32]bool)

		emit := func(chunk *openai.ChatCompletionStreamResponse) bool {
			if streamID != "" {
				chunk.Id = streamID
			}
			chunk.Created = created
			finalized := openai.FinalizeStreamResponse(ep.Provider(), ep.Region(), openaiRequest.Model, chunk)
			if streamID == "" {
				streamID = finalized.Id
			}
			select {
			case responseCh <- finalized:
				return true
			case <-ctx.Done():
				return false
			}
		}

		for resp, err := range models.GenerateContentStream(ctx, openaiRequest.Model, contents, config) {
			if err != nil {
				if ctx.Err() == nil {
					errorCh <- wrapGenAIError(err)
				}
				return
			}
			if ctx.Err() != nil {
				return
			}
			if resp == nil {
				continue
			}

			var usage *openai.Usage
			if resp.UsageMetadata != nil {
				u := toOpenAiUsage(resp.UsageMetadata)
				usage = &u
			}

			if !sentRole {
				role := "assistant"
				sentRole = true
				if !emit(&openai.ChatCompletionStreamResponse{
					Choices: []openai.ChoiceDelta{
						{
							Index: 0,
							Delta: openai.MessageDelta{Role: &role},
						},
					},
				}) {
					return
				}
			}

			emittedChoice := false
			if len(resp.Candidates) == 0 && resp.PromptFeedback != nil &&
				resp.PromptFeedback.BlockReason != "" &&
				resp.PromptFeedback.BlockReason != genai.BlockedReasonUnspecified {
				fr := "content_filter"
				emittedChoice = true
				if !emit(&openai.ChatCompletionStreamResponse{
					Choices: []openai.ChoiceDelta{
						{
							Index:        0,
							Delta:        openai.MessageDelta{},
							FinishReason: &fr,
						},
					},
					Usage: usage,
				}) {
					return
				}
				usage = nil
			}

			for _, candidate := range resp.Candidates {
				if candidate == nil {
					continue
				}

				if candidate.Content != nil {
					for _, part := range candidate.Content.Parts {
						if part == nil {
							continue
						}
						delta := openai.MessageDelta{}
						encodedSig := encodeThoughtSignature(part.ThoughtSignature)
						switch {
						case part.Thought && part.Text != "":
							thinking := part.Text
							delta.ReasoningContent = &thinking
							if encodedSig != "" {
								sig := encodedSig
								delta.ThoughtSignature = &sig
							}
						case part.Text != "":
							text := part.Text
							delta.Content = &text
							if encodedSig != "" {
								sig := encodedSig
								delta.ThoughtSignature = &sig
							}
						case part.FunctionCall != nil:
							argsJSON, err := utils.MapToJson(part.FunctionCall.Args)
							if err != nil {
								errorCh <- err
								return
							}
							toolIdx := nextToolIdx
							nextToolIdx++
							sawToolCall[candidate.Index] = true
							id := strings.TrimSpace(part.FunctionCall.ID)
							if id == "" {
								id = fmt.Sprintf("call_%s_%d", part.FunctionCall.Name, toolIdx)
							}
							fnType := "function"
							delta.ToolCalls = []openai.ToolCallDelta{
								{
									Index: &toolIdx,
									Id:    &id,
									Type:  &fnType,
									Function: &openai.FunctionCall{
										Name:      part.FunctionCall.Name,
										Arguments: argsJSON,
									},
									ThoughtSignature: encodedSig,
								},
							}
						case part.ExecutableCode != nil:
							formatted := formatExecutableCode(part.ExecutableCode)
							if formatted == "" && encodedSig == "" {
								continue
							}
							if formatted != "" {
								delta.Content = &formatted
							}
							if encodedSig != "" {
								sig := encodedSig
								delta.ThoughtSignature = &sig
							}
						case part.CodeExecutionResult != nil:
							formatted := formatCodeExecutionResult(part.CodeExecutionResult)
							if formatted == "" && encodedSig == "" {
								continue
							}
							if formatted != "" {
								delta.Content = &formatted
							}
							if encodedSig != "" {
								sig := encodedSig
								delta.ThoughtSignature = &sig
							}
						case part.InlineData != nil && len(part.InlineData.Data) > 0:
							dataURI := inlineDataToDataURI(part.InlineData)
							delta.Content = &dataURI
							if encodedSig != "" {
								sig := encodedSig
								delta.ThoughtSignature = &sig
							}
						case encodedSig != "":
							sig := encodedSig
							delta.ThoughtSignature = &sig
						default:
							continue
						}

						emittedChoice = true
						if !emit(&openai.ChatCompletionStreamResponse{
							Choices: []openai.ChoiceDelta{
								{
									Index: candidate.Index,
									Delta: delta,
								},
							},
						}) {
							return
						}
					}
				}

				if candidate.FinishReason != "" && candidate.FinishReason != genai.FinishReasonUnspecified {
					fr := toOpenAiFinishReason(candidate.FinishReason)
					if candidate.FinishReason == genai.FinishReasonStop && sawToolCall[candidate.Index] {
						fr = "tool_calls"
					}
					emittedChoice = true
					if !emit(&openai.ChatCompletionStreamResponse{
						Choices: []openai.ChoiceDelta{
							{
								Index:        candidate.Index,
								Delta:        openai.MessageDelta{},
								FinishReason: &fr,
							},
						},
						Usage: usage,
					}) {
						return
					}
					usage = nil
				}
			}

			if usage != nil && !emittedChoice {
				if !emit(&openai.ChatCompletionStreamResponse{
					Choices: []openai.ChoiceDelta{},
					Usage:   usage,
				}) {
					return
				}
			}
		}
	}()

	return responseCh, errorCh
}

func (ep *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if len(embeddingRequest.Input) == 0 {
		return nil, fmt.Errorf("embedding input is required")
	}

	contents := make([]*genai.Content, len(embeddingRequest.Input))
	for i, text := range embeddingRequest.Input {
		if strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("embedding input at index %d is empty", i)
		}
		contents[i] = genai.NewContentFromText(text, genai.RoleUser)
	}

	model := strings.TrimSpace(embeddingRequest.Model)
	if model == "" {
		model = defaultEmbeddingModel
	}

	var config *genai.EmbedContentConfig
	if embeddingRequest.Dimensions != nil {
		if *embeddingRequest.Dimensions <= 0 {
			return nil, fmt.Errorf("dimensions must be positive, got %d", *embeddingRequest.Dimensions)
		}
		dim := *embeddingRequest.Dimensions
		config = &genai.EmbedContentConfig{
			OutputDimensionality: &dim,
		}
	}

	models, err := ep.getModels()
	if err != nil {
		return nil, err
	}

	resp, err := models.EmbedContent(ctx, model, contents, config)
	if err != nil {
		return nil, wrapGenAIError(err)
	}
	if resp == nil || len(resp.Embeddings) == 0 {
		return nil, fmt.Errorf("empty embedding response from Vertex AI provider")
	}

	data := make([]openai.EmbeddingObject, len(resp.Embeddings))
	for i, emb := range resp.Embeddings {
		if emb == nil {
			return nil, fmt.Errorf("embedding at index %d is empty", i)
		}
		data[i] = openai.EmbeddingObject{
			Object:    "embedding",
			Embedding: emb.Values,
			Index:     clampIntToInt32(i),
		}
	}

	return &openai.EmbeddingResponse{
		Object: "list",
		Data:   data,
		Model:  model,
		Usage:  toOpenAIEmbeddingUsage(resp, embeddingRequest.Input),
	}, nil
}

func (ep *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	prompt := strings.TrimSpace(imageRequest.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	model := defaultImageModel
	if imageRequest.Model != nil && strings.TrimSpace(*imageRequest.Model) != "" {
		model = strings.TrimSpace(*imageRequest.Model)
	}

	numImages := int32(1)
	if imageRequest.N != nil {
		if *imageRequest.N <= 0 {
			return nil, fmt.Errorf("n must be positive, got %d", *imageRequest.N)
		}
		numImages = *imageRequest.N
	}

	aspectRatio, err := mapSizeToAspectRatio(imageRequest.Size)
	if err != nil {
		return nil, err
	}

	if imageRequest.ResponseFormat != nil {
		rf := strings.ToLower(strings.TrimSpace(*imageRequest.ResponseFormat))
		if rf != "" && rf != "b64_json" && rf != "url" {
			return nil, fmt.Errorf("unsupported response_format: %s", *imageRequest.ResponseFormat)
		}
	}

	models, err := ep.getModels()
	if err != nil {
		return nil, err
	}

	if isGeminiMultimodalImageModel(model) {
		imageSize := mapImageSizeHint(imageRequest.Size, imageRequest.Quality, true)
		return generateMultimodalImages(ctx, models, model, prompt, numImages, aspectRatio, imageSize)
	}

	imageSize := mapImageSizeHint(imageRequest.Size, imageRequest.Quality, false)
	imgConfig := &genai.GenerateImagesConfig{
		NumberOfImages: numImages,
		AspectRatio:    aspectRatio,
		ImageSize:      imageSize,
		OutputMIMEType: "image/png",
	}
	resp, err := models.GenerateImages(ctx, model, prompt, imgConfig)
	if err != nil {
		return nil, wrapGenAIError(err)
	}
	if resp == nil || len(resp.GeneratedImages) == 0 {
		return nil, fmt.Errorf("no images generated")
	}

	data := make([]openai.ImageData, 0, len(resp.GeneratedImages))
	for _, generated := range resp.GeneratedImages {
		if generated == nil || generated.Image == nil {
			continue
		}
		var item openai.ImageData
		switch {
		case len(generated.Image.ImageBytes) > 0:
			b64 := base64.StdEncoding.EncodeToString(generated.Image.ImageBytes)
			item.B64JSON = &b64
		case generated.Image.GCSURI != "":
			uri := generated.Image.GCSURI
			item.URL = &uri
		default:
			continue
		}
		if generated.EnhancedPrompt != "" {
			revised := generated.EnhancedPrompt
			item.RevisedPrompt = &revised
		}
		data = append(data, item)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("no images generated")
	}

	return &openai.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data:    data,
	}, nil
}

func generateMultimodalImages(
	ctx context.Context,
	models geminiModels,
	model string,
	prompt string,
	numImages int32,
	aspectRatio string,
	imageSize string,
) (*openai.ImageGenerationResponse, error) {
	cfg := &genai.GenerateContentConfig{
		ResponseModalities: []string{string(genai.ModalityImage)},
	}
	if aspectRatio != "" || imageSize != "" {
		cfg.ImageConfig = &genai.ImageConfig{
			AspectRatio: aspectRatio,
			ImageSize:   imageSize,
		}
	}
	if numImages > 1 {
		cfg.CandidateCount = numImages
	}

	resp, err := models.GenerateContent(ctx, model, genai.Text(prompt), cfg)
	if err != nil {
		return nil, wrapGenAIError(err)
	}
	if resp == nil {
		return nil, fmt.Errorf("empty image generation response")
	}

	var data []openai.ImageData
	for _, candidate := range resp.Candidates {
		if candidate == nil || candidate.Content == nil {
			continue
		}
		for _, part := range candidate.Content.Parts {
			if part == nil || part.InlineData == nil || len(part.InlineData.Data) == 0 {
				continue
			}
			b64 := base64.StdEncoding.EncodeToString(part.InlineData.Data)
			data = append(data, openai.ImageData{
				B64JSON: &b64,
			})
		}
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("no images generated")
	}

	return &openai.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data:    data,
	}, nil
}

func isGeminiMultimodalImageModel(model string) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	normalized = strings.TrimPrefix(normalized, "models/")
	return strings.HasPrefix(normalized, "gemini-")
}

func mapSizeToAspectRatio(size *string) (string, error) {
	if size == nil {
		return "", nil
	}
	trimmed := strings.ToLower(strings.TrimSpace(*size))
	if trimmed == "" {
		return "", nil
	}
	switch trimmed {
	case "1:1", "1:4", "4:1", "1:8", "8:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9":
		return trimmed, nil
	case "512", "1k", "2k", "4k", "8k":
		return "", nil
	}

	parts := strings.Split(trimmed, "x")
	if len(parts) != 2 {
		return "", fmt.Errorf("unsupported image size: %q", *size)
	}
	width, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || width <= 0 || height <= 0 {
		return "", fmt.Errorf("unsupported image size: %q", *size)
	}

	ratio := float64(width) / float64(height)
	type candidate struct {
		label string
		ratio float64
	}
	supported := []candidate{
		{label: "1:1", ratio: 1.0},
		{label: "2:3", ratio: 2.0 / 3.0},
		{label: "3:2", ratio: 3.0 / 2.0},
		{label: "3:4", ratio: 3.0 / 4.0},
		{label: "4:3", ratio: 4.0 / 3.0},
		{label: "4:5", ratio: 4.0 / 5.0},
		{label: "5:4", ratio: 5.0 / 4.0},
		{label: "9:16", ratio: 9.0 / 16.0},
		{label: "16:9", ratio: 16.0 / 9.0},
		{label: "21:9", ratio: 21.0 / 9.0},
	}
	best := supported[0]
	bestDiff := math.Abs(ratio - best.ratio)
	for _, c := range supported[1:] {
		if diff := math.Abs(ratio - c.ratio); diff < bestDiff {
			best = c
			bestDiff = diff
		}
	}
	return best.label, nil
}

func mapImageSizeHint(size *string, quality *string, multimodal bool) string {
	if size != nil {
		trimmed := strings.ToUpper(strings.TrimSpace(*size))
		switch trimmed {
		case "512":
			if multimodal {
				return "512"
			}
			return "1K"
		case "1K", "2K":
			return trimmed
		case "4K", "8K":
			if multimodal {
				return trimmed
			}
			return "2K"
		}
		if parts := strings.Split(strings.ToLower(trimmed), "x"); len(parts) == 2 {
			width, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
			height, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
			if errW == nil && errH == nil && width > 0 && height > 0 {
				maxDim := width
				if height > maxDim {
					maxDim = height
				}
				switch {
				case maxDim >= 3072:
					if multimodal {
						return "4K"
					}
					return "2K"
				case maxDim >= 1536:
					return "2K"
				case maxDim <= 512 && multimodal:
					return "512"
				}
			}
		}
	}
	if quality != nil {
		switch strings.ToLower(strings.TrimSpace(*quality)) {
		case "hd", "high", "2k":
			return "2K"
		case "4k":
			if multimodal {
				return "4K"
			}
			return "2K"
		case "1k":
			return "1K"
		case "512":
			if multimodal {
				return "512"
			}
			return "1K"
		}
	}
	return ""
}

func toOpenAIEmbeddingUsage(resp *genai.EmbedContentResponse, inputs []string) openai.EmbeddingUsage {
	if resp != nil && resp.UsageMetadata != nil {
		prompt := resp.UsageMetadata.PromptTokenCount
		total := resp.UsageMetadata.TotalTokenCount
		if prompt > 0 || total > 0 {
			if total == 0 {
				total = prompt
			}
			if prompt == 0 {
				prompt = total
			}
			return openai.EmbeddingUsage{
				PromptTokens: prompt,
				TotalTokens:  total,
			}
		}
	}

	if resp != nil {
		var tokenSum float64
		for _, emb := range resp.Embeddings {
			if emb != nil && emb.Statistics != nil && emb.Statistics.TokenCount > 0 {
				tokenSum += float64(emb.Statistics.TokenCount)
			}
		}
		if tokenSum > 0 {
			tokens := clampInt64ToInt32(int64(math.Round(tokenSum)))
			return openai.EmbeddingUsage{
				PromptTokens: tokens,
				TotalTokens:  tokens,
			}
		}
		if resp.Metadata != nil && resp.Metadata.BillableCharacterCount > 0 {
			est := (int64(resp.Metadata.BillableCharacterCount) + 3) / 4
			tokens := clampInt64ToInt32(est)
			return openai.EmbeddingUsage{
				PromptTokens: tokens,
				TotalTokens:  tokens,
			}
		}
	}

	var est int64
	for _, text := range inputs {
		chars := int64(len(text))
		if chars > 0 {
			est += (chars + 3) / 4
		}
	}
	tokens := clampInt64ToInt32(est)
	return openai.EmbeddingUsage{
		PromptTokens: tokens,
		TotalTokens:  tokens,
	}
}

func clampIntToInt32(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}

func clampInt64ToInt32(v int64) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}

func (ep *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription not supported by Vertex AI provider")
}

func (ep *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by Vertex AI provider")
}

func (ep *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation not supported by Vertex AI provider")
}

func (ep *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not supported by Vertex AI provider")
}

func (ep *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Vertex AI provider")
}

func (ep *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Vertex AI provider")
}

func (ep *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Vertex AI provider")
}

func (ep *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by Vertex AI provider")
}

func (ep *Endpoint) Provider() string {
	return "vertex"
}

func (ep *Endpoint) Region() string {
	return ep.region
}

func (ep *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	models, err := ep.getModels()
	if err != nil {
		return 0, err
	}
	config := &genai.GenerateContentConfig{MaxOutputTokens: 1}
	content := []*genai.Content{
		{
			Parts: []*genai.Part{{Text: "Ping"}},
			Role:  "user",
		},
	}

	start := time.Now()
	if _, err := models.GenerateContent(ctx, pingModel, content, config); err != nil {
		return 0, wrapGenAIError(err)
	}
	return time.Since(start), nil
}

func (ep *Endpoint) Shutdown() error {
	if ep.claudeEndpoint != nil {
		return ep.claudeEndpoint.Shutdown()
	}
	return nil
}

func toGeminiConfig(openaiRequest *openai.ChatCompletionRequest) (*genai.GenerateContentConfig, error) {
	config := &genai.GenerateContentConfig{}
	config.SystemInstruction = toGeminiSystemInstruction(openaiRequest)
	config.Temperature = openaiRequest.Temperature
	config.TopP = openaiRequest.TopP
	config.TopK = openaiRequest.TopK
	config.Seed = openaiRequest.Seed
	config.PresencePenalty = openaiRequest.PresencePenalty
	config.FrequencyPenalty = openaiRequest.FrequencyPenalty

	if openaiRequest.MaxTokens != nil {
		config.MaxOutputTokens = *openaiRequest.MaxTokens
	} else if openaiRequest.MaxCompletionTokens != nil {
		config.MaxOutputTokens = *openaiRequest.MaxCompletionTokens
	}

	if openaiRequest.CandidateCount != nil {
		if *openaiRequest.CandidateCount < 1 || *openaiRequest.CandidateCount > 8 {
			return nil, fmt.Errorf("unsupported candidate count: %d, must be between 1 and 8", *openaiRequest.CandidateCount)
		}
		config.CandidateCount = *openaiRequest.CandidateCount
	}

	if openaiRequest.StopSequences != nil {
		config.StopSequences = openaiRequest.StopSequences.Sequences
	}

	if modalities := resolveResponseModalities(openaiRequest); len(modalities) > 0 {
		config.ResponseModalities = modalities
	}

	applyGeminiThinkingConfig(config, openaiRequest)

	safetySettings, err := toGeminiSafetySettings(openaiRequest.SafetySettings)
	if err != nil {
		return nil, err
	}
	config.SafetySettings = safetySettings

	if err := setToolsAndFunctions(config, openaiRequest); err != nil {
		return nil, err
	}

	if err := setResponseFormat(config, openaiRequest); err != nil {
		return nil, err
	}

	return config, nil
}

func resolveResponseModalities(req *openai.ChatCompletionRequest) []string {
	var raw []string
	switch {
	case len(req.ResponseModalities) > 0:
		raw = req.ResponseModalities
	case req.Modalities != nil && len(*req.Modalities) > 0:
		raw = *req.Modalities
	default:
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, m := range raw {
		if upper := strings.ToUpper(strings.TrimSpace(m)); upper != "" {
			out = append(out, upper)
		}
	}
	return out
}

func toGeminiSafetySettings(settings []openai.SafetySetting) ([]*genai.SafetySetting, error) {
	if len(settings) == 0 {
		return []*genai.SafetySetting{
			{Category: genai.HarmCategoryHarassment, Threshold: genai.HarmBlockThresholdBlockNone},
			{Category: genai.HarmCategoryHateSpeech, Threshold: genai.HarmBlockThresholdBlockNone},
			{Category: genai.HarmCategorySexuallyExplicit, Threshold: genai.HarmBlockThresholdBlockNone},
			{Category: genai.HarmCategoryDangerousContent, Threshold: genai.HarmBlockThresholdBlockNone},
		}, nil
	}

	result := make([]*genai.SafetySetting, len(settings))
	for i, s := range settings {
		category := strings.TrimSpace(s.Category)
		threshold := strings.TrimSpace(s.Threshold)
		if category == "" {
			return nil, fmt.Errorf("safety_settings[%d].category is required", i)
		}
		if threshold == "" {
			return nil, fmt.Errorf("safety_settings[%d].threshold is required", i)
		}
		setting := &genai.SafetySetting{
			Category:  genai.HarmCategory(category),
			Threshold: genai.HarmBlockThreshold(threshold),
		}
		if method := strings.TrimSpace(s.Method); method != "" {
			setting.Method = genai.HarmBlockMethod(method)
		}
		result[i] = setting
	}
	return result, nil
}

func decodeThoughtSignature(encoded string) ([]byte, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 thought_signature: %w", err)
	}
	return decoded, nil
}

func encodeThoughtSignature(sig []byte) string {
	if len(sig) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(sig)
}

func parseGeminiThinkingLevel(raw string) (genai.ThinkingLevel, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "MINIMAL":
		return genai.ThinkingLevelMinimal, true
	case "LOW":
		return genai.ThinkingLevelLow, true
	case "MEDIUM":
		return genai.ThinkingLevelMedium, true
	case "HIGH":
		return genai.ThinkingLevelHigh, true
	case "XHIGH":
		return genai.ThinkingLevelXhigh, true
	default:
		return "", false
	}
}

func usesGeminiThinkingLevel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "models/")
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}
	if !strings.HasPrefix(m, "gemini-") {
		return false
	}
	rest := strings.TrimPrefix(m, "gemini-")
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	major, err := strconv.Atoi(rest[:i])
	if err != nil {
		return false
	}
	return major >= 3
}

func applyGeminiThinkingConfig(config *genai.GenerateContentConfig, req *openai.ChatCompletionRequest) {
	if req.Thinking != nil {
		thinkingType := strings.ToLower(strings.TrimSpace(req.Thinking.Type))
		if thinkingType == "disabled" {
			zero := int32(0)
			config.ThinkingConfig = &genai.ThinkingConfig{
				IncludeThoughts: false,
				ThinkingBudget:  &zero,
			}
			return
		}

		includeThoughts := true
		if req.Thinking.IncludeThoughts != nil {
			includeThoughts = *req.Thinking.IncludeThoughts
		}

		if level, ok := parseGeminiThinkingLevel(req.Thinking.ThinkingLevel); ok {
			config.ThinkingConfig = &genai.ThinkingConfig{
				IncludeThoughts: includeThoughts,
				ThinkingLevel:   level,
			}
			return
		}

		if thinkingType == "enabled" || thinkingType == "adaptive" ||
			req.Thinking.BudgetTokens != nil || req.Thinking.IncludeThoughts != nil {
			tc := &genai.ThinkingConfig{
				IncludeThoughts: includeThoughts,
			}
			if req.Thinking.BudgetTokens != nil && *req.Thinking.BudgetTokens != 0 {
				budget := *req.Thinking.BudgetTokens
				tc.ThinkingBudget = &budget
			}
			config.ThinkingConfig = tc
		}
		return
	}

	if req.ReasoningEffort != nil {
		effort := strings.ToLower(strings.TrimSpace(*req.ReasoningEffort))
		if usesGeminiThinkingLevel(req.Model) {
			switch effort {
			case "none":
				config.ThinkingConfig = &genai.ThinkingConfig{
					IncludeThoughts: false,
					ThinkingLevel:   genai.ThinkingLevelMinimal,
				}
			case "minimal":
				config.ThinkingConfig = &genai.ThinkingConfig{
					IncludeThoughts: true,
					ThinkingLevel:   genai.ThinkingLevelMinimal,
				}
			case "low":
				config.ThinkingConfig = &genai.ThinkingConfig{
					IncludeThoughts: true,
					ThinkingLevel:   genai.ThinkingLevelLow,
				}
			case "medium":
				config.ThinkingConfig = &genai.ThinkingConfig{
					IncludeThoughts: true,
					ThinkingLevel:   genai.ThinkingLevelMedium,
				}
			case "high":
				config.ThinkingConfig = &genai.ThinkingConfig{
					IncludeThoughts: true,
					ThinkingLevel:   genai.ThinkingLevelHigh,
				}
			case "xhigh":
				config.ThinkingConfig = &genai.ThinkingConfig{
					IncludeThoughts: true,
					ThinkingLevel:   genai.ThinkingLevelXhigh,
				}
			}
			return
		}

		var budget int32
		switch effort {
		case "none":
			config.ThinkingConfig = &genai.ThinkingConfig{
				IncludeThoughts: false,
			}
			return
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
			return
		}
		config.ThinkingConfig = &genai.ThinkingConfig{
			IncludeThoughts: true,
			ThinkingBudget:  &budget,
		}
	}
}

func hasStrictFunctionTool(tools []openai.Tool) bool {
	for _, t := range tools {
		if t.Type == "function" && t.Function.Strict != nil && *t.Function.Strict {
			return true
		}
	}
	return false
}

func setToolsAndFunctions(config *genai.GenerateContentConfig, openaiRequest *openai.ChatCompletionRequest) error {
	hasFunctions := len(openaiRequest.Functions) > 0
	hasTools := len(openaiRequest.Tools) > 0

	if hasFunctions && hasTools {
		return fmt.Errorf("functions and tools are mutually exclusive")
	}

	if hasFunctions {
		tools, err := toGeminiToolsFromFunctions(openaiRequest.Functions)
		if err != nil {
			return err
		}
		config.Tools = tools

		toolConfig, err := toGeminiToolConfigFromFunctions(openaiRequest.FunctionCall)
		if err != nil {
			return err
		}
		config.ToolConfig = toolConfig
	} else if hasTools {
		tools, err := toGeminiTools(openaiRequest.Tools)
		if err != nil {
			return err
		}
		config.Tools = tools

		toolConfig, err := toGeminiToolConfig(openaiRequest.ToolChoice)
		if err != nil {
			return err
		}
		if hasStrictFunctionTool(openaiRequest.Tools) {
			if toolConfig == nil {
				toolConfig = &genai.ToolConfig{
					FunctionCallingConfig: &genai.FunctionCallingConfig{
						Mode: genai.FunctionCallingConfigModeValidated,
					},
				}
			} else if toolConfig.FunctionCallingConfig != nil && toolConfig.FunctionCallingConfig.Mode == genai.FunctionCallingConfigModeAuto {
				toolConfig.FunctionCallingConfig.Mode = genai.FunctionCallingConfigModeValidated
			}
		}
		config.ToolConfig = toolConfig
	}

	if openaiRequest.WebSearchOptions != nil {
		config.Tools = append(config.Tools, &genai.Tool{
			GoogleSearch: &genai.GoogleSearch{},
		})
	}

	return nil
}

func setResponseFormat(config *genai.GenerateContentConfig, openaiRequest *openai.ChatCompletionRequest) error {
	format := openaiRequest.ResponseFormat
	if format == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(format.Type)) {
	case "json_schema":
		if format.JsonSchema == nil {
			return fmt.Errorf("missing json_schema in response_format")
		}
		config.ResponseMIMEType = "application/json"
		if format.JsonSchema.Schema != nil {
			rawSchema, err := toGeminiJSONSchema(format.JsonSchema.Schema)
			if err != nil {
				return err
			}
			config.ResponseJsonSchema = rawSchema
		}
		return nil
	case "json_object":
		config.ResponseMIMEType = "application/json"
		return nil
	case "text", "plain_text":
		config.ResponseMIMEType = "text/plain"
		return nil
	default:
		return fmt.Errorf("unsupported response format: %s", format.Type)
	}
}

func toGeminiSystemInstruction(openAiRequest *openai.ChatCompletionRequest) *genai.Content {
	var parts []*genai.Part
	for _, message := range openAiRequest.Messages {
		if !isSystemRole(message.Role) {
			continue
		}
		if message.Content == nil {
			continue
		}
		if message.Content.String != nil {
			parts = append(parts, &genai.Part{Text: *message.Content.String})
			continue
		}
		for _, part := range message.Content.Parts {
			if part.HasText() {
				parts = append(parts, &genai.Part{Text: part.GetText()})
			}
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return &genai.Content{Parts: parts}
}

func toGeminiTools(tools []openai.Tool) ([]*genai.Tool, error) {
	geminiFunctions := make([]*genai.FunctionDeclaration, 0, len(tools))
	var extraTools []*genai.Tool
	for _, tool := range tools {
		switch strings.ToLower(strings.TrimSpace(tool.Type)) {
		case "function":
			var description string
			if tool.Function.Description == nil {
				description = strings.TrimSpace(fmt.Sprintf("Tool %s", tool.Function.Name))
			} else {
				description = *tool.Function.Description
			}
			paramsSchema, err := toGeminiJSONSchema(tool.Function.Parameters)
			if err != nil {
				return nil, err
			}
			decl := &genai.FunctionDeclaration{
				Name:        tool.Function.Name,
				Description: description,
			}
			if paramsSchema != nil {
				decl.ParametersJsonSchema = paramsSchema
			}
			geminiFunctions = append(geminiFunctions, decl)
		case "google_search":
			extraTools = append(extraTools, &genai.Tool{GoogleSearch: &genai.GoogleSearch{}})
		case "code_execution":
			extraTools = append(extraTools, &genai.Tool{CodeExecution: &genai.ToolCodeExecution{}})
		default:
			return nil, fmt.Errorf("unsupported tool type: %s", tool.Type)
		}
	}
	result := make([]*genai.Tool, 0, 1+len(extraTools))
	if len(geminiFunctions) > 0 {
		result = append(result, &genai.Tool{FunctionDeclarations: geminiFunctions})
	}
	result = append(result, extraTools...)
	return result, nil
}

func toGeminiToolConfig(toolChoice *openai.ToolChoice) (*genai.ToolConfig, error) {
	if toolChoice == nil {
		return nil, nil
	}
	if toolChoice.Value != nil {
		switch strings.ToLower(strings.TrimSpace(string(*toolChoice.Value))) {
		case "auto":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeAuto,
				},
			}, nil
		case "required":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeAny,
				},
			}, nil
		case "none":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeNone,
				},
			}, nil
		case "validated":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeValidated,
				},
			}, nil
		}
	}
	if toolChoice.Struct == nil {
		return nil, fmt.Errorf("tool field must be set to either 'auto', 'required', 'none', 'validated', or an object with a function name")
	}
	if strings.EqualFold(toolChoice.Struct.Type, "allowed_tools") {
		return toGeminiAllowedToolsConfig(toolChoice.Struct.AllowedTools)
	}
	if toolChoice.Struct.Function == nil {
		return nil, fmt.Errorf("tool field must be set to either 'auto', 'required', 'none', 'validated', or an object with a function name")
	}
	if toolChoice.Struct.Type != "function" {
		return nil, fmt.Errorf("unsupported tool type: %s", toolChoice.Struct.Type)
	}
	return &genai.ToolConfig{
		FunctionCallingConfig: &genai.FunctionCallingConfig{
			Mode:                 genai.FunctionCallingConfigModeAny,
			AllowedFunctionNames: []string{toolChoice.Struct.Function.Name},
		},
	}, nil
}

func toGeminiAllowedToolsConfig(raw json.RawMessage) (*genai.ToolConfig, error) {
	var spec struct {
		Mode  string `json:"mode"`
		Tools []struct {
			Type     string `json:"type"`
			Name     string `json:"name"`
			Function *struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("invalid allowed_tools tool_choice: %w", err)
	}
	names := make([]string, 0, len(spec.Tools))
	for _, t := range spec.Tools {
		name := strings.TrimSpace(t.Name)
		if t.Function != nil && strings.TrimSpace(t.Function.Name) != "" {
			name = strings.TrimSpace(t.Function.Name)
		}
		if name == "" {
			return nil, fmt.Errorf("allowed_tools entry missing function name")
		}
		names = append(names, name)
	}
	var mode genai.FunctionCallingConfigMode
	switch strings.ToLower(strings.TrimSpace(spec.Mode)) {
	case "", "auto", "validated":
		mode = genai.FunctionCallingConfigModeValidated
	case "required", "any":
		mode = genai.FunctionCallingConfigModeAny
	case "none":
		mode = genai.FunctionCallingConfigModeNone
	default:
		return nil, fmt.Errorf("unsupported allowed_tools mode: %s", spec.Mode)
	}
	return &genai.ToolConfig{
		FunctionCallingConfig: &genai.FunctionCallingConfig{
			Mode:                 mode,
			AllowedFunctionNames: names,
		},
	}, nil
}

func toGeminiToolsFromFunctions(functions []openai.LegacyFunction) ([]*genai.Tool, error) {
	geminiFunctions := make([]*genai.FunctionDeclaration, len(functions))
	for i, function := range functions {
		var description string
		if function.Description == nil {
			description = strings.TrimSpace(fmt.Sprintf("Function %s", function.Name))
		} else {
			description = *function.Description
		}
		paramsSchema, err := toGeminiJSONSchema(function.Parameters)
		if err != nil {
			return nil, err
		}
		decl := &genai.FunctionDeclaration{
			Name:        function.Name,
			Description: description,
		}
		if paramsSchema != nil {
			decl.ParametersJsonSchema = paramsSchema
		}
		geminiFunctions[i] = decl
	}
	return []*genai.Tool{{FunctionDeclarations: geminiFunctions}}, nil
}

func toGeminiToolConfigFromFunctions(functionCall *openai.LegacyFunctionChoice) (*genai.ToolConfig, error) {
	if functionCall == nil {
		return nil, nil
	}
	if functionCall.Value != nil {
		switch strings.ToLower(strings.TrimSpace(*functionCall.Value)) {
		case "auto":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeAuto,
				},
			}, nil
		case "any":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeAny,
				},
			}, nil
		case "none":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeNone,
				},
			}, nil
		case "validated":
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode: genai.FunctionCallingConfigModeValidated,
				},
			}, nil
		}
	}
	if functionCall.Function == nil {
		return nil, fmt.Errorf("function_call field must be set to either 'auto', 'any', 'none', 'validated', or an object with a function name")
	}
	return &genai.ToolConfig{
		FunctionCallingConfig: &genai.FunctionCallingConfig{
			Mode:                 genai.FunctionCallingConfigModeAny,
			AllowedFunctionNames: []string{functionCall.Function.Name},
		},
	}, nil
}

type jsonSchemaWalkState struct {
	nodes int
	depth int
}

func toGeminiJSONSchema(schema *orderedmap.Map) (map[string]any, error) {
	if schema == nil {
		return nil, nil
	}
	state := &jsonSchemaWalkState{}
	return state.convertMap(schema)
}

func (s *jsonSchemaWalkState) convertMap(m *orderedmap.Map) (map[string]any, error) {
	if m == nil {
		return nil, nil
	}
	if s.depth >= maxSchemaDepth {
		return nil, fmt.Errorf("schema nesting depth exceeds maximum of %d", maxSchemaDepth)
	}
	s.nodes++
	if s.nodes > maxSchemaNodes {
		return nil, fmt.Errorf("schema node count exceeds maximum of %d", maxSchemaNodes)
	}

	s.depth++
	defer func() { s.depth-- }()

	out := make(map[string]any, len(m.Keys()))
	for _, entry := range m.Entries() {
		converted, err := s.convertValue(entry.Value)
		if err != nil {
			return nil, err
		}
		out[entry.Key] = converted
	}
	return out, nil
}

func (s *jsonSchemaWalkState) convertValue(v any) (any, error) {
	switch val := v.(type) {
	case *orderedmap.Map:
		return s.convertMap(val)
	case map[string]any:
		if s.depth >= maxSchemaDepth {
			return nil, fmt.Errorf("schema nesting depth exceeds maximum of %d", maxSchemaDepth)
		}
		s.nodes++
		if s.nodes > maxSchemaNodes {
			return nil, fmt.Errorf("schema node count exceeds maximum of %d", maxSchemaNodes)
		}
		s.depth++
		defer func() { s.depth-- }()
		out := make(map[string]any, len(val))
		for k, elem := range val {
			converted, err := s.convertValue(elem)
			if err != nil {
				return nil, err
			}
			out[k] = converted
		}
		return out, nil
	case []any:
		if s.depth >= maxSchemaDepth {
			return nil, fmt.Errorf("schema nesting depth exceeds maximum of %d", maxSchemaDepth)
		}
		s.depth++
		defer func() { s.depth-- }()
		out := make([]any, len(val))
		for i, elem := range val {
			converted, err := s.convertValue(elem)
			if err != nil {
				return nil, err
			}
			out[i] = converted
		}
		return out, nil
	default:
		return val, nil
	}
}

func formatExecutableCode(exec *genai.ExecutableCode) string {
	if exec == nil {
		return ""
	}
	lang := strings.ToLower(strings.TrimSpace(string(exec.Language)))
	if lang == "" || lang == "language_unspecified" {
		lang = ""
	}
	return fmt.Sprintf("```%s\n%s\n```", lang, exec.Code)
}

func formatCodeExecutionResult(res *genai.CodeExecutionResult) string {
	if res == nil {
		return ""
	}
	outcome := strings.TrimSpace(string(res.Outcome))
	output := res.Output
	if output == "" {
		if outcome != "" {
			return fmt.Sprintf("[Code execution: %s]", outcome)
		}
		return ""
	}
	if outcome != "" && outcome != string(genai.OutcomeOK) && outcome != string(genai.OutcomeUnspecified) {
		return fmt.Sprintf("```output (%s)\n%s\n```", outcome, output)
	}
	return fmt.Sprintf("```output\n%s\n```", output)
}

func inlineDataToDataURI(blob *genai.Blob) string {
	if blob == nil || len(blob.Data) == 0 {
		return ""
	}
	mimeType := strings.TrimSpace(blob.MIMEType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(blob.Data))
}

func hasNonNilParts(parts []*genai.Part) bool {
	for _, p := range parts {
		if p != nil {
			return true
		}
	}
	return false
}

func toOpenAiUsage(meta *genai.GenerateContentResponseUsageMetadata) openai.Usage {
	if meta == nil {
		return openai.Usage{}
	}
	usage := openai.Usage{
		PromptTokens:     meta.PromptTokenCount,
		CompletionTokens: meta.CandidatesTokenCount,
		TotalTokens:      meta.TotalTokenCount,
	}
	if meta.CachedContentTokenCount > 0 {
		usage.PromptTokensDetails = &openai.PromptTokensDetails{
			CachedTokens: meta.CachedContentTokenCount,
		}
	}
	if meta.ThoughtsTokenCount > 0 {
		usage.CompletionTokensDetails = &openai.CompletionTokensDetails{
			ReasoningTokens: meta.ThoughtsTokenCount,
		}
	}
	return usage
}

func toOpenAiResponse(geminiResponse *genai.GenerateContentResponse) (*openai.ChatCompletionResponse, error) {
	if geminiResponse == nil {
		return nil, fmt.Errorf("nil Gemini response")
	}
	if len(geminiResponse.Candidates) == 0 &&
		geminiResponse.PromptFeedback != nil &&
		geminiResponse.PromptFeedback.BlockReason != "" &&
		geminiResponse.PromptFeedback.BlockReason != genai.BlockedReasonUnspecified {
		empty := ""
		return &openai.ChatCompletionResponse{
			Choices: []openai.Choice{
				{
					Index: 0,
					Message: openai.Message{
						Role:    "assistant",
						Content: &openai.MessageContent{String: &empty},
					},
					FinishReason: "content_filter",
				},
			},
			Usage: toOpenAiUsage(geminiResponse.UsageMetadata),
		}, nil
	}
	choices := make([]openai.Choice, len(geminiResponse.Candidates))
	for i, candidate := range geminiResponse.Candidates {
		if candidate == nil {
			return nil, fmt.Errorf("candidate %d does not have content", i)
		}
		hasFinish := candidate.FinishReason != "" && candidate.FinishReason != genai.FinishReasonUnspecified
		if candidate.Content == nil || !hasNonNilParts(candidate.Content.Parts) {
			if hasFinish {
				empty := ""
				choices[i] = openai.Choice{
					Index: candidate.Index,
					Message: openai.Message{
						Role:    "assistant",
						Content: &openai.MessageContent{String: &empty},
					},
					FinishReason: toOpenAiFinishReason(candidate.FinishReason),
				}
				continue
			}
			return nil, fmt.Errorf("candidate %d does not have content", i)
		}
		message, err := toOpenAiMessage(candidate.Content, candidate.Index)
		if err != nil {
			return nil, err
		}
		finishReason := toOpenAiFinishReason(candidate.FinishReason)
		if len(message.ToolCalls) > 0 && finishReason == "stop" {
			finishReason = "tool_calls"
		}
		choices[i] = openai.Choice{
			Index:        candidate.Index,
			Message:      *message,
			FinishReason: finishReason,
		}
	}
	return &openai.ChatCompletionResponse{
		Choices: choices,
		Usage:   toOpenAiUsage(geminiResponse.UsageMetadata),
	}, nil
}

func toOpenAiMessage(content *genai.Content, index int32) (*openai.Message, error) {
	message := &openai.Message{
		Role: "assistant",
	}
	parts := make([]openai.Part, 0, len(content.Parts))
	var thinking strings.Builder
	toolCalls := make([]openai.ToolCall, 0, len(content.Parts))
	for partIndex, part := range content.Parts {
		if part == nil {
			continue
		}
		encodedSig := encodeThoughtSignature(part.ThoughtSignature)
		switch {
		case part.Thought:
			if encodedSig != "" {
				tp := openai.Part{
					Type:             "thought",
					ThoughtSignature: encodedSig,
				}
				if part.Text != "" {
					t := part.Text
					tp.Text = &t
				}
				parts = append(parts, tp)
			} else if part.Text != "" {
				thinking.WriteString(part.Text)
			}
		case part.Text != "":
			text := part.Text
			parts = append(parts, openai.Part{
				Type: "text",
				Text: &text,
				Content: openai.Content{
					TextContent: &openai.TextContent{
						Text: text,
					},
				},
				ThoughtSignature: encodedSig,
			})
		case part.FunctionCall != nil:
			jsonString, err := utils.MapToJson(part.FunctionCall.Args)
			if err != nil {
				return nil, err
			}
			id := strings.TrimSpace(part.FunctionCall.ID)
			if id == "" {
				id = fmt.Sprintf("call_%s_%d_%d", part.FunctionCall.Name, index, partIndex)
			}
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   id,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      part.FunctionCall.Name,
					Arguments: jsonString,
				},
				ThoughtSignature: encodedSig,
			})
		case part.ExecutableCode != nil:
			formatted := formatExecutableCode(part.ExecutableCode)
			if formatted != "" || encodedSig != "" {
				tp := openai.Part{
					Type:             "text",
					ThoughtSignature: encodedSig,
				}
				if formatted != "" {
					t := formatted
					tp.Text = &t
					tp.Content = openai.Content{TextContent: &openai.TextContent{Text: t}}
				}
				parts = append(parts, tp)
			}
		case part.CodeExecutionResult != nil:
			formatted := formatCodeExecutionResult(part.CodeExecutionResult)
			if formatted != "" || encodedSig != "" {
				tp := openai.Part{
					Type:             "text",
					ThoughtSignature: encodedSig,
				}
				if formatted != "" {
					t := formatted
					tp.Text = &t
					tp.Content = openai.Content{TextContent: &openai.TextContent{Text: t}}
				}
				parts = append(parts, tp)
			}
		case part.InlineData != nil && len(part.InlineData.Data) > 0:
			dataURI := inlineDataToDataURI(part.InlineData)
			parts = append(parts, openai.Part{
				Type: "image_url",
				ImageURL: &openai.ImageURL{
					URL: dataURI,
				},
				Content: openai.Content{
					ImageContent: &openai.ImageContent{
						Url: dataURI,
					},
				},
				ThoughtSignature: encodedSig,
			})
		case encodedSig != "":
			parts = append(parts, openai.Part{
				Type:             "text",
				ThoughtSignature: encodedSig,
			})
		default:
			return nil, fmt.Errorf("unsupported part type: %T", part)
		}
	}
	if thinking.Len() > 0 {
		thinkingStr := thinking.String()
		message.ReasoningContent = &thinkingStr
	}
	if len(parts) > 0 {
		if len(parts) == 1 && parts[0].Type == "text" && parts[0].HasText() && parts[0].ThoughtSignature == "" {
			text := parts[0].GetText()
			message.Content = &openai.MessageContent{
				String: &text,
			}
		} else {
			message.Content = &openai.MessageContent{
				Parts: parts,
			}
		}
	}
	if len(toolCalls) > 0 {
		message.ToolCalls = toolCalls
	}
	if message.Content == nil && len(message.ToolCalls) == 0 && message.ReasoningContent == nil {
		return nil, fmt.Errorf("message must have content or tool calls")
	}
	return message, nil
}

func toOpenAiFinishReason(finishReason genai.FinishReason) string {
	switch finishReason {
	case genai.FinishReasonStop:
		return "stop"
	case genai.FinishReasonMaxTokens:
		return "length"
	case genai.FinishReasonRecitation, genai.FinishReasonImageRecitation:
		return "recitation"
	default:
		return "content_filter"
	}
}
