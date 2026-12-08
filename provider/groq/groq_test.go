package groq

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

func TestGroqStreamAudioAndPing(t *testing.T) {
	audioPayload := []byte{0x49, 0x44, 0x33, 0x03, 0x00, 0x01}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer groq-key", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/chat/completions":
			var req openai.ChatCompletionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Stream != nil && *req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"data: {\"id\":\"grq-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"openai/gpt-oss-120b\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"fast\"}}]}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			assert.Equal(t, "openai/gpt-oss-20b", req.Model)
			_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
				Id: "ping-1", Object: "chat.completion", Model: req.Model,
			})
		case "/audio/transcriptions", "/audio/translations":
			assert.True(t, strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data"))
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
			assert.True(t, bytes.Equal(audioPayload, got))
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "whisper ok"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("groq", server.URL, "groq-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	// Stream
	hi := "hi"
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "openai/gpt-oss-120b",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	})
	var sb strings.Builder
	for c := range respCh {
		if len(c.Choices) > 0 && c.Choices[0].Delta.Content != nil {
			sb.WriteString(*c.Choices[0].Delta.Content)
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "fast", sb.String())

	// Audio multipart
	_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "whisper-large-v3-turbo"})
	require.Error(t, err)

	tr, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:     "whisper-large-v3-turbo",
		Filename:  "clip.mp3",
		AudioData: audioPayload,
	})
	require.NoError(t, err)
	assert.Equal(t, "whisper ok", tr.Text)

	tl, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
		Model:     "whisper-large-v3-turbo",
		Filename:  "clip.mp3",
		AudioData: audioPayload,
	})
	require.NoError(t, err)
	assert.Equal(t, "whisper ok", tl.Text)

	// Ping with openai/gpt-oss-20b
	lat, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lat, int64(0))
}
