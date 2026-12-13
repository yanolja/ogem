package claude

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	json "github.com/goccy/go-json"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/utils/orderedmap"
)

// A unique identifier for the Claude provider
const (
	REGION                        = "claude"
	pingModel                     = "claude-haiku-5-5"
	minThinkingBudget             = int64(1024)
	defaultThinkingBudget         = int64(4096)
	defaultOutputHeadroom         = int64(4096)
	defaultAnthropicBaseURL       = "https://api.anthropic.com"
	defaultAnthropicVersion       = "2023-06-01"
	defaultVertexAnthropicVersion = "vertex-2023-10-16"
)

var (
	_ provider.AiEndpoint                 = (*Endpoint)(nil)
	_ provider.AnthropicTokenCounter      = (*Endpoint)(nil)
	_ provider.AnthropicBatchEndpoint     = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable     = (*Endpoint)(nil)
	_ provider.RawAnthropicStreamEndpoint = (*Endpoint)(nil)

	headerValueSanitizer           = strings.NewReplacer("\r", "", "\n", "")
	defaultVertexAnthropicVerRaw   = json.RawMessage(`"` + defaultVertexAnthropicVersion + `"`)
	sseDataPrefixSpace             = []byte("data: ")
	sseDataPrefix                  = []byte("data:")
	anthropicSSEPingEvent          = []byte("ping")
	anthropicSSEMessageStopType    = "message_stop"
	anthropicSSEMessageDeltaType   = "message_delta"
	anthropicSSEMessageStartType   = "message_start"
	anthropicSSEContentStartType   = "content_block_start"
	anthropicSSEContentDeltaType   = "content_block_delta"
	anthropicSSEErrorType          = "error"
	anthropicMaxSchemaConvertDepth = 32
)

// MessageClient abstracts anthropic-sdk-go's Messages service for testing and custom transports.
type MessageClient interface {
	New(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) (*anthropic.Message, error)
	NewStreaming(ctx context.Context, params anthropic.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[anthropic.MessageStreamEventUnion]
}

type anthropicClient = MessageClient

type Endpoint struct {
	client          anthropicClient
	streamClient    anthropicClient
	syncSDK         *anthropic.Client
	streamSDK       *anthropic.Client
	apiKey          string
	baseURL         string
	httpClient      *http.Client
	streamHTTP      *http.Client
	imageDownloader *image.Downloader

	directSyncHTTP      *http.Client
	directStreamHTTP    *http.Client
	parsedMessagesURL   *url.URL
	parsedVertexBaseURL *url.URL
	vertexURLCache      sync.Map // vertexURLCacheKey -> *url.URL
	vertexModelPrefix   string
	apiKeyHeader        []string
	staticSyncHeaders   http.Header
	staticStreamHeaders http.Header

	vertexMode   bool
	vertexCreds  *google.Credentials
	projectID    string
	region       string
	providerName string
}

func newDirectAnthropicSDKClient(apiKey, baseURL string, hc *http.Client) anthropic.Client {
	opts := []option.RequestOption{
		option.WithAPIKey(apiKey),
		option.WithHTTPClient(hc),
		option.WithMaxRetries(0),
	}
	if base := strings.TrimRight(strings.TrimSpace(baseURL), "/"); base != "" && base != defaultAnthropicBaseURL {
		opts = append(opts, option.WithBaseURL(base))
	}
	return anthropic.NewClient(opts...)
}

func newVertexAnthropicSDKClient(projectID, region string, hc *http.Client, creds *google.Credentials) anthropic.Client {
	normRegion := provider.NormalizeVertexRegion(region)
	authedClient := provider.WrapHTTPClientWithGoogleCredentials(hc, creds)
	return anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithMaxRetries(0),
		option.WithBaseURL(provider.VertexAIBaseURL(normRegion)+"/"),
		option.WithHTTPClient(authedClient),
		option.WithMiddleware(vertexAnthropicMiddleware(normRegion, projectID)),
	)
}

func vertexAnthropicMiddleware(region, projectID string) option.Middleware {
	return func(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/v1/user_profiles") {
			return nil, errors.New("vertex: Vertex AI does not serve the User Profiles API; manage user profiles with a first-party client")
		}

		if r.Body != nil {
			buf := provider.AcquireBuffer()
			_, readErr := buf.ReadFrom(r.Body)
			_ = r.Body.Close()
			if readErr != nil {
				provider.ReleaseBuffer(buf)
				return nil, readErr
			}
			body := make([]byte, buf.Len())
			copy(body, buf.Bytes())
			provider.ReleaseBuffer(buf)

			var payload map[string]json.RawMessage
			if json.Unmarshal(body, &payload) == nil && payload != nil {
				modified := false
				if _, exists := payload["anthropic_version"]; !exists {
					payload["anthropic_version"] = defaultVertexAnthropicVerRaw
					modified = true
				}

				if r.URL.Path == "/v1/messages" && r.Method == http.MethodPost {
					if projectID == "" {
						return nil, fmt.Errorf("no projectId was given and it could not be resolved from credentials")
					}
					var model string
					if rawModel, ok := payload["model"]; ok {
						_ = json.Unmarshal(rawModel, &model)
						delete(payload, "model")
						modified = true
					}
					var stream bool
					if rawStream, ok := payload["stream"]; ok {
						_ = json.Unmarshal(rawStream, &stream)
					}
					specifier := "rawPredict"
					if stream {
						specifier = "streamRawPredict"
					}
					r.URL.Path = fmt.Sprintf("/v1/projects/%s/locations/%s/publishers/anthropic/models/%s:%s", projectID, region, model, specifier)
				} else if r.URL.Path == "/v1/messages/count_tokens" && r.Method == http.MethodPost {
					if projectID == "" {
						return nil, fmt.Errorf("no projectId was given and it could not be resolved from credentials")
					}
					r.URL.Path = fmt.Sprintf("/v1/projects/%s/locations/%s/publishers/anthropic/models/count-tokens:rawPredict", projectID, region)
				}

				if modified {
					encoded, err := json.Marshal(payload)
					if err != nil {
						return nil, err
					}
					body = encoded
				}
			}

			reader := bytes.NewReader(body)
			r.Body = io.NopCloser(reader)
			r.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
			r.ContentLength = int64(len(body))
		}

		return next(r)
	}
}

func NewEndpoint(apiKey string) (*Endpoint, error) {
	httpClient := provider.NewHTTPClient()
	streamHTTP := provider.NewStreamHTTPClient()
	syncClient := newDirectAnthropicSDKClient(apiKey, defaultAnthropicBaseURL, httpClient)
	streamClient := newDirectAnthropicSDKClient(apiKey, defaultAnthropicBaseURL, streamHTTP)
	parsedMessagesURL, _ := url.Parse(defaultAnthropicBaseURL + "/v1/messages")
	var apiKeyHeader []string
	if apiKey != "" {
		apiKeyHeader = []string{apiKey}
	}
	staticSyncHeaders, staticStreamHeaders := buildStaticClaudeHeaders(false, apiKeyHeader)
	return &Endpoint{
		client:              &syncClient.Messages,
		streamClient:        &streamClient.Messages,
		syncSDK:             &syncClient,
		streamSDK:           &streamClient,
		apiKey:              apiKey,
		baseURL:             defaultAnthropicBaseURL,
		httpClient:          httpClient,
		streamHTTP:          streamHTTP,
		directSyncHTTP:      httpClient,
		directStreamHTTP:    streamHTTP,
		parsedMessagesURL:   parsedMessagesURL,
		apiKeyHeader:        apiKeyHeader,
		staticSyncHeaders:   staticSyncHeaders,
		staticStreamHeaders: staticStreamHeaders,
	}, nil
}

// NewVertexEndpoint constructs a Claude endpoint backed by Google Vertex AI
// (Anthropic-on-Vertex) using shared Application Default Credentials.
func NewVertexEndpoint(projectID string, region string) (*Endpoint, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, fmt.Errorf("vertex project ID is required")
	}
	if strings.TrimSpace(region) == "" {
		return nil, fmt.Errorf("vertex region is required")
	}
	creds, err := provider.SharedGoogleCredentials(context.Background())
	if err != nil {
		return nil, err
	}
	return NewVertexEndpointWithCredentials(projectID, region, creds)
}

// NewVertexEndpointWithCredentials constructs a Claude endpoint backed by Google Vertex AI
// using the supplied *google.Credentials, sharing the process-wide HTTP transport pool and
// disabling SDK-internal retries so Ogem's router controls failover.
func NewVertexEndpointWithCredentials(projectID string, region string, creds *google.Credentials) (*Endpoint, error) {
	trimmedProject := strings.TrimSpace(projectID)
	if trimmedProject == "" {
		return nil, fmt.Errorf("vertex project ID is required")
	}
	normRegion := provider.NormalizeVertexRegion(region)
	if normRegion == "" {
		return nil, fmt.Errorf("vertex region is required")
	}
	if creds == nil || creds.TokenSource == nil {
		return nil, fmt.Errorf("vertex google credentials are required")
	}
	httpClient := provider.WrapHTTPClientWithGoogleCredentials(provider.NewHTTPClient(), creds)
	streamHTTP := provider.WrapHTTPClientWithGoogleCredentials(provider.NewStreamHTTPClient(), creds)
	syncClient := newVertexAnthropicSDKClient(trimmedProject, normRegion, httpClient, creds)
	streamClient := newVertexAnthropicSDKClient(trimmedProject, normRegion, streamHTTP, creds)
	parsedVertexBaseURL, _ := url.Parse(provider.VertexAIBaseURL(normRegion))
	staticSyncHeaders, staticStreamHeaders := buildStaticClaudeHeaders(true, nil)
	return &Endpoint{
		client:              &syncClient.Messages,
		streamClient:        &streamClient.Messages,
		syncSDK:             &syncClient,
		streamSDK:           &streamClient,
		httpClient:          httpClient,
		streamHTTP:          streamHTTP,
		directSyncHTTP:      httpClient,
		directStreamHTTP:    streamHTTP,
		parsedVertexBaseURL: parsedVertexBaseURL,
		vertexModelPrefix:   "/v1/projects/" + trimmedProject + "/locations/" + normRegion + "/publishers/anthropic/models/",
		staticSyncHeaders:   staticSyncHeaders,
		staticStreamHeaders: staticStreamHeaders,
		vertexMode:          true,
		vertexCreds:         creds,
		projectID:           trimmedProject,
		region:              normRegion,
		providerName:        "vertex",
	}, nil
}

// NewVertexEndpointWithClient constructs a Vertex AI Claude endpoint backed by
// caller-supplied MessageClient and HTTP client instances (intended for tests
// and compatibility shims).
func NewVertexEndpointWithClient(region string, client, streamClient MessageClient, httpClient, streamHTTP *http.Client) *Endpoint {
	return &Endpoint{
		client:       client,
		streamClient: streamClient,
		httpClient:   httpClient,
		streamHTTP:   streamHTTP,
		vertexMode:   true,
		region:       provider.NormalizeVertexRegion(region),
		providerName: "vertex",
	}
}

func (ep *Endpoint) displayName() string {
	if ep != nil && ep.vertexMode {
		return "vClaude"
	}
	return "Claude"
}

func (ep *Endpoint) SetImageDownloader(downloader *image.Downloader) {
	ep.imageDownloader = downloader
}

// SetHTTPClients replaces the endpoint's standard and/or streaming HTTP clients
// and rebuilds the corresponding Anthropic SDK clients to route through them.
// Nil arguments are ignored so callers can replace either or both clients safely.
func (ep *Endpoint) SetHTTPClients(client, streamClient *http.Client) {
	if ep == nil {
		return
	}
	buildClient := func(hc *http.Client) (*anthropic.Client, *http.Client) {
		if ep.vertexMode {
			if strings.TrimSpace(ep.projectID) == "" || strings.TrimSpace(ep.region) == "" {
				return nil, nil
			}
			creds := ep.vertexCreds
			if creds == nil {
				var err error
				creds, err = provider.SharedGoogleCredentials(context.Background())
				if err != nil {
					return nil, nil
				}
				ep.vertexCreds = creds
			}
			normRegion := provider.NormalizeVertexRegion(ep.region)
			if ep.parsedVertexBaseURL == nil {
				ep.parsedVertexBaseURL, _ = url.Parse(provider.VertexAIBaseURL(normRegion))
			}
			if ep.vertexModelPrefix == "" {
				ep.vertexModelPrefix = "/v1/projects/" + strings.TrimSpace(ep.projectID) + "/locations/" + normRegion + "/publishers/anthropic/models/"
			}
			if ep.staticSyncHeaders == nil || ep.staticStreamHeaders == nil {
				ep.staticSyncHeaders, ep.staticStreamHeaders = buildStaticClaudeHeaders(true, nil)
			}
			authed := provider.WrapHTTPClientWithGoogleCredentials(hc, creds)
			c := newVertexAnthropicSDKClient(ep.projectID, ep.region, authed, creds)
			return &c, authed
		}
		base := strings.TrimRight(strings.TrimSpace(ep.baseURL), "/")
		ep.parsedMessagesURL, _ = url.Parse(ep.effectiveBaseURL() + "/v1/messages")
		if ep.apiKey != "" {
			ep.apiKeyHeader = []string{ep.apiKey}
		} else {
			ep.apiKeyHeader = nil
		}
		ep.staticSyncHeaders, ep.staticStreamHeaders = buildStaticClaudeHeaders(false, ep.apiKeyHeader)
		opts := []option.RequestOption{
			option.WithAPIKey(ep.apiKey),
			option.WithHTTPClient(hc),
			option.WithMaxRetries(0),
		}
		if base != "" {
			opts = append(opts, option.WithBaseURL(base))
		}
		c := anthropic.NewClient(opts...)
		return &c, hc
	}
	if client != nil && ep.httpClient != client {
		provider.CloseIdleConnectionsIfDedicated(ep.httpClient)
		ep.httpClient = client
		if rebuilt, directHC := buildClient(client); rebuilt != nil {
			ep.syncSDK = rebuilt
			ep.client = &rebuilt.Messages
			ep.directSyncHTTP = directHC
		}
	}
	if streamClient != nil && ep.streamHTTP != streamClient {
		provider.CloseIdleConnectionsIfDedicated(ep.streamHTTP)
		ep.streamHTTP = streamClient
		if rebuilt, directHC := buildClient(streamClient); rebuilt != nil {
			ep.streamSDK = rebuilt
			ep.streamClient = &rebuilt.Messages
			ep.directStreamHTTP = directHC
		}
	}
}

func (ep *Endpoint) withImageBudget(ctx context.Context) context.Context {
	if ep.imageDownloader != nil && image.BudgetFromContext(ctx) == nil {
		return image.WithBudget(ctx, ep.imageDownloader.NewRequestBudget())
	}
	return ctx
}

func toAnthropicRole(role string) (anthropic.MessageParamRole, error) {
	switch strings.ToLower(role) {
	case "user", "tool", "function":
		return anthropic.MessageParamRoleUser, nil
	case "assistant":
		return anthropic.MessageParamRoleAssistant, nil
	default:
		return "", fmt.Errorf("unsupported message role for Claude: %s", role)
	}
}

func toAnthropicCacheControl(cc *openai.CacheControl) (anthropic.CacheControlEphemeralParam, bool) {
	if cc == nil || !strings.EqualFold(strings.TrimSpace(cc.Type), "ephemeral") {
		return anthropic.CacheControlEphemeralParam{}, false
	}
	param := anthropic.NewCacheControlEphemeralParam()
	if cc.TTL != nil {
		switch strings.ToLower(strings.TrimSpace(*cc.TTL)) {
		case "5m":
			param.TTL = anthropic.CacheControlEphemeralTTLTTL5m
		case "1h":
			param.TTL = anthropic.CacheControlEphemeralTTLTTL1h
		}
	}
	return param, true
}

func decodeInlineDataImage(ctx context.Context, dataURL string) (*image.ImageData, error) {
	budget := image.BudgetFromContext(ctx)
	if budget != nil {
		if remImages, _ := budget.Remaining(); remImages <= 0 {
			return nil, fmt.Errorf("%w: image count limit exceeded", image.ErrImageBudgetExceeded)
		}
	}

	parts := strings.SplitN(dataURL, ",", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid data URL format")
	}

	header := parts[0]
	payload := parts[1]

	rawMime := strings.TrimPrefix(header, "data:")
	isBase64 := false
	if semiIdx := strings.Index(rawMime, ";"); semiIdx >= 0 {
		paramsPart := strings.ToLower(rawMime[semiIdx+1:])
		isBase64 = strings.Contains(paramsPart, "base64")
		rawMime = rawMime[:semiIdx]
	}

	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(rawMime))
	if err != nil {
		return nil, fmt.Errorf("invalid image format: %s", rawMime)
	}
	mediaType = strings.ToLower(mediaType)
	if !image.IsImageMimeType(mediaType) {
		return nil, fmt.Errorf("invalid image format: %s", mediaType)
	}

	maxBytes := image.DefaultMaxImageBytes
	var decoded []byte
	if isBase64 {
		if int64(base64.StdEncoding.DecodedLen(len(payload))) > maxBytes+3 {
			return nil, fmt.Errorf("%w: limit is %d bytes", image.ErrImageTooLarge, maxBytes)
		}
		decoded, err = base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to decode base64 image data: %w", err)
		}
	} else {
		if int64(len(payload)) > maxBytes {
			return nil, fmt.Errorf("%w: limit is %d bytes", image.ErrImageTooLarge, maxBytes)
		}
		decoded = []byte(payload)
	}

	if int64(len(decoded)) > maxBytes {
		return nil, fmt.Errorf("%w: limit is %d bytes", image.ErrImageTooLarge, maxBytes)
	}
	if budget != nil {
		if err := budget.Consume(int64(len(decoded))); err != nil {
			return nil, err
		}
	}

	return &image.ImageData{
		Data:     decoded,
		MimeType: mediaType,
		Size:     int64(len(decoded)),
	}, nil
}

func (ep *Endpoint) processImageURL(ctx context.Context, imageURL *openai.ImageURL, cacheControl *openai.CacheControl) (anthropic.ContentBlockParamUnion, error) {
	if imageURL == nil || strings.TrimSpace(imageURL.URL) == "" {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("image url is required")
	}

	rawURL := strings.TrimSpace(imageURL.URL)
	var (
		imageData *image.ImageData
		err       error
	)
	if ep.imageDownloader != nil {
		imageData, err = ep.imageDownloader.Download(ctx, rawURL)
		if err != nil {
			return anthropic.ContentBlockParamUnion{}, fmt.Errorf("failed to process image: %w", err)
		}
	} else if strings.HasPrefix(strings.ToLower(rawURL), "data:") {
		imageData, err = decodeInlineDataImage(ctx, rawURL)
		if err != nil {
			return anthropic.ContentBlockParamUnion{}, fmt.Errorf("failed to process image: %w", err)
		}
	} else {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("image downloader is not configured")
	}

	if !image.IsImageMimeType(imageData.MimeType) {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("invalid image format: %s", imageData.MimeType)
	}

	base64Data := base64.StdEncoding.EncodeToString(imageData.Data)
	block := anthropic.NewImageBlockBase64(imageData.MimeType, base64Data)
	if ccParam, ok := toAnthropicCacheControl(cacheControl); ok && block.OfImage != nil {
		block.OfImage.CacheControl = ccParam
	}
	return block, nil
}

func toAnthropicDocumentBlock(doc *openai.DocumentPart, cacheControl *openai.CacheControl) (anthropic.DocumentBlockParam, error) {
	if doc == nil {
		return anthropic.DocumentBlockParam{}, fmt.Errorf("document part is required")
	}

	sourceType := strings.ToLower(strings.TrimSpace(doc.SourceType))
	if sourceType == "" {
		switch {
		case strings.TrimSpace(doc.Data) != "":
			sourceType = "base64"
		case strings.TrimSpace(doc.URL) != "":
			sourceType = "url"
		case strings.TrimSpace(doc.Text) != "":
			sourceType = "text"
		case strings.TrimSpace(doc.FileID) != "":
			sourceType = "file"
		}
	}

	var block anthropic.DocumentBlockParam
	switch sourceType {
	case "base64":
		if strings.TrimSpace(doc.Data) == "" {
			return anthropic.DocumentBlockParam{}, fmt.Errorf("base64 document requires data")
		}
		block.Source = anthropic.DocumentBlockParamSourceUnion{
			OfBase64: &anthropic.Base64PDFSourceParam{
				Data: doc.Data,
			},
		}
	case "url":
		if strings.TrimSpace(doc.URL) == "" {
			return anthropic.DocumentBlockParam{}, fmt.Errorf("url document requires url")
		}
		block.Source = anthropic.DocumentBlockParamSourceUnion{
			OfURL: &anthropic.URLPDFSourceParam{
				URL: doc.URL,
			},
		}
	case "text":
		if doc.Text == "" {
			return anthropic.DocumentBlockParam{}, fmt.Errorf("text document requires text")
		}
		block.Source = anthropic.DocumentBlockParamSourceUnion{
			OfText: &anthropic.PlainTextSourceParam{
				Data: doc.Text,
			},
		}
	case "file":
		if strings.TrimSpace(doc.FileID) == "" {
			return anthropic.DocumentBlockParam{}, fmt.Errorf("file document requires file_id")
		}
		block.Source = anthropic.DocumentBlockParamSourceUnion{
			OfFile: &anthropic.FileDocumentSourceParam{
				FileID: doc.FileID,
			},
		}
	default:
		return anthropic.DocumentBlockParam{}, fmt.Errorf("unsupported document source type: %s", doc.SourceType)
	}

	if doc.Title != "" {
		block.Title = anthropic.String(doc.Title)
	}
	if doc.Context != "" {
		block.Context = anthropic.String(doc.Context)
	}
	if doc.CitationsEnabled != nil {
		block.Citations = anthropic.CitationsConfigParam{
			Enabled: anthropic.Bool(*doc.CitationsEnabled),
		}
	}
	if ccParam, ok := toAnthropicCacheControl(cacheControl); ok {
		block.CacheControl = ccParam
	}
	return block, nil
}

func (ep *Endpoint) buildToolResultBlock(ctx context.Context, toolUseID string, message openai.Message) (anthropic.ContentBlockParamUnion, error) {
	tr := &anthropic.ToolResultBlockParam{
		ToolUseID: toolUseID,
	}
	if message.IsError != nil {
		tr.IsError = anthropic.Bool(*message.IsError)
	}
	if ccParam, ok := toAnthropicCacheControl(message.CacheControl); ok {
		tr.CacheControl = ccParam
	}

	if message.Content.String != nil {
		tr.Content = []anthropic.ToolResultBlockParamContentUnion{
			{OfText: &anthropic.TextBlockParam{Text: *message.Content.String}},
		}
		return anthropic.ContentBlockParamUnion{OfToolResult: tr}, nil
	}

	content := make([]anthropic.ToolResultBlockParamContentUnion, 0, len(message.Content.Parts))
	for _, part := range message.Content.Parts {
		switch {
		case part.HasText():
			tb := &anthropic.TextBlockParam{Text: part.GetText()}
			if ccParam, ok := toAnthropicCacheControl(part.CacheControl); ok {
				tb.CacheControl = ccParam
			}
			content = append(content, anthropic.ToolResultBlockParamContentUnion{OfText: tb})
		case part.GetImageURL() != nil:
			imgBlock, err := ep.processImageURL(ctx, part.GetImageURL(), part.CacheControl)
			if err != nil {
				return anthropic.ContentBlockParamUnion{}, err
			}
			content = append(content, anthropic.ToolResultBlockParamContentUnion{OfImage: imgBlock.OfImage})
		case part.Document != nil:
			docBlock, err := toAnthropicDocumentBlock(part.Document, part.CacheControl)
			if err != nil {
				return anthropic.ContentBlockParamUnion{}, err
			}
			content = append(content, anthropic.ToolResultBlockParamContentUnion{OfDocument: &docBlock})
		default:
			return anthropic.ContentBlockParamUnion{}, fmt.Errorf("unsupported tool_result content part type: %s", part.Type)
		}
	}
	tr.Content = content
	return anthropic.ContentBlockParamUnion{OfToolResult: tr}, nil
}

func parseToolArguments(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}, nil
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, fmt.Errorf("failed to parse JSON: %w", err)
	}
	return result, nil
}

func (ep *Endpoint) toClaudeMessageBlocks(ctx context.Context, message openai.Message, toolMap map[string]string) ([]anthropic.ContentBlockParamUnion, error) {
	if message.Role == "tool" {
		if message.Content == nil || (message.Content.String == nil && len(message.Content.Parts) == 0) {
			return nil, fmt.Errorf("tool message must contain a string content or content parts")
		}
		if message.ToolCallId == nil {
			return nil, fmt.Errorf("tool message must contain the corresponding tool call ID")
		}
		block, err := ep.buildToolResultBlock(ctx, *message.ToolCallId, message)
		if err != nil {
			return nil, err
		}
		return []anthropic.ContentBlockParamUnion{block}, nil
	}
	if message.Role == "function" {
		if message.Content == nil || (message.Content.String == nil && len(message.Content.Parts) == 0) {
			return nil, fmt.Errorf("function message must contain a string content or content parts")
		}
		if message.Name == nil {
			return nil, fmt.Errorf("function message must contain the corresponding function name")
		}
		toolId, exists := toolMap[*message.Name]
		if !exists {
			return nil, fmt.Errorf("function message must contain the corresponding function name")
		}
		block, err := ep.buildToolResultBlock(ctx, toolId, message)
		if err != nil {
			return nil, err
		}
		return []anthropic.ContentBlockParamUnion{block}, nil
	}

	if len(message.ThinkingBlocks) == 0 && len(message.ToolCalls) == 0 && message.FunctionCall == nil &&
		message.Content != nil && message.Content.String != nil {
		tb := anthropic.NewTextBlock(*message.Content.String)
		if ccParam, ok := toAnthropicCacheControl(message.CacheControl); ok && tb.OfText != nil {
			tb.OfText.CacheControl = ccParam
		}
		return []anthropic.ContentBlockParamUnion{tb}, nil
	}

	var blocks []anthropic.ContentBlockParamUnion

	// Emit extended thinking & redacted thinking blocks FIRST in assistant turns.
	for _, tb := range message.ThinkingBlocks {
		switch strings.ToLower(strings.TrimSpace(tb.Type)) {
		case "redacted_thinking":
			if tb.Data != "" {
				blocks = append(blocks, anthropic.NewRedactedThinkingBlock(tb.Data))
			}
		case "thinking", "":
			if tb.Thinking != "" || tb.Signature != "" {
				blocks = append(blocks, anthropic.NewThinkingBlock(tb.Signature, tb.Thinking))
			}
		}
	}

	if message.Content != nil {
		if message.Content.String != nil {
			if *message.Content.String != "" || (len(message.ToolCalls) == 0 && message.FunctionCall == nil && len(blocks) == 0) {
				tb := anthropic.NewTextBlock(*message.Content.String)
				if ccParam, ok := toAnthropicCacheControl(message.CacheControl); ok && tb.OfText != nil {
					tb.OfText.CacheControl = ccParam
				}
				blocks = append(blocks, tb)
			}
		} else if len(message.Content.Parts) > 0 {
			for _, part := range message.Content.Parts {
				if part.HasText() {
					tb := anthropic.NewTextBlock(part.GetText())
					if ccParam, ok := toAnthropicCacheControl(part.CacheControl); ok && tb.OfText != nil {
						tb.OfText.CacheControl = ccParam
					}
					blocks = append(blocks, tb)
				} else if imgURL := part.GetImageURL(); imgURL != nil {
					imgBlock, err := ep.processImageURL(ctx, imgURL, part.CacheControl)
					if err != nil {
						return nil, err
					}
					blocks = append(blocks, imgBlock)
				} else if part.Document != nil {
					docBlock, err := toAnthropicDocumentBlock(part.Document, part.CacheControl)
					if err != nil {
						return nil, err
					}
					blocks = append(blocks, anthropic.ContentBlockParamUnion{OfDocument: &docBlock})
				} else {
					return nil, fmt.Errorf("unsupported content part type: %s", part.Type)
				}
			}
		}
	}

	if len(message.ToolCalls) > 0 {
		for _, toolCall := range message.ToolCalls {
			if toolCall.Type != "" && toolCall.Type != "function" {
				return nil, fmt.Errorf("unsupported tool call type: %s", toolCall.Type)
			}
			if toolCall.Function == nil {
				return nil, fmt.Errorf("tool call %s missing function definition", toolCall.Id)
			}
			arguments, err := parseToolArguments(toolCall.Function.Arguments)
			if err != nil {
				return nil, fmt.Errorf("failed to parse tool call arguments: %w", err)
			}
			blocks = append(blocks, anthropic.NewToolUseBlock(toolCall.Id, arguments, toolCall.Function.Name))
		}
	}

	if message.FunctionCall != nil {
		arguments, err := parseToolArguments(message.FunctionCall.Arguments)
		if err != nil {
			return nil, fmt.Errorf("failed to parse function call arguments: %w", err)
		}
		toolID, exists := toolMap[message.FunctionCall.Name]
		if !exists {
			return nil, fmt.Errorf("function message must contain the corresponding function name")
		}
		blocks = append(blocks, anthropic.NewToolUseBlock(toolID, arguments, message.FunctionCall.Name))
	}

	if len(blocks) == 0 && message.Refusal != nil {
		blocks = append(blocks, anthropic.NewTextBlock(*message.Refusal))
	}

	if len(blocks) == 0 {
		return nil, fmt.Errorf("message must contain content, tool_calls, function_call, or refusal")
	}
	return blocks, nil
}

func orderedMapToMap(om *orderedmap.Map) (map[string]any, error) {
	if om == nil {
		return nil, fmt.Errorf("schema is required")
	}
	return convertOrderedMap(om, 0)
}

func convertOrderedMap(om *orderedmap.Map, depth int) (map[string]any, error) {
	if depth >= anthropicMaxSchemaConvertDepth {
		raw, err := json.Marshal(om)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal json_schema: %w", err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("failed to decode json_schema as object: %w", err)
		}
		return out, nil
	}
	keys := om.Keys()
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		rawVal, _ := om.Get(k)
		v, err := convertOrderedValue(rawVal, depth+1)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func convertOrderedValue(v any, depth int) (any, error) {
	switch val := v.(type) {
	case *orderedmap.Map:
		if val == nil {
			return nil, nil
		}
		return convertOrderedMap(val, depth)
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			c, err := convertOrderedValue(elem, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			c, err := convertOrderedValue(elem, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = c
		}
		return out, nil
	default:
		return val, nil
	}
}

func mapOutputEffort(raw string) anthropic.OutputConfigEffort {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "low":
		return anthropic.OutputConfigEffortLow
	case "medium":
		return anthropic.OutputConfigEffortMedium
	case "high":
		return anthropic.OutputConfigEffortHigh
	case "xhigh":
		return anthropic.OutputConfigEffortXhigh
	case "max":
		return anthropic.OutputConfigEffortMax
	default:
		return ""
	}
}

func applyOutputConfig(params *anthropic.MessageNewParams, req *openai.ChatCompletionRequest) error {
	if req.AnthropicExtra != nil {
		if trimmed := bytes.TrimSpace(req.AnthropicExtra.OutputConfig); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			if err := json.Unmarshal(trimmed, &params.OutputConfig); err != nil {
				return fmt.Errorf("invalid output_config: %w", err)
			}
		}
		if effort := mapOutputEffort(req.AnthropicExtra.Effort); effort != "" {
			params.OutputConfig.Effort = effort
		}
		if geo := strings.TrimSpace(req.AnthropicExtra.InferenceGeo); geo != "" {
			params.InferenceGeo = anthropic.String(geo)
		}
		if speed := strings.ToLower(strings.TrimSpace(req.AnthropicExtra.Speed)); speed != "" {
			params.Speed = anthropic.MessageNewParamsSpeed(speed)
		}
	}

	if params.OutputConfig.Effort == "" && req.ReasoningEffort != nil {
		if effort := mapOutputEffort(*req.ReasoningEffort); effort != "" {
			params.OutputConfig.Effort = effort
		}
	}

	if req.ResponseFormat != nil {
		switch strings.ToLower(strings.TrimSpace(req.ResponseFormat.Type)) {
		case "json_schema":
			if req.ResponseFormat.JsonSchema == nil || req.ResponseFormat.JsonSchema.Schema == nil {
				return fmt.Errorf("missing json_schema in response_format")
			}
			schemaMap, err := orderedMapToMap(req.ResponseFormat.JsonSchema.Schema)
			if err != nil {
				return err
			}
			params.OutputConfig.Format = anthropic.JSONOutputFormatParam{
				Schema: schemaMap,
			}
		case "text", "plain_text", "":
			// Default text output; no format override needed.
		default:
			return fmt.Errorf("response_format is not supported with Claude")
		}
	}

	return nil
}

func (ep *Endpoint) toClaudeParams(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*anthropic.MessageNewParams, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}

	ctx = ep.withImageBudget(ctx)

	messages, err := ep.toClaudeMessages(ctx, openaiRequest.Messages)
	if err != nil {
		return nil, err
	}

	stdModel := ep.standardizeModelName(openaiRequest.Model)
	params := &anthropic.MessageNewParams{
		Model:    stdModel,
		Messages: messages,
	}

	hasExplicitCap := false
	if openaiRequest.MaxTokens != nil {
		params.MaxTokens = int64(*openaiRequest.MaxTokens)
		hasExplicitCap = true
	}
	if openaiRequest.MaxCompletionTokens != nil {
		params.MaxTokens = int64(*openaiRequest.MaxCompletionTokens)
		hasExplicitCap = true
	}
	if hasExplicitCap && params.MaxTokens <= 0 {
		return nil, fmt.Errorf("max_tokens must be positive, got %d", params.MaxTokens)
	}
	if !hasExplicitCap {
		params.MaxTokens = defaultMaxTokensForModel(stdModel)
	}

	if openaiRequest.StopSequences != nil {
		params.StopSequences = openaiRequest.StopSequences.Sequences
	}

	// Forward extended thinking / reasoning effort configuration before sampling params
	// so conflicting temperature / top_k are omitted when thinking is active.
	if err := applyThinkingConfig(params, openaiRequest, stdModel, hasExplicitCap); err != nil {
		return nil, err
	}
	if err := applyOutputConfig(params, openaiRequest); err != nil {
		return nil, err
	}

	thinkingActive := params.Thinking.OfEnabled != nil || params.Thinking.OfAdaptive != nil
	if !thinkingActive {
		if openaiRequest.Temperature != nil {
			params.Temperature = anthropic.Float(float64(*openaiRequest.Temperature))
		}
		if openaiRequest.TopK != nil && *openaiRequest.TopK > 0 {
			params.TopK = anthropic.Int(int64(*openaiRequest.TopK))
		}
	}
	if openaiRequest.TopP != nil {
		params.TopP = anthropic.Float(float64(*openaiRequest.TopP))
	}

	if openaiRequest.User != nil && strings.TrimSpace(*openaiRequest.User) != "" {
		params.Metadata = anthropic.MetadataParam{
			UserID: anthropic.String(strings.TrimSpace(*openaiRequest.User)),
		}
	}
	if openaiRequest.ServiceTier != nil {
		switch strings.ToLower(strings.TrimSpace(*openaiRequest.ServiceTier)) {
		case "auto":
			params.ServiceTier = anthropic.MessageNewParamsServiceTierAuto
		case "standard_only", "default":
			params.ServiceTier = anthropic.MessageNewParamsServiceTierStandardOnly
		}
	}

	systemMessage, err := ep.toClaudeSystemMessage(ctx, openaiRequest)
	if err != nil {
		return nil, err
	}
	if len(systemMessage) > 0 {
		params.System = systemMessage
	}

	// Apply request-level prompt cache control (top-level + breakpoint fallback on system/messages).
	if ccParam, ok := toAnthropicCacheControl(openaiRequest.CacheControl); ok {
		params.CacheControl = ccParam
		if len(params.System) > 0 {
			params.System[len(params.System)-1].CacheControl = ccParam
		}
		if len(params.Messages) > 0 {
			lastMsg := &params.Messages[len(params.Messages)-1]
			if len(lastMsg.Content) > 0 {
				applyBlockCacheControl(&lastMsg.Content[len(lastMsg.Content)-1], ccParam)
			}
		}
	}

	if openaiRequest.Tools != nil {
		tools, err := toClaudeToolParams(openaiRequest.Tools)
		if err != nil {
			return nil, err
		}
		params.Tools = tools
	}
	if openaiRequest.Functions != nil {
		tools, err := toClaudeToolParamsFromFunctions(openaiRequest.Functions)
		if err != nil {
			return nil, err
		}
		params.Tools = tools
	}
	if openaiRequest.ToolChoice != nil {
		toolChoice, err := toClaudeToolChoice(openaiRequest.ToolChoice)
		if err != nil {
			return nil, err
		}
		params.ToolChoice = toolChoice
	}
	applyParallelToolCalls(params, openaiRequest.ParallelToolCalls)

	return params, nil
}

func applyBlockCacheControl(block *anthropic.ContentBlockParamUnion, cc anthropic.CacheControlEphemeralParam) {
	switch {
	case block.OfText != nil:
		block.OfText.CacheControl = cc
	case block.OfImage != nil:
		block.OfImage.CacheControl = cc
	case block.OfDocument != nil:
		block.OfDocument.CacheControl = cc
	case block.OfToolResult != nil:
		block.OfToolResult.CacheControl = cc
	}
}

func applyParallelToolCalls(params *anthropic.MessageNewParams, parallelToolCalls *bool) {
	if parallelToolCalls == nil {
		return
	}
	disableParallel := !*parallelToolCalls
	switch {
	case params.ToolChoice.OfAuto != nil:
		params.ToolChoice.OfAuto.DisableParallelToolUse = anthropic.Bool(disableParallel)
	case params.ToolChoice.OfAny != nil:
		params.ToolChoice.OfAny.DisableParallelToolUse = anthropic.Bool(disableParallel)
	case params.ToolChoice.OfTool != nil:
		params.ToolChoice.OfTool.DisableParallelToolUse = anthropic.Bool(disableParallel)
	case params.ToolChoice.OfNone != nil:
		// tool_choice=none cannot carry disable_parallel_tool_use.
	case disableParallel && len(params.Tools) > 0:
		params.ToolChoice = anthropic.ToolChoiceUnionParam{
			OfAuto: &anthropic.ToolChoiceAutoParam{
				DisableParallelToolUse: anthropic.Bool(true),
			},
		}
	}
}

func defaultMaxTokensForModel(model string) int64 {
	if strings.Contains(model, "claude-3-") && !strings.Contains(model, "3-5") && !strings.Contains(model, "3.5") {
		return 4096
	}
	return 8192
}

func maxOutputTokensForModel(model string) int64 {
	lower := strings.ToLower(model)
	switch {
	case strings.Contains(lower, "claude-fable-5-2"), strings.Contains(lower, "claude-opus-5-5"):
		return 128000
	case strings.Contains(lower, "claude-3-") && !strings.Contains(lower, "3-5") && !strings.Contains(lower, "3.5") && !strings.Contains(lower, "3-7") && !strings.Contains(lower, "3.7"):
		return 4096
	case strings.Contains(lower, "claude-3-5"), strings.Contains(lower, "claude-3.5"):
		return 8192
	default:
		return 64000
	}
}

func applyThinkingConfig(params *anthropic.MessageNewParams, req *openai.ChatCompletionRequest, model string, hasExplicitCap bool) error {
	if req.Thinking != nil {
		switch strings.ToLower(strings.TrimSpace(req.Thinking.Type)) {
		case "enabled":
			if err := applyEnabledThinking(params, req.Thinking.BudgetTokens, model, hasExplicitCap); err != nil {
				return err
			}
			if d := strings.ToLower(strings.TrimSpace(req.Thinking.Display)); d != "" && params.Thinking.OfEnabled != nil {
				params.Thinking.OfEnabled.Display = anthropic.ThinkingConfigEnabledDisplay(d)
			}
		case "adaptive":
			adaptive := &anthropic.ThinkingConfigAdaptiveParam{}
			if d := strings.ToLower(strings.TrimSpace(req.Thinking.Display)); d != "" {
				adaptive.Display = anthropic.ThinkingConfigAdaptiveDisplay(d)
			}
			params.Thinking = anthropic.ThinkingConfigParamUnion{
				OfAdaptive: adaptive,
			}
		case "disabled":
			params.Thinking = anthropic.ThinkingConfigParamUnion{
				OfDisabled: &anthropic.ThinkingConfigDisabledParam{},
			}
		}
		return nil
	}

	if req.ReasoningEffort != nil {
		var desiredBudget int64
		switch strings.ToLower(strings.TrimSpace(*req.ReasoningEffort)) {
		case "low":
			desiredBudget = 2048
		case "medium":
			desiredBudget = 8192
		case "high":
			desiredBudget = 16384
		default:
			return nil
		}
		return applyClampedThinkingBudget(params, desiredBudget, model, hasExplicitCap)
	}

	return nil
}

func applyEnabledThinking(params *anthropic.MessageNewParams, explicitBudget *int32, model string, hasExplicitCap bool) error {
	if explicitBudget == nil {
		return applyClampedThinkingBudget(params, defaultThinkingBudget, model, hasExplicitCap)
	}

	budget := int64(*explicitBudget)
	if budget < minThinkingBudget {
		return fmt.Errorf("thinking.budget_tokens must be at least %d, got %d", minThinkingBudget, budget)
	}
	if hasExplicitCap {
		if budget >= params.MaxTokens {
			return fmt.Errorf("thinking.budget_tokens (%d) must be less than max_tokens (%d)", budget, params.MaxTokens)
		}
		params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
		return nil
	}

	modelMax := maxOutputTokensForModel(model)
	if budget >= modelMax {
		return fmt.Errorf("thinking.budget_tokens (%d) must be less than model max output tokens (%d)", budget, modelMax)
	}
	params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
	if params.MaxTokens <= budget {
		params.MaxTokens = min(budget+defaultOutputHeadroom, modelMax)
	}
	return nil
}

func applyClampedThinkingBudget(params *anthropic.MessageNewParams, desiredBudget int64, model string, hasExplicitCap bool) error {
	if hasExplicitCap {
		if params.MaxTokens <= minThinkingBudget {
			return fmt.Errorf("max_tokens must exceed minimum thinking budget (%d)", minThinkingBudget)
		}
		budget := min(desiredBudget, params.MaxTokens-1)
		params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
		return nil
	}

	modelMax := maxOutputTokensForModel(model)
	budget := min(desiredBudget, modelMax-1)
	params.Thinking = anthropic.ThinkingConfigParamOfEnabled(budget)
	if params.MaxTokens <= budget {
		params.MaxTokens = min(budget+defaultOutputHeadroom, modelMax)
	}
	return nil
}

func coalesceClaudeMessages(messages []anthropic.MessageParam) []anthropic.MessageParam {
	if len(messages) <= 1 {
		return messages
	}
	merged := make([]anthropic.MessageParam, 0, len(messages))
	for _, msg := range messages {
		if len(merged) == 0 || merged[len(merged)-1].Role != msg.Role {
			merged = append(merged, msg)
			continue
		}
		last := &merged[len(merged)-1]
		combined := make([]anthropic.ContentBlockParamUnion, 0, len(last.Content)+len(msg.Content))
		combined = append(combined, last.Content...)
		combined = append(combined, msg.Content...)
		if last.Role == anthropic.MessageParamRoleUser {
			last.Content = orderUserBlocks(combined)
		} else {
			last.Content = orderAssistantBlocks(combined)
		}
	}
	return merged
}

// orderUserBlocks places tool_result blocks ahead of text/image/document blocks
// while preserving relative order within each group.
func orderUserBlocks(blocks []anthropic.ContentBlockParamUnion) []anthropic.ContentBlockParamUnion {
	toolResults := make([]anthropic.ContentBlockParamUnion, 0, len(blocks))
	other := make([]anthropic.ContentBlockParamUnion, 0, len(blocks))
	for _, b := range blocks {
		if b.OfToolResult != nil {
			toolResults = append(toolResults, b)
		} else {
			other = append(other, b)
		}
	}
	return append(toolResults, other...)
}

// orderAssistantBlocks places thinking/redacted_thinking blocks ahead of text/tool_use blocks
// while preserving relative order within each group.
func orderAssistantBlocks(blocks []anthropic.ContentBlockParamUnion) []anthropic.ContentBlockParamUnion {
	thinking := make([]anthropic.ContentBlockParamUnion, 0, len(blocks))
	other := make([]anthropic.ContentBlockParamUnion, 0, len(blocks))
	for _, b := range blocks {
		if b.OfThinking != nil || b.OfRedactedThinking != nil {
			thinking = append(thinking, b)
		} else {
			other = append(other, b)
		}
	}
	return append(thinking, other...)
}

func (ep *Endpoint) toClaudeMessages(ctx context.Context, messages []openai.Message) ([]anthropic.MessageParam, error) {
	if ep != nil && ep.vertexMode && len(messages) == 0 {
		return nil, fmt.Errorf("at least one message is required")
	}
	ctx = ep.withImageBudget(ctx)
	claudeMessages := make([]anthropic.MessageParam, 0, len(messages))
	var toolMap map[string]string

	for index, message := range messages {
		if message.Role == "system" {
			continue
		}

		if message.FunctionCall != nil {
			if toolMap == nil {
				toolMap = make(map[string]string)
			}
			toolMap[message.FunctionCall.Name] = fmt.Sprintf("call-%s-%d", message.FunctionCall.Name, index)
		}

		claudeMessage, err := ep.toClaudeMessage(ctx, message, toolMap)
		if err != nil {
			return nil, err
		}
		if claudeMessage != nil {
			claudeMessages = append(claudeMessages, *claudeMessage)
		}
	}
	if ep != nil && ep.vertexMode && len(claudeMessages) == 0 {
		return nil, fmt.Errorf("at least one non-system message is required")
	}

	return coalesceClaudeMessages(claudeMessages), nil
}

func (ep *Endpoint) toClaudeMessage(ctx context.Context, openaiMessage openai.Message, toolMap map[string]string) (*anthropic.MessageParam, error) {
	role, err := toAnthropicRole(openaiMessage.Role)
	if err != nil {
		return nil, err
	}

	blocks, err := ep.toClaudeMessageBlocks(ctx, openaiMessage, toolMap)
	if err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, nil
	}

	return &anthropic.MessageParam{
		Role:    role,
		Content: blocks,
	}, nil
}

func (ep *Endpoint) toClaudeSystemMessage(ctx context.Context, openAiRequest *openai.ChatCompletionRequest) ([]anthropic.TextBlockParam, error) {
	var textBlocks []anthropic.TextBlockParam
	for _, message := range openAiRequest.Messages {
		if message.Role != "system" {
			continue
		}
		blocks, err := ep.toClaudeMessageBlocks(ctx, message, nil)
		if err != nil {
			return nil, err
		}
		for _, block := range blocks {
			if block.OfText != nil {
				textBlocks = append(textBlocks, *block.OfText)
			} else {
				return nil, fmt.Errorf("system message must contain only text blocks with Claude models")
			}
		}
	}
	if len(textBlocks) == 0 {
		return nil, nil
	}
	return textBlocks, nil
}

func sanitizeHeaderValue(v string) string {
	if !strings.ContainsAny(v, "\r\n") {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(headerValueSanitizer.Replace(v))
}

func isVertexUnsupportedBeta(token string) bool {
	lower := strings.ToLower(strings.TrimSpace(token))
	for _, blockedPrefix := range []string{
		"files-api-",
		"mcp-client-",
		"message-batches-",
		"skills-",
		"user-profiles-",
	} {
		if strings.HasPrefix(lower, blockedPrefix) {
			return true
		}
	}
	return false
}

// FilterVertexSafeBetas strips Anthropic-only beta headers unsupported by Vertex AI.
func FilterVertexSafeBetas(raw string) string {
	cleaned := sanitizeHeaderValue(raw)
	if cleaned == "" {
		return ""
	}
	parts := strings.Split(cleaned, ",")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" || isVertexUnsupportedBeta(token) {
			continue
		}
		kept = append(kept, token)
	}
	return strings.Join(kept, ",")
}

func (ep *Endpoint) buildRequestOptions(req *openai.ChatCompletionRequest) []option.RequestOption {
	if req == nil {
		return nil
	}
	var opts []option.RequestOption
	var beta string
	if ep != nil && ep.vertexMode {
		beta = FilterVertexSafeBetas(req.AnthropicBeta)
	} else {
		beta = sanitizeHeaderValue(req.AnthropicBeta)
	}
	if beta != "" {
		opts = append(opts, option.WithHeader("anthropic-beta", beta))
	}
	if version := sanitizeHeaderValue(req.AnthropicVersion); version != "" {
		opts = append(opts, option.WithHeader("anthropic-version", version))
	}
	if req.AnthropicExtra != nil {
		if len(bytes.TrimSpace(req.AnthropicExtra.Container)) > 0 {
			opts = append(opts, option.WithJSONSet("container", req.AnthropicExtra.Container))
		}
		if len(bytes.TrimSpace(req.AnthropicExtra.ContextManagement)) > 0 {
			opts = append(opts, option.WithJSONSet("context_management", req.AnthropicExtra.ContextManagement))
		}
		if (ep == nil || !ep.vertexMode) && len(bytes.TrimSpace(req.AnthropicExtra.MCPServers)) > 0 {
			opts = append(opts, option.WithJSONSet("mcp_servers", req.AnthropicExtra.MCPServers))
		}
		for k, v := range req.AnthropicExtra.RawExtra {
			if strings.TrimSpace(k) != "" && len(bytes.TrimSpace(v)) > 0 {
				opts = append(opts, option.WithJSONSet(k, v))
			}
		}
	}
	return opts
}

func wrapAnthropicError(err error) error {
	if err == nil {
		return nil
	}
	var statusErr *provider.HTTPStatusError
	if errors.As(err, &statusErr) {
		return err
	}
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) || apiErr == nil {
		return err
	}

	statusCode := apiErr.StatusCode
	if statusCode == 0 && apiErr.Response != nil {
		statusCode = apiErr.Response.StatusCode
	}

	errType := string(apiErr.Type())
	var msg string
	raw := strings.TrimSpace(apiErr.RawJSON())
	if raw != "" {
		var envelope struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(raw), &envelope) == nil {
			if errType == "" {
				errType = strings.TrimSpace(envelope.Error.Type)
			}
			msg = strings.TrimSpace(envelope.Error.Message)
			if msg == "" {
				msg = strings.TrimSpace(envelope.Message)
			}
		}
		if msg == "" {
			msg = strings.ReplaceAll(strings.ReplaceAll(raw, "\r", " "), "\n", " ")
			if len(msg) > provider.MaxErrorSnippetBytes {
				msg = msg[:provider.MaxErrorSnippetBytes] + "..."
			}
		}
	}
	if msg == "" && statusCode > 0 {
		msg = http.StatusText(statusCode)
	}

	var retryAfter time.Duration
	if apiErr.Response != nil && apiErr.Response.Header != nil {
		retryAfter = provider.ParseRetryAfter(apiErr.Response.Header.Get("Retry-After"), time.Now())
	}

	return &provider.HTTPStatusError{
		StatusCode: statusCode,
		Type:       errType,
		Message:    msg,
		RetryAfter: retryAfter,
	}
}

type anthropicWireCacheCreation struct {
	Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens int64 `json:"ephemeral_1h_input_tokens"`
}

type anthropicWireUsage struct {
	InputTokens              int64                      `json:"input_tokens"`
	OutputTokens             int64                      `json:"output_tokens"`
	CacheReadInputTokens     int64                      `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64                      `json:"cache_creation_input_tokens"`
	CacheCreation            anthropicWireCacheCreation `json:"cache_creation"`
}

type anthropicWireContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type anthropicWireMessage struct {
	ID           string                      `json:"id"`
	StopReason   string                      `json:"stop_reason"`
	StopSequence string                      `json:"stop_sequence"`
	Content      []anthropicWireContentBlock `json:"content"`
	Usage        anthropicWireUsage          `json:"usage"`
}

type anthropicSSEEvent struct {
	Type    string `json:"type"`
	Index   int64  `json:"index"`
	Message struct {
		ID    string             `json:"id"`
		Usage anthropicWireUsage `json:"usage"`
	} `json:"message"`
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Data string `json:"data"`
	} `json:"content_block"`
	Delta struct {
		Type         string `json:"type"`
		Text         string `json:"text"`
		Thinking     string `json:"thinking"`
		Signature    string `json:"signature"`
		PartialJSON  string `json:"partial_json"`
		StopReason   string `json:"stop_reason"`
		StopSequence string `json:"stop_sequence"`
	} `json:"delta"`
	Usage anthropicWireUsage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type wireTextResponseSlab struct {
	resp    openai.ChatCompletionResponse
	choices [1]openai.Choice
	content openai.MessageContent
	text    string
}

func wireMessageToOpenAIResponse(msg *anthropicWireMessage) *openai.ChatCompletionResponse {
	if len(msg.Content) == 1 && msg.Content[0].Type == "text" && msg.Content[0].Text != "" && msg.StopSequence == "" {
		slab := &wireTextResponseSlab{
			text: msg.Content[0].Text,
		}
		slab.content.String = &slab.text
		stopReason := anthropic.StopReason(msg.StopReason)
		slab.choices[0] = openai.Choice{
			Index: 0,
			Message: openai.Message{
				Role:    claudeConstRoleAssistant,
				Content: &slab.content,
			},
			FinishReason:  toOpenAiFinishReason(stopReason),
			RawStopReason: msg.StopReason,
		}
		slab.resp = openai.ChatCompletionResponse{
			Id:      msg.ID,
			Choices: slab.choices[:],
			Usage: buildOpenAIUsage(
				msg.Usage.InputTokens,
				msg.Usage.OutputTokens,
				msg.Usage.CacheReadInputTokens,
				msg.Usage.CacheCreationInputTokens,
				msg.Usage.CacheCreation.Ephemeral5mInputTokens,
				msg.Usage.CacheCreation.Ephemeral1hInputTokens,
			),
		}
		return &slab.resp
	}

	message := openai.Message{Role: claudeConstRoleAssistant}

	var (
		firstText      string
		hasFirstText   bool
		content        strings.Builder
		firstThink     string
		hasFirstThink  bool
		thinking       strings.Builder
		thinkingBlocks []openai.ThinkingBlock
		toolCalls      []openai.ToolCall
	)

	for i := range msg.Content {
		block := &msg.Content[i]
		switch block.Type {
		case "text":
			if !hasFirstText {
				firstText = block.Text
				hasFirstText = true
			} else {
				if content.Len() == 0 {
					content.WriteString(firstText)
				}
				content.WriteString(block.Text)
			}
		case "thinking":
			if !hasFirstThink {
				firstThink = block.Thinking
				hasFirstThink = true
			} else {
				if thinking.Len() == 0 {
					thinking.WriteString(firstThink)
				}
				thinking.WriteString(block.Thinking)
			}
			thinkingBlocks = append(thinkingBlocks, openai.ThinkingBlock{
				Type:      "thinking",
				Thinking:  block.Thinking,
				Signature: block.Signature,
			})
		case "redacted_thinking":
			thinkingBlocks = append(thinkingBlocks, openai.ThinkingBlock{
				Type: "redacted_thinking",
				Data: block.Data,
			})
		case "tool_use":
			args := string(block.Input)
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   block.ID,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      block.Name,
					Arguments: args,
				},
			})
		}
	}

	if content.Len() > 0 {
		s := content.String()
		message.Content = &openai.MessageContent{String: &s}
	} else if hasFirstText && firstText != "" {
		s := firstText
		message.Content = &openai.MessageContent{String: &s}
	}
	if thinking.Len() > 0 {
		s := thinking.String()
		message.ReasoningContent = &s
	} else if hasFirstThink && firstThink != "" {
		s := firstThink
		message.ReasoningContent = &s
	}
	if len(thinkingBlocks) > 0 {
		message.ThinkingBlocks = thinkingBlocks
	}
	if len(toolCalls) > 0 {
		message.ToolCalls = toolCalls
	}

	stopReason := anthropic.StopReason(msg.StopReason)
	choice := openai.Choice{
		Index:         0,
		Message:       message,
		FinishReason:  toOpenAiFinishReason(stopReason),
		RawStopReason: msg.StopReason,
	}
	if msg.StopSequence != "" {
		ss := msg.StopSequence
		choice.StopSequence = &ss
	}

	return &openai.ChatCompletionResponse{
		Id:      msg.ID,
		Choices: []openai.Choice{choice},
		Usage: buildOpenAIUsage(
			msg.Usage.InputTokens,
			msg.Usage.OutputTokens,
			msg.Usage.CacheReadInputTokens,
			msg.Usage.CacheCreationInputTokens,
			msg.Usage.CacheCreation.Ephemeral5mInputTokens,
			msg.Usage.CacheCreation.Ephemeral1hInputTokens,
		),
	}
}

func (ep *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if ep.syncSDK != nil && ep.client == &ep.syncSDK.Messages && ep.directSyncHTTP != nil {
		jb, stdModel, err := ep.buildDirectAnthropicPayload(ctx, openaiRequest, false)
		if err != nil {
			return nil, err
		}
		payload := jb.Bytes()
		req, err := ep.buildDirectHTTPRequest(ctx, openaiRequest, stdModel, payload, false)
		if err != nil {
			jb.Release()
			return nil, err
		}
		rawResp, execErr := provider.DoHTTPRequest(ep.directSyncHTTP, req, payload)
		jb.Release()
		if execErr != nil {
			if rawResp != nil && rawResp.Body != nil {
				provider.DrainAndClose(rawResp.Body)
			}
			return nil, wrapAnthropicError(execErr)
		}
		if rawResp == nil || rawResp.Body == nil {
			return nil, fmt.Errorf("nil Claude response")
		}
		defer func() {
			provider.DrainAndClose(rawResp.Body)
			_ = rawResp.Body.Close()
		}()

		if err := provider.CheckHTTPStatus(rawResp); err != nil {
			return nil, err
		}

		var wireMsg anthropicWireMessage
		if err := provider.DecodeBoundedJSON(rawResp.Body, provider.MaxResponseBodyBytes, &wireMsg); err != nil {
			return nil, err
		}
		openaiResponse := wireMessageToOpenAIResponse(&wireMsg)
		finalized := openai.FinalizeResponse(ep.Provider(), ep.Region(), openaiRequest.Model, openaiResponse)
		if wireMsg.ID != "" {
			finalized.Id = wireMsg.ID
		}
		return finalized, nil
	}

	claudeParams, err := ep.toClaudeParams(ctx, openaiRequest)
	if err != nil {
		return nil, err
	}
	if ep.client == nil {
		return nil, fmt.Errorf("%s client is not initialized", ep.displayName())
	}

	opts := ep.buildRequestOptions(openaiRequest)
	claudeResponse, err := ep.client.New(ctx, *claudeParams, opts...)
	if err != nil {
		return nil, wrapAnthropicError(err)
	}

	openaiResponse, err := toOpenAiResponse(claudeResponse)
	if err != nil {
		return nil, err
	}

	finalized := openai.FinalizeResponse(ep.Provider(), ep.Region(), openaiRequest.Model, openaiResponse)
	if claudeResponse.ID != "" {
		finalized.Id = claudeResponse.ID
	}
	return finalized, nil
}

type claudeStreamEmitter struct {
	ctx                   context.Context
	responseCh            chan<- *openai.ChatCompletionStreamResponse
	providerName          string
	regionName            string
	modelName             string
	systemFingerprint     string
	streamID              string
	created               int64
	inputTokens           int64
	outputTokens          int64
	cacheReadTokens       int64
	cacheCreationTokens   int64
	cacheCreation5mTokens int64
	cacheCreation1hTokens int64
	sawMessageStop        bool
	sawMessageDelta       bool
	toolBlockToCallIdx    map[int64]int32
	nextToolIdx           int32
	slab                  *claudeChunkSlab
}

func (s *claudeStreamEmitter) emit(chunk *openai.ChatCompletionStreamResponse) bool {
	if s.streamID == "" {
		chunk.Created = s.created
		finalized := openai.FinalizeStreamResponse(s.providerName, s.regionName, s.modelName, chunk)
		s.streamID = finalized.Id
		chunk = finalized
	} else {
		chunk.Id = s.streamID
		chunk.Created = s.created
		chunk.Model = s.modelName
		chunk.ServiceTier = nil
		chunk.SystemFingerprint = s.systemFingerprint
		chunk.Object = claudeConstChunkObj
	}
	select {
	case s.responseCh <- chunk:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *claudeStreamEmitter) handleMessageStart(id string, usage anthropicWireUsage) bool {
	if id != "" {
		s.streamID = id
	}
	s.inputTokens = usage.InputTokens
	s.cacheReadTokens = usage.CacheReadInputTokens
	s.cacheCreationTokens = usage.CacheCreationInputTokens
	s.cacheCreation5mTokens = usage.CacheCreation.Ephemeral5mInputTokens
	s.cacheCreation1hTokens = usage.CacheCreation.Ephemeral1hInputTokens
	initialUsage := buildOpenAIUsage(
		s.inputTokens,
		usage.OutputTokens,
		s.cacheReadTokens,
		s.cacheCreationTokens,
		s.cacheCreation5mTokens,
		s.cacheCreation1hTokens,
	)
	slot := nextClaudeChunkSlot(&s.slab)
	slot.choice[0] = openai.ChoiceDelta{
		Index: 0,
		Delta: openai.MessageDelta{Role: &claudeConstRoleAssistant},
	}
	slot.resp.Choices = slot.choice[:]
	slot.resp.Usage = &initialUsage
	return s.emit(&slot.resp)
}

func (s *claudeStreamEmitter) handleContentBlockStart(index int64, blockType, id, name, data string) bool {
	switch blockType {
	case "tool_use":
		callIdx := s.nextToolIdx
		s.nextToolIdx++
		if s.toolBlockToCallIdx == nil {
			s.toolBlockToCallIdx = make(map[int64]int32, 4)
		}
		s.toolBlockToCallIdx[index] = callIdx
		toolID := id
		fnType := "function"
		return s.emit(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{
				{
					Index: 0,
					Delta: openai.MessageDelta{
						ToolCalls: []openai.ToolCallDelta{
							{
								Index: &callIdx,
								Id:    &toolID,
								Type:  &fnType,
								Function: &openai.FunctionCall{
									Name: name,
								},
							},
						},
					},
				},
			},
		})
	case "redacted_thinking":
		if data != "" {
			redacted := data
			return s.emit(&openai.ChatCompletionStreamResponse{
				Choices: []openai.ChoiceDelta{
					{
						Index: 0,
						Delta: openai.MessageDelta{RedactedThinkingData: &redacted},
					},
				},
			})
		}
	}
	return true
}

func (s *claudeStreamEmitter) handleContentBlockDelta(index int64, deltaType, text, thinking, signature, partialJSON string) bool {
	switch deltaType {
	case "text_delta":
		if text == "" {
			return true
		}
		slot := nextClaudeChunkSlot(&s.slab)
		slot.text = text
		slot.choice[0] = openai.ChoiceDelta{
			Index: 0,
			Delta: openai.MessageDelta{Content: &slot.text},
		}
		slot.resp.Choices = slot.choice[:]
		return s.emit(&slot.resp)
	case "thinking_delta":
		if thinking == "" {
			return true
		}
		slot := nextClaudeChunkSlot(&s.slab)
		slot.text = thinking
		slot.choice[0] = openai.ChoiceDelta{
			Index: 0,
			Delta: openai.MessageDelta{ReasoningContent: &slot.text},
		}
		slot.resp.Choices = slot.choice[:]
		return s.emit(&slot.resp)
	case "signature_delta":
		if signature == "" {
			return true
		}
		slot := nextClaudeChunkSlot(&s.slab)
		slot.text = signature
		slot.choice[0] = openai.ChoiceDelta{
			Index: 0,
			Delta: openai.MessageDelta{ThoughtSignature: &slot.text},
		}
		slot.resp.Choices = slot.choice[:]
		return s.emit(&slot.resp)
	case "input_json_delta":
		if partialJSON == "" {
			return true
		}
		if s.toolBlockToCallIdx == nil {
			s.toolBlockToCallIdx = make(map[int64]int32, 4)
		}
		callIdx, ok := s.toolBlockToCallIdx[index]
		if !ok {
			callIdx = s.nextToolIdx
			s.nextToolIdx++
			s.toolBlockToCallIdx[index] = callIdx
		}
		return s.emit(&openai.ChatCompletionStreamResponse{
			Choices: []openai.ChoiceDelta{
				{
					Index: 0,
					Delta: openai.MessageDelta{
						ToolCalls: []openai.ToolCallDelta{
							{
								Index: &callIdx,
								Function: &openai.FunctionCall{
									Arguments: partialJSON,
								},
							},
						},
					},
				},
			},
		})
	}
	return true
}

func (s *claudeStreamEmitter) handleMessageDelta(stopReason anthropic.StopReason, stopSeq string, usage anthropicWireUsage) bool {
	s.sawMessageDelta = true
	if usage.InputTokens > 0 {
		s.inputTokens = usage.InputTokens
	}
	if usage.CacheReadInputTokens > 0 {
		s.cacheReadTokens = usage.CacheReadInputTokens
	}
	if usage.CacheCreationInputTokens > 0 {
		s.cacheCreationTokens = usage.CacheCreationInputTokens
	}
	s.outputTokens = usage.OutputTokens

	finalUsage := buildOpenAIUsage(
		s.inputTokens,
		s.outputTokens,
		s.cacheReadTokens,
		s.cacheCreationTokens,
		s.cacheCreation5mTokens,
		s.cacheCreation1hTokens,
	)
	slot := nextClaudeChunkSlot(&s.slab)
	slot.choice[0] = openai.ChoiceDelta{
		Index:         0,
		Delta:         openai.MessageDelta{},
		FinishReason:  claudeFinishReasonPtr(toOpenAiFinishReason(stopReason)),
		RawStopReason: string(stopReason),
	}
	if stopSeq != "" {
		ss := stopSeq
		slot.choice[0].StopSequence = &ss
	}
	slot.resp.Choices = slot.choice[:]
	slot.resp.Usage = &finalUsage
	return s.emit(&slot.resp)
}

func (ep *Endpoint) streamAnthropicSSEBody(ctx context.Context, body io.ReadCloser, em *claudeStreamEmitter, errorCh chan<- error) {
	idleReader, releaseIdle := provider.AcquireIdleTimeoutReadCloser(ctx, body, provider.DefaultStreamIdleTimeout)
	defer releaseIdle()

	br, releaseReader := provider.AcquireSSEReader(idleReader)
	defer releaseReader()

	var (
		overflow    bytes.Buffer
		unescapeBuf []byte
		ev          anthropicSSEEvent
		readErr     error
	)

	for {
		line, hasLine, err := provider.ReadSSELine(br, &overflow)
		if hasLine {
			if ctx.Err() != nil {
				return
			}
			if len(line) > 0 && line[0] != ':' {
				var data []byte
				hasData := false
				switch {
				case bytes.HasPrefix(line, sseDataPrefixSpace):
					data = line[len(sseDataPrefixSpace):]
					hasData = true
				case bytes.HasPrefix(line, sseDataPrefix):
					data = line[len(sseDataPrefix):]
					hasData = true
				}
				if hasData {
					raw := bytes.TrimSpace(data)
					if len(raw) > 0 && !bytes.Equal(raw, anthropicSSEPingEvent) {
						if deltaType, deltaText, handled := fastParseAnthropicDelta(raw, &unescapeBuf); handled {
							switch deltaType {
							case "text_delta":
								if !em.handleContentBlockDelta(0, "text_delta", deltaText, "", "", "") {
									return
								}
							case "thinking_delta":
								if !em.handleContentBlockDelta(0, "thinking_delta", "", deltaText, "", "") {
									return
								}
							case "signature_delta":
								if !em.handleContentBlockDelta(0, "signature_delta", "", "", deltaText, "") {
									return
								}
							}
						} else {
							ev = anthropicSSEEvent{}
							if uErr := json.Unmarshal(raw, &ev); uErr != nil {
								errorCh <- fmt.Errorf("upstream %s stream decode error: %w", ep.displayName(), uErr)
								return
							}
							switch ev.Type {
							case anthropicSSEMessageStartType:
								if !em.handleMessageStart(ev.Message.ID, ev.Message.Usage) {
									return
								}
							case anthropicSSEContentStartType:
								if !em.handleContentBlockStart(ev.Index, ev.ContentBlock.Type, ev.ContentBlock.ID, ev.ContentBlock.Name, ev.ContentBlock.Data) {
									return
								}
							case anthropicSSEContentDeltaType:
								if !em.handleContentBlockDelta(ev.Index, ev.Delta.Type, ev.Delta.Text, ev.Delta.Thinking, ev.Delta.Signature, ev.Delta.PartialJSON) {
									return
								}
							case anthropicSSEMessageDeltaType:
								if !em.handleMessageDelta(anthropic.StopReason(ev.Delta.StopReason), ev.Delta.StopSequence, ev.Usage) {
									return
								}
							case anthropicSSEMessageStopType:
								em.sawMessageStop = true
							case anthropicSSEErrorType:
								if ev.Error != nil {
									errorCh <- &provider.HTTPStatusError{
										Type:    strings.TrimSpace(ev.Error.Type),
										Message: strings.TrimSpace(ev.Error.Message),
									}
								} else {
									errorCh <- fmt.Errorf("upstream %s stream error", ep.displayName())
								}
								return
							}
						}
					}
				}
			}
		}

		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	if ctx.Err() != nil {
		return
	}
	if readErr != nil {
		errorCh <- wrapAnthropicError(readErr)
		return
	}
	if !em.sawMessageStop && !em.sawMessageDelta {
		errorCh <- fmt.Errorf("%w: %s stream ended without message_stop or message_delta", provider.ErrStreamTruncated, ep.displayName())
	}
}

func (ep *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	responseCh := make(chan *openai.ChatCompletionStreamResponse, 32)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		streamAPI := ep.streamClient
		if streamAPI == nil {
			streamAPI = ep.client
		}
		if ep.streamSDK != nil && streamAPI == &ep.streamSDK.Messages && ep.directStreamHTTP != nil {
			jb, stdModel, err := ep.buildDirectAnthropicPayload(ctx, openaiRequest, true)
			if err != nil {
				errorCh <- err
				return
			}
			payload := jb.Bytes()
			req, reqErr := ep.buildDirectHTTPRequest(ctx, openaiRequest, stdModel, payload, true)
			if reqErr != nil {
				jb.Release()
				errorCh <- reqErr
				return
			}
			rawResp, execErr := provider.DoHTTPRequest(ep.directStreamHTTP, req, payload)
			jb.Release()
			if execErr != nil {
				if rawResp != nil && rawResp.Body != nil {
					provider.DrainAndClose(rawResp.Body)
				}
				errorCh <- wrapAnthropicError(execErr)
				return
			}
			if rawResp == nil || rawResp.Body == nil {
				errorCh <- fmt.Errorf("failed to initialize %s stream", ep.displayName())
				return
			}
			defer func() { _ = rawResp.Body.Close() }()
			if statusErr := provider.CheckHTTPStatus(rawResp); statusErr != nil {
				provider.DrainAndClose(rawResp.Body)
				errorCh <- statusErr
				return
			}
			provName := ep.Provider()
			regionName := ep.Region()
			modelName := openaiRequest.Model
			em := &claudeStreamEmitter{
				ctx:               ctx,
				responseCh:        responseCh,
				providerName:      provName,
				regionName:        regionName,
				modelName:         modelName,
				systemFingerprint: "open-gemini/" + provName + "/" + regionName + "/" + modelName,
				created:           time.Now().Unix(),
			}
			ep.streamAnthropicSSEBody(ctx, rawResp.Body, em, errorCh)
			return
		}

		claudeParams, err := ep.toClaudeParams(ctx, openaiRequest)
		if err != nil {
			errorCh <- err
			return
		}
		if streamAPI == nil {
			errorCh <- fmt.Errorf("%s client is not initialized", ep.displayName())
			return
		}

		provName := ep.Provider()
		regionName := ep.Region()
		modelName := openaiRequest.Model
		em := &claudeStreamEmitter{
			ctx:               ctx,
			responseCh:        responseCh,
			providerName:      provName,
			regionName:        regionName,
			modelName:         modelName,
			systemFingerprint: "open-gemini/" + provName + "/" + regionName + "/" + modelName,
			created:           time.Now().Unix(),
		}

		opts := ep.buildRequestOptions(openaiRequest)

		stream := streamAPI.NewStreaming(ctx, *claudeParams, opts...)
		if stream == nil {
			errorCh <- fmt.Errorf("failed to initialize %s stream", ep.displayName())
			return
		}
		defer func() { _ = stream.Close() }()

		for stream.Next() {
			if ctx.Err() != nil {
				return
			}
			ev := stream.Current()
			switch ev.Type {
			case anthropicSSEMessageStartType:
				if !em.handleMessageStart(ev.Message.ID, anthropicWireUsage{
					InputTokens:              ev.Message.Usage.InputTokens,
					OutputTokens:             ev.Message.Usage.OutputTokens,
					CacheReadInputTokens:     ev.Message.Usage.CacheReadInputTokens,
					CacheCreationInputTokens: ev.Message.Usage.CacheCreationInputTokens,
					CacheCreation: anthropicWireCacheCreation{
						Ephemeral5mInputTokens: ev.Message.Usage.CacheCreation.Ephemeral5mInputTokens,
						Ephemeral1hInputTokens: ev.Message.Usage.CacheCreation.Ephemeral1hInputTokens,
					},
				}) {
					return
				}

			case anthropicSSEContentStartType:
				if !em.handleContentBlockStart(ev.Index, ev.ContentBlock.Type, ev.ContentBlock.ID, ev.ContentBlock.Name, ev.ContentBlock.Data) {
					return
				}

			case anthropicSSEContentDeltaType:
				if !em.handleContentBlockDelta(ev.Index, ev.Delta.Type, ev.Delta.Text, ev.Delta.Thinking, ev.Delta.Signature, ev.Delta.PartialJSON) {
					return
				}

			case anthropicSSEMessageDeltaType:
				if !em.handleMessageDelta(ev.Delta.StopReason, ev.Delta.StopSequence, anthropicWireUsage{
					InputTokens:              ev.Usage.InputTokens,
					OutputTokens:             ev.Usage.OutputTokens,
					CacheReadInputTokens:     ev.Usage.CacheReadInputTokens,
					CacheCreationInputTokens: ev.Usage.CacheCreationInputTokens,
				}) {
					return
				}

			case anthropicSSEMessageStopType:
				em.sawMessageStop = true
			}
		}

		if ctx.Err() != nil {
			return
		}
		if err := stream.Err(); err != nil {
			errorCh <- wrapAnthropicError(err)
			return
		}
		if !em.sawMessageStop && !em.sawMessageDelta {
			errorCh <- fmt.Errorf("%w: %s stream ended without message_stop or message_delta", provider.ErrStreamTruncated, ep.displayName())
		}
	}()

	return responseCh, errorCh
}

// GenerateRawAnthropicStream implements provider.RawAnthropicStreamEndpoint, forwarding
// upstream Anthropic Messages and Vertex streamRawPredict SSE events directly to onEvent
// without OpenAI struct transcoding. When a mock MessageClient is injected in tests, it
// returns provider.ErrRawStreamUnsupported so callers fall back cleanly to the typed stream.
func (ep *Endpoint) GenerateRawAnthropicStream(
	ctx context.Context,
	openaiRequest *openai.ChatCompletionRequest,
	onEvent func(eventType, data []byte) error,
) (provider.RawAnthropicStreamSummary, error) {
	if ep == nil {
		return provider.RawAnthropicStreamSummary{}, fmt.Errorf("claude endpoint is not initialized")
	}
	if openaiRequest == nil {
		return provider.RawAnthropicStreamSummary{}, fmt.Errorf("request is required")
	}
	if onEvent == nil {
		return provider.RawAnthropicStreamSummary{}, fmt.Errorf("stream event callback is required")
	}

	streamAPI := ep.streamClient
	if streamAPI == nil {
		streamAPI = ep.client
	}
	if ep.streamSDK == nil || streamAPI != &ep.streamSDK.Messages || ep.directStreamHTTP == nil {
		return provider.RawAnthropicStreamSummary{}, provider.ErrRawStreamUnsupported
	}

	jb, stdModel, err := ep.buildDirectAnthropicPayload(ctx, openaiRequest, true)
	if err != nil {
		return provider.RawAnthropicStreamSummary{}, err
	}
	payload := jb.Bytes()
	req, reqErr := ep.buildDirectHTTPRequest(ctx, openaiRequest, stdModel, payload, true)
	if reqErr != nil {
		jb.Release()
		return provider.RawAnthropicStreamSummary{}, reqErr
	}
	rawResp, execErr := provider.DoHTTPRequest(ep.directStreamHTTP, req, payload)
	jb.Release()
	if execErr != nil {
		if rawResp != nil && rawResp.Body != nil {
			provider.DrainAndClose(rawResp.Body)
		}
		return provider.RawAnthropicStreamSummary{}, wrapAnthropicError(execErr)
	}
	if rawResp == nil || rawResp.Body == nil {
		return provider.RawAnthropicStreamSummary{}, fmt.Errorf("failed to initialize %s stream", ep.displayName())
	}
	defer func() { _ = rawResp.Body.Close() }()

	if statusErr := provider.CheckHTTPStatus(rawResp); statusErr != nil {
		provider.DrainAndClose(rawResp.Body)
		return provider.RawAnthropicStreamSummary{}, statusErr
	}

	return provider.StreamRawAnthropicSSE(ctx, rawResp.Body, onEvent)
}

func (ep *Endpoint) effectiveBaseURL() string {
	if base := strings.TrimRight(strings.TrimSpace(ep.baseURL), "/"); base != "" {
		return base
	}
	return defaultAnthropicBaseURL
}

var (
	sharedClaudeHTTPClientOnce   sync.Once
	sharedClaudeHTTPClient       *http.Client
	sharedClaudeStreamClientOnce sync.Once
	sharedClaudeStreamClient     *http.Client
)

func sharedFallbackClaudeHTTPClient(streaming bool) *http.Client {
	if streaming {
		sharedClaudeStreamClientOnce.Do(func() {
			sharedClaudeStreamClient = provider.NewStreamHTTPClient()
		})
		return sharedClaudeStreamClient
	}
	sharedClaudeHTTPClientOnce.Do(func() {
		sharedClaudeHTTPClient = provider.NewHTTPClient()
	})
	return sharedClaudeHTTPClient
}

func (ep *Endpoint) effectiveHTTPClient(streaming bool) *http.Client {
	if streaming {
		if ep.streamHTTP != nil {
			return ep.streamHTTP
		}
		if ep.httpClient != nil {
			return ep.httpClient
		}
		return sharedFallbackClaudeHTTPClient(true)
	}
	if ep.httpClient != nil {
		return ep.httpClient
	}
	return sharedFallbackClaudeHTTPClient(false)
}

func (ep *Endpoint) setAnthropicHeaders(req *http.Request, betaHeader string) {
	if ep.apiKey != "" {
		req.Header.Set("x-api-key", ep.apiKey)
	}
	req.Header.Set("anthropic-version", defaultAnthropicVersion)
	if beta := sanitizeHeaderValue(betaHeader); beta != "" {
		req.Header.Set("anthropic-beta", beta)
	}
}

func (ep *Endpoint) doAnthropicRawRequest(ctx context.Context, method string, endpointURL string, rawBody []byte, betaHeader string) ([]byte, error) {
	if ep.vertexMode {
		return nil, fmt.Errorf("direct Anthropic API endpoint is not supported by %s provider", ep.displayName())
	}
	var bodyReader io.Reader
	if len(rawBody) > 0 {
		bodyReader = bytes.NewReader(rawBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpointURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if len(rawBody) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	ep.setAnthropicHeaders(req, betaHeader)

	resp, err := ep.effectiveHTTPClient(false).Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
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
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	return body, nil
}

// CountAnthropicTokens implements provider.AnthropicTokenCounter (POST /v1/messages/count_tokens).
func (ep *Endpoint) CountAnthropicTokens(ctx context.Context, rawBody []byte, betaHeader string) (int32, error) {
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return 0, fmt.Errorf("request body is required")
	}
	endpointURL := ep.effectiveBaseURL() + "/v1/messages/count_tokens"
	body, err := ep.doAnthropicRawRequest(ctx, http.MethodPost, endpointURL, rawBody, betaHeader)
	if err != nil {
		return 0, err
	}
	var countResp struct {
		InputTokens int64 `json:"input_tokens"`
	}
	if err := json.Unmarshal(body, &countResp); err != nil {
		return 0, fmt.Errorf("failed to decode token count response: %w", err)
	}
	return clampInt64ToInt32(countResp.InputTokens), nil
}

// CreateMessageBatch implements provider.AnthropicBatchEndpoint (POST /v1/messages/batches).
func (ep *Endpoint) CreateMessageBatch(ctx context.Context, rawBody []byte, betaHeader string) ([]byte, error) {
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return nil, fmt.Errorf("request body is required")
	}
	endpointURL := ep.effectiveBaseURL() + "/v1/messages/batches"
	return ep.doAnthropicRawRequest(ctx, http.MethodPost, endpointURL, rawBody, betaHeader)
}

// GetMessageBatch implements provider.AnthropicBatchEndpoint (GET /v1/messages/batches/{id}).
func (ep *Endpoint) GetMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointURL := ep.effectiveBaseURL() + "/v1/messages/batches/" + url.PathEscape(batchID)
	return ep.doAnthropicRawRequest(ctx, http.MethodGet, endpointURL, nil, betaHeader)
}

// ListMessageBatches implements provider.AnthropicBatchEndpoint (GET /v1/messages/batches).
func (ep *Endpoint) ListMessageBatches(ctx context.Context, rawQuery string, betaHeader string) ([]byte, error) {
	endpointURL := ep.effectiveBaseURL() + "/v1/messages/batches"
	if trimmed := strings.TrimPrefix(strings.TrimSpace(rawQuery), "?"); trimmed != "" {
		parsed, err := url.ParseQuery(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid batch list query: %w", err)
		}
		if encoded := parsed.Encode(); encoded != "" {
			endpointURL += "?" + encoded
		}
	}
	return ep.doAnthropicRawRequest(ctx, http.MethodGet, endpointURL, nil, betaHeader)
}

// CancelMessageBatch implements provider.AnthropicBatchEndpoint (POST /v1/messages/batches/{id}/cancel).
func (ep *Endpoint) CancelMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointURL := ep.effectiveBaseURL() + "/v1/messages/batches/" + url.PathEscape(batchID) + "/cancel"
	return ep.doAnthropicRawRequest(ctx, http.MethodPost, endpointURL, nil, betaHeader)
}

// DeleteMessageBatch implements provider.AnthropicBatchEndpoint (DELETE /v1/messages/batches/{id}).
func (ep *Endpoint) DeleteMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointURL := ep.effectiveBaseURL() + "/v1/messages/batches/" + url.PathEscape(batchID)
	return ep.doAnthropicRawRequest(ctx, http.MethodDelete, endpointURL, nil, betaHeader)
}

// GetMessageBatchResults implements provider.AnthropicBatchEndpoint (GET /v1/messages/batches/{id}/results).
func (ep *Endpoint) GetMessageBatchResults(ctx context.Context, batchID string, betaHeader string) (io.ReadCloser, error) {
	if ep.vertexMode {
		return nil, fmt.Errorf("message batches not supported by %s provider", ep.displayName())
	}
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointURL := ep.effectiveBaseURL() + "/v1/messages/batches/" + url.PathEscape(batchID) + "/results"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	ep.setAnthropicHeaders(req, betaHeader)

	resp, err := ep.effectiveHTTPClient(true).Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	if err := provider.CheckHTTPStatus(resp); err != nil {
		provider.DrainAndClose(resp.Body)
		return nil, err
	}
	return resp.Body, nil
}

func (ep *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("embeddings not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("image generation not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("audio transcription not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("audio translation not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("speech generation not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("content moderation not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("fine-tuning not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("fine-tuning not supported by %s provider", ep.displayName())
}

func (ep *Endpoint) Provider() string {
	if ep != nil && ep.providerName != "" {
		return ep.providerName
	}
	if ep != nil && ep.vertexMode {
		return "vertex"
	}
	return "claude"
}

func (ep *Endpoint) Region() string {
	if ep != nil && ep.region != "" {
		return ep.region
	}
	if ep != nil && ep.vertexMode {
		return ""
	}
	return REGION
}

func (ep *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	if ep.client == nil {
		return 0, fmt.Errorf("%s client is not initialized", ep.displayName())
	}
	start := time.Now()
	_, err := ep.client.New(ctx, anthropic.MessageNewParams{
		Model:     pingModel,
		MaxTokens: int64(1),
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock("Ping")),
		},
	})
	if err != nil {
		return 0, wrapAnthropicError(err)
	}
	return time.Since(start), nil
}

func (ep *Endpoint) Shutdown() error {
	provider.CloseIdleConnectionsIfDedicated(ep.httpClient)
	provider.CloseIdleConnectionsIfDedicated(ep.streamHTTP)
	return nil
}

func isRootJSONSchema(params *orderedmap.Map) bool {
	for _, key := range params.Keys() {
		switch key {
		case "properties", "$defs", "definitions", "additionalProperties", "anyOf", "oneOf", "allOf":
			return true
		case "$schema":
			if val, _ := params.Get(key); val != nil {
				if _, ok := val.(string); ok {
					return true
				}
			}
		case "type":
			if val, _ := params.Get(key); val != nil {
				if _, ok := val.(string); ok {
					return true
				}
			}
		case "required":
			val, _ := params.Get(key)
			switch val.(type) {
			case []any, []string:
				return true
			}
		}
	}
	return false
}

func extractRequiredFields(val any) ([]string, error) {
	switch req := val.(type) {
	case nil:
		return nil, nil
	case []string:
		out := make([]string, len(req))
		copy(out, req)
		return out, nil
	case []any:
		out := make([]string, len(req))
		for i, item := range req {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("tool input schema required[%d] must be a string", i)
			}
			out[i] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("tool input schema required field must be an array of strings")
	}
}

func toClaudeToolInputSchema(params *orderedmap.Map) (anthropic.ToolInputSchemaParam, error) {
	if params == nil || len(params.Keys()) == 0 {
		return anthropic.ToolInputSchemaParam{}, nil
	}
	if !isRootJSONSchema(params) {
		return anthropic.ToolInputSchemaParam{
			Properties: params,
		}, nil
	}

	var schema anthropic.ToolInputSchemaParam
	var extraFields map[string]any

	for _, key := range params.Keys() {
		val, _ := params.Get(key)
		switch key {
		case "type":
			typeStr, ok := val.(string)
			if !ok {
				return anthropic.ToolInputSchemaParam{}, fmt.Errorf("tool input schema type must be a string")
			}
			if typeStr != "" && !strings.EqualFold(typeStr, "object") {
				return anthropic.ToolInputSchemaParam{}, fmt.Errorf("tool input schema root type must be \"object\", got %q", typeStr)
			}
		case "properties":
			if val != nil {
				switch val.(type) {
				case *orderedmap.Map, map[string]any:
					schema.Properties = val
				default:
					return anthropic.ToolInputSchemaParam{}, fmt.Errorf("tool input schema properties must be an object")
				}
			}
		case "required":
			req, err := extractRequiredFields(val)
			if err != nil {
				return anthropic.ToolInputSchemaParam{}, err
			}
			schema.Required = req
		default:
			if extraFields == nil {
				extraFields = make(map[string]any)
			}
			extraFields[key] = val
		}
	}
	if len(extraFields) > 0 {
		schema.ExtraFields = extraFields
	}
	return schema, nil
}

func toClaudeToolParams(openaiTools []openai.Tool) ([]anthropic.ToolUnionParam, error) {
	claudeTools := make([]anthropic.ToolUnionParam, len(openaiTools))
	for i, tool := range openaiTools {
		if len(bytes.TrimSpace(tool.RawAnthropic)) > 0 {
			var tu anthropic.ToolUnionParam
			if err := json.Unmarshal(tool.RawAnthropic, &tu); err != nil {
				return nil, fmt.Errorf("invalid raw anthropic tool: %w", err)
			}
			claudeTools[i] = tu
			continue
		}
		if tool.Type != "function" {
			return nil, fmt.Errorf("unsupported tool type: %s", tool.Type)
		}
		inputSchema, err := toClaudeToolInputSchema(tool.Function.Parameters)
		if err != nil {
			return nil, fmt.Errorf("invalid schema for tool %s: %w", tool.Function.Name, err)
		}
		tp := &anthropic.ToolParam{
			Name:        tool.Function.Name,
			InputSchema: inputSchema,
		}
		if tool.Function.Description != nil {
			tp.Description = anthropic.String(*tool.Function.Description)
		}
		if tool.Function.Strict != nil {
			tp.Strict = anthropic.Bool(*tool.Function.Strict)
		}
		if ccParam, ok := toAnthropicCacheControl(tool.CacheControl); ok {
			tp.CacheControl = ccParam
		}
		claudeTools[i] = anthropic.ToolUnionParam{OfTool: tp}
	}
	return claudeTools, nil
}

func toClaudeToolParamsFromFunctions(openaiFunctions []openai.LegacyFunction) ([]anthropic.ToolUnionParam, error) {
	claudeTools := make([]anthropic.ToolUnionParam, len(openaiFunctions))
	for i, function := range openaiFunctions {
		inputSchema, err := toClaudeToolInputSchema(function.Parameters)
		if err != nil {
			return nil, fmt.Errorf("invalid schema for function %s: %w", function.Name, err)
		}
		tool := anthropic.ToolParam{
			Name:        function.Name,
			InputSchema: inputSchema,
		}
		if function.Description != nil {
			tool.Description = anthropic.String(*function.Description)
		}
		claudeTools[i] = anthropic.ToolUnionParam{OfTool: &tool}
	}
	return claudeTools, nil
}

func toClaudeToolChoice(toolChoice *openai.ToolChoice) (anthropic.ToolChoiceUnionParam, error) {
	if toolChoice == nil {
		return anthropic.ToolChoiceUnionParam{}, nil
	}
	if toolChoice.Value != nil {
		switch *toolChoice.Value {
		case openai.ToolChoiceAuto:
			return anthropic.ToolChoiceUnionParam{
				OfAuto: &anthropic.ToolChoiceAutoParam{},
			}, nil
		case openai.ToolChoiceRequired:
			return anthropic.ToolChoiceUnionParam{
				OfAny: &anthropic.ToolChoiceAnyParam{},
			}, nil
		case openai.ToolChoiceNone:
			return anthropic.ToolChoiceUnionParam{
				OfNone: &anthropic.ToolChoiceNoneParam{},
			}, nil
		}
	}
	if toolChoice.Struct == nil || toolChoice.Struct.Function == nil {
		return anthropic.ToolChoiceUnionParam{}, fmt.Errorf("tool_choice must be 'auto', 'required', 'none', or a function object")
	}
	if toolChoice.Struct.Type != "function" {
		return anthropic.ToolChoiceUnionParam{}, fmt.Errorf("unsupported tool type: %s", toolChoice.Struct.Type)
	}
	return anthropic.ToolChoiceUnionParam{
		OfTool: &anthropic.ToolChoiceToolParam{
			Name: toolChoice.Struct.Function.Name,
		},
	}, nil
}

func saturatingAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func buildOpenAIUsage(uncachedInputTokens, outputTokens, cacheReadTokens, cacheCreationTokens, cacheCreation5mTokens, cacheCreation1hTokens int64) openai.Usage {
	if uncachedInputTokens < 0 {
		uncachedInputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	if cacheReadTokens < 0 {
		cacheReadTokens = 0
	}
	if cacheCreationTokens < 0 {
		cacheCreationTokens = 0
	}
	if cacheCreation5mTokens < 0 {
		cacheCreation5mTokens = 0
	}
	if cacheCreation1hTokens < 0 {
		cacheCreation1hTokens = 0
	}
	if cacheCreationTokens == 0 && (cacheCreation5mTokens > 0 || cacheCreation1hTokens > 0) {
		cacheCreationTokens = saturatingAddInt64(cacheCreation5mTokens, cacheCreation1hTokens)
	}

	totalPromptTokens := saturatingAddInt64(saturatingAddInt64(uncachedInputTokens, cacheReadTokens), cacheCreationTokens)
	usage := openai.Usage{
		PromptTokens:     clampInt64ToInt32(totalPromptTokens),
		CompletionTokens: clampInt64ToInt32(outputTokens),
		TotalTokens:      clampInt64ToInt32(saturatingAddInt64(totalPromptTokens, outputTokens)),
	}
	if cacheReadTokens > 0 || cacheCreationTokens > 0 || cacheCreation5mTokens > 0 || cacheCreation1hTokens > 0 {
		usage.PromptTokensDetails = &openai.PromptTokensDetails{
			CachedTokens:          clampInt64ToInt32(cacheReadTokens),
			CacheCreationTokens:   clampInt64ToInt32(cacheCreationTokens),
			CacheCreation5mTokens: clampInt64ToInt32(cacheCreation5mTokens),
			CacheCreation1hTokens: clampInt64ToInt32(cacheCreation1hTokens),
		}
	}
	return usage
}

func toOpenAiResponse(claudeResponse *anthropic.Message) (*openai.ChatCompletionResponse, error) {
	if claudeResponse == nil {
		return nil, fmt.Errorf("nil Claude response")
	}
	message, err := toOpenAiMessage(claudeResponse)
	if err != nil {
		return nil, err
	}
	choice := openai.Choice{
		Index:         0,
		Message:       *message,
		FinishReason:  toOpenAiFinishReason(claudeResponse.StopReason),
		RawStopReason: string(claudeResponse.StopReason),
	}
	if claudeResponse.StopSequence != "" {
		ss := claudeResponse.StopSequence
		choice.StopSequence = &ss
	}

	return &openai.ChatCompletionResponse{
		Id:      claudeResponse.ID,
		Choices: []openai.Choice{choice},
		Usage: buildOpenAIUsage(
			claudeResponse.Usage.InputTokens,
			claudeResponse.Usage.OutputTokens,
			claudeResponse.Usage.CacheReadInputTokens,
			claudeResponse.Usage.CacheCreationInputTokens,
			claudeResponse.Usage.CacheCreation.Ephemeral5mInputTokens,
			claudeResponse.Usage.CacheCreation.Ephemeral1hInputTokens,
		),
	}, nil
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

func toOpenAiMessage(claudeMessage *anthropic.Message) (*openai.Message, error) {
	message := &openai.Message{
		Role: "assistant",
	}

	var (
		firstText      string
		hasFirstText   bool
		content        strings.Builder
		firstThink     string
		hasFirstThink  bool
		thinking       strings.Builder
		thinkingBlocks []openai.ThinkingBlock
		toolCalls      []openai.ToolCall
	)

	for _, block := range claudeMessage.Content {
		switch block.Type {
		case "text":
			if !hasFirstText {
				firstText = block.Text
				hasFirstText = true
			} else {
				if content.Len() == 0 {
					content.WriteString(firstText)
				}
				content.WriteString(block.Text)
			}
		case "thinking":
			if !hasFirstThink {
				firstThink = block.Thinking
				hasFirstThink = true
			} else {
				if thinking.Len() == 0 {
					thinking.WriteString(firstThink)
				}
				thinking.WriteString(block.Thinking)
			}
			thinkingBlocks = append(thinkingBlocks, openai.ThinkingBlock{
				Type:      "thinking",
				Thinking:  block.Thinking,
				Signature: block.Signature,
			})
		case "redacted_thinking":
			thinkingBlocks = append(thinkingBlocks, openai.ThinkingBlock{
				Type: "redacted_thinking",
				Data: block.Data,
			})
		case "tool_use":
			args := string(block.Input)
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   block.ID,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      block.Name,
					Arguments: args,
				},
			})
		}
	}

	if content.Len() > 0 {
		contentStr := content.String()
		message.Content = &openai.MessageContent{String: &contentStr}
	} else if hasFirstText && firstText != "" {
		contentStr := firstText
		message.Content = &openai.MessageContent{String: &contentStr}
	}
	if thinking.Len() > 0 {
		thinkingStr := thinking.String()
		message.ReasoningContent = &thinkingStr
	} else if hasFirstThink && firstThink != "" {
		thinkingStr := firstThink
		message.ReasoningContent = &thinkingStr
	}
	if len(thinkingBlocks) > 0 {
		message.ThinkingBlocks = thinkingBlocks
	}
	if len(toolCalls) > 0 {
		message.ToolCalls = toolCalls
	}

	return message, nil
}

func toOpenAiFinishReason(claudeStopReason anthropic.StopReason) string {
	switch claudeStopReason {
	case anthropic.StopReasonMaxTokens, anthropic.StopReasonModelContextWindowExceeded:
		return "length"
	case anthropic.StopReasonToolUse:
		return "tool_calls"
	case anthropic.StopReasonRefusal:
		return "content_filter"
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence, anthropic.StopReasonPauseTurn:
		return "stop"
	default:
		return "stop"
	}
}

func (ep *Endpoint) standardizeModelName(model string) string {
	if ep != nil && ep.vertexMode {
		return StandardizeVertexModelName(model)
	}
	return standardizeModelName(model)
}

func standardizeModelName(model string) string {
	return standardizeModelNameWithSep(model, "-")
}

// StandardizeVertexModelName normalizes Claude model aliases to Vertex AI's
// model@YYYYMMDD format.
func StandardizeVertexModelName(model string) string {
	return standardizeModelNameWithSep(model, "@")
}

func standardizeModelNameWithSep(model string, dateSep string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return model
	}

	lower := strings.ToLower(trimmed)
	base, date := splitDateSuffix(lower)
	if canonical, ok := canonicalClaudeModel(base); ok {
		if date != "" {
			return canonical + dateSep + date
		}
		return canonical
	}
	if date != "" && strings.HasPrefix(base, "claude-") {
		return base + dateSep + date
	}
	return trimmed
}

func canonicalClaudeModel(base string) (string, bool) {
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

func splitDateSuffix(model string) (string, string) {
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
