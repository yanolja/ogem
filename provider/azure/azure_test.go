package azure

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestAzureDeploymentEscapingAndStream(t *testing.T) {
	var capturedRawPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-azure-key", r.Header.Get("api-key"))
		capturedRawPath = r.URL.EscapedPath()

		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"az-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-6.2-astra\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}

		_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
			Id:     "az-chat",
			Object: "chat.completion",
			Model:  "gpt-6.2-astra",
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: ptr("ok")}}, FinishReason: "stop"},
			},
		})
	}))
	defer server.Close()

	ep, err := NewEndpoint("eastus", server.URL, "test-azure-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Deployment name with slash / spaces must be safely path-escaped.
	resp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model: "my/deploy name",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: ptr("hi")}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", *resp.Choices[0].Message.Content.String)
	assert.Contains(t, capturedRawPath, "/openai/deployments/my%2Fdeploy%20name/chat/completions")

	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model: "gpt-6.2-astra",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: ptr("hi")}},
		},
	})
	var out strings.Builder
	for chunk := range respCh {
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != nil {
			out.WriteString(*chunk.Choices[0].Delta.Content)
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "hello", out.String())
}

func TestAzureAudioAndPing(t *testing.T) {
	audioBytes := []byte{0x00, 0x01, 0x02, 0x03, 0xFF}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/audio/transcriptions"):
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			var got []byte
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				data, err := io.ReadAll(p)
				require.NoError(t, err)
				if p.FormName() == "file" {
					got = data
				}
			}
			assert.True(t, bytes.Equal(audioBytes, got))
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "transcribed"})
		case strings.HasSuffix(r.URL.Path, "/openai/models"):
			if r.Header.Get("api-key") != "good-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("eastus", server.URL, "good-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "gpt-4o-transcribe"})
	require.Error(t, err)

	res, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:     "gpt-4o-transcribe",
		Filename:  "sample.wav",
		AudioData: audioBytes,
	})
	require.NoError(t, err)
	assert.Equal(t, "transcribed", res.Text)

	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))

	badEp, err := NewEndpoint("eastus", server.URL, "bad-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = badEp.Shutdown() }()
	_, err = badEp.Ping(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
}

func ptr(s string) *string { return &s }
