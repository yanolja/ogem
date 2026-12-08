package huggingface

import (
	"bytes"
	"context"
	"encoding/base64"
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

func TestHuggingFaceDefaultRouterURL(t *testing.T) {
	ep, err := NewEndpoint("huggingface", "", "hf-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()
	assert.Equal(t, "https://router.huggingface.co/hf-inference", ep.baseUrl.String())
}

func TestHuggingFaceStreamImageAudioAndPing(t *testing.T) {
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	audioBytes := []byte{0x52, 0x49, 0x46, 0x46, 0x11, 0x22}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/chat/completions"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"hf-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qwen/qwen3.8-27b\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello hf\"}}]}\n\n" +
					"data: [DONE]\n\n",
			))
		case strings.Contains(r.URL.Path, "FLUX.1-dev"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case strings.Contains(r.URL.Path, "whisper"):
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
				if p.FormName() == "inputs" {
					got = data
				}
			}
			assert.True(t, bytes.Equal(audioBytes, got))
			_, _ = w.Write([]byte(`{"text":"hf transcribed"}`))
		case r.URL.Path == "/":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("huggingface", server.URL, "hf-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Streaming
	hi := "hi"
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "qwen/qwen3.8-27b",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	})
	var sb strings.Builder
	for c := range respCh {
		if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
			sb.WriteString(*c.Choices[0].Delta.Content)
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "hello hf", sb.String())

	// Image generation base64 encoding
	imgResp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
		Prompt: "a mountain",
	})
	require.NoError(t, err)
	require.Len(t, imgResp.Data, 1)
	require.NotNil(t, imgResp.Data[0].B64JSON)
	decoded, err := base64.StdEncoding.DecodeString(*imgResp.Data[0].B64JSON)
	require.NoError(t, err)
	assert.Equal(t, pngBytes, decoded)

	// Audio transcription with real bytes
	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "openai/whisper-large-v3-turbo"})
	require.Error(t, err)

	trResp, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:     "openai/whisper-large-v3-turbo",
		Filename:  "speech.wav",
		AudioData: audioBytes,
	})
	require.NoError(t, err)
	assert.Equal(t, "hf transcribed", trResp.Text)

	// Ping
	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))
}
