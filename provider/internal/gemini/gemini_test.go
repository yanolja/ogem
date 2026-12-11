package gemini

import (
	"context"
	"errors"
	"iter"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils"
)

type stubModels struct {
	genFn    func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error)
	streamFn func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error]
	embedFn  func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
	imageFn  func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error)
}

func (m *stubModels) GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	return m.genFn(ctx, model, contents, config)
}

func (m *stubModels) GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	return m.streamFn(ctx, model, contents, config)
}

func (m *stubModels) EmbedContent(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
	return m.embedFn(ctx, model, contents, config)
}

func (m *stubModels) GenerateImages(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
	return m.imageFn(ctx, model, prompt, config)
}

type stubClaudeDelegate struct {
	chatCalls   int
	streamCalls int
	gotDL       *image.Downloader
	shutdownErr error
	shutdown    bool
}

func (d *stubClaudeDelegate) GenerateChatCompletion(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	d.chatCalls++
	reply := "delegated:" + req.Model
	return &openai.ChatCompletionResponse{
		Choices: []openai.Choice{{Index: 0, Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}}, FinishReason: "stop"}},
	}, nil
}

func (d *stubClaudeDelegate) GenerateChatCompletionStream(_ context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	d.streamCalls++
	ch := make(chan *openai.ChatCompletionStreamResponse, 1)
	errCh := make(chan error, 1)
	chunk := "stream:" + req.Model
	ch <- &openai.ChatCompletionStreamResponse{
		Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &chunk}}},
	}
	close(ch)
	close(errCh)
	return ch, errCh
}

func (d *stubClaudeDelegate) SetImageDownloader(dl *image.Downloader) {
	d.gotDL = dl
}

func (d *stubClaudeDelegate) Shutdown() error {
	d.shutdown = true
	return d.shutdownErr
}

func TestNewDefaultsAndClientSetters(t *testing.T) {
	ep := New(Config{})
	assert.Equal(t, "gemini", ep.Provider())
	assert.Equal(t, "", ep.Region())
	assert.Nil(t, ep.Client())
	assert.Nil(t, ep.ImageDownloader())

	_, err := ep.GetModels()
	require.ErrorContains(t, err, "gemini client is not initialized")

	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{})
	require.ErrorContains(t, err, "gemini provider")

	sdkClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:  "test-key",
		Backend: genai.BackendGeminiAPI,
	})
	require.NoError(t, err)

	ep.SetClient(sdkClient)
	assert.Same(t, sdkClient, ep.Client())
	m, err := ep.GetModels()
	require.NoError(t, err)
	assert.NotNil(t, m)

	ep.SetStreamClient(sdkClient)
	sm, err := ep.getStreamModels()
	require.NoError(t, err)
	assert.NotNil(t, sm)

	ep.SetClient(nil)
	ep.SetStreamClient(nil)
	_, err = ep.GetModels()
	require.Error(t, err)
}

func TestClaudeDelegationAndProviderParameterization(t *testing.T) {
	ctx := context.Background()
	delegate := &stubClaudeDelegate{}
	ep := New(Config{
		ProviderName:   "vertex",
		DisplayName:    "Vertex AI",
		Region:         "us-east5",
		Models:         &stubModels{},
		ClaudeDelegate: delegate,
		IsClaudeModel:  func(model string) bool { return model == "claude-sonnet-5-5" },
	})

	assert.Equal(t, "vertex", ep.Provider())
	assert.Equal(t, "us-east5", ep.Region())

	dl := &image.Downloader{}
	ep.SetImageDownloader(dl)
	assert.Same(t, dl, ep.ImageDownloader())
	assert.Same(t, dl, delegate.gotDL)

	resp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "delegated:claude-sonnet-5-5", *resp.Choices[0].Message.Content.String)
	assert.Equal(t, 1, delegate.chatCalls)

	respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	var got string
	for c := range respCh {
		if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
			got += *c.Choices[0].Delta.Content
		}
	}
	require.NoError(t, <-errCh)
	assert.Equal(t, "stream:claude-sonnet-5-5", got)
	assert.Equal(t, 1, delegate.streamCalls)

	delegate.shutdownErr = errors.New("close failed")
	require.ErrorContains(t, ep.Shutdown(), "close failed")
	assert.True(t, delegate.shutdown)
}
