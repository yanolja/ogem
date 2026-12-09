package azure

import (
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
	"github.com/yanolja/ogem/provider"
)

func TestAzureV1ModeEntraAuthAndSanitization(t *testing.T) {
	var (
		capturedPaths   []string
		capturedQueries []string
		capturedPayload map[string]any
		streamPayload   map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Entra ID Bearer auth must send Authorization and NOT api-key.
		assert.Equal(t, "Bearer entra-jwt-token", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("api-key"))

		capturedPaths = append(capturedPaths, r.URL.Path)
		capturedQueries = append(capturedQueries, r.URL.RawQuery)

		switch r.URL.Path {
		case "/openai/v1/chat/completions":
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var payload map[string]any
			require.NoError(t, json.Unmarshal(raw, &payload))
			if r.Header.Get("Accept") == "text/event-stream" {
				streamPayload = payload
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"id\":\"az-v1-s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-5.4\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				return
			}
			capturedPayload = payload
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"az-v1","object":"chat.completion","created":1,"model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","content":"v1-ok"},"finish_reason":"stop"}]}`))
		case "/openai/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","model":"text-embedding-3-large","data":[{"object":"embedding","index":0,"embedding":[0.5]}]}`))
		case "/openai/v1/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"cmpl-1","object":"text_completion","model":"gpt-5.4","choices":[{"text":"done","index":0}]}`))
		case "/openai/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Mode 1: explicit apiVersion="v1"
	epV1, err := NewEndpoint("eastus", srv.URL, "Bearer entra-jwt-token", "v1")
	require.NoError(t, err)
	defer func() { _ = epV1.Shutdown() }()
	assert.True(t, epV1.v1Mode)

	topK := float32(20)
	req := &openai.ChatCompletionRequest{
		Model:        "gpt-5.4",
		CacheControl: &openai.CacheControl{Type: "ephemeral"},
		Thinking:     &openai.ThinkingConfig{Type: "enabled"},
		TopK:         &topK,
		Messages:     []openai.Message{{Role: "user", Content: &openai.MessageContent{String: ptr("hi")}}},
	}

	resp, err := epV1.GenerateChatCompletion(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "v1-ok", *resp.Choices[0].Message.Content.String)
	assert.NotContains(t, capturedPayload, "cache_control")
	assert.NotContains(t, capturedPayload, "thinking")
	assert.NotContains(t, capturedPayload, "top_k")

	respCh, errCh := epV1.GenerateChatCompletionStream(context.Background(), req)
	for range respCh {
	}
	require.NoError(t, <-errCh)
	assert.NotContains(t, streamPayload, "cache_control")
	assert.NotContains(t, streamPayload, "thinking")

	_, err = epV1.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "text-embedding-3-large", Input: []string{"a"}})
	require.NoError(t, err)

	compResp, err := epV1.GenerateCompletion(context.Background(), &openai.LegacyCompletionRequest{Model: "gpt-5.4", Prompt: "hello"})
	require.NoError(t, err)
	assert.Equal(t, "done", compResp.Choices[0].Text)

	_, err = epV1.Ping(context.Background())
	require.NoError(t, err)

	for _, q := range capturedQueries {
		assert.Empty(t, q, "v1 mode must not append api-version query parameter")
	}
	assert.Equal(t, []string{
		"/openai/v1/chat/completions",
		"/openai/v1/chat/completions",
		"/openai/v1/embeddings",
		"/openai/v1/completions",
		"/openai/v1/models",
	}, capturedPaths)

	// Mode 2: baseUrl ending in /openai/v1 with empty apiVersion (no path doubling).
	capturedPaths = nil
	epV1URL, err := NewEndpoint("eastus", srv.URL+"/openai/v1/", "Bearer entra-jwt-token", "")
	require.NoError(t, err)
	defer func() { _ = epV1URL.Shutdown() }()
	assert.True(t, epV1URL.v1Mode)

	_, err = epV1URL.Ping(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"/openai/v1/models"}, capturedPaths)
}

func TestAzureModeration404UnsupportedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/openai/v1/moderations", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"404","message":"Resource not found"}}`))
	}))
	defer srv.Close()

	ep, err := NewEndpoint("eastus", srv.URL, "az-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{Input: []string{"test"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported on legacy Azure OpenAI")
	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusNotFound, statusErr.StatusCode)
}

func TestAzureAudioNonJSONNewFieldsAndSpeechSSE(t *testing.T) {
	audioBytes := []byte("RIFF-WAV")
	var (
		gotGranularities []string
		gotIncludes      []string
		gotChunking      string
		gotAccept        string
		respMode         string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/audio/transcriptions"):
			gotGranularities = nil
			gotIncludes = nil
			gotChunking = ""
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				data, err := io.ReadAll(p)
				require.NoError(t, err)
				switch p.FormName() {
				case "timestamp_granularities[]":
					gotGranularities = append(gotGranularities, string(data))
				case "include[]":
					gotIncludes = append(gotIncludes, string(data))
				case "chunking_strategy":
					gotChunking = string(data)
				}
			}
			switch respMode {
			case "srt":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("1\n00:00:00,000 --> 00:00:01,000\nHi\n"))
			case "vtt":
				w.Header().Set("Content-Type", "")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("WEBVTT\n\nHi\n"))
			case "text-ct":
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("raw text"))
			case "verbose_json":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"text":"hello","language":"en","extra":"kept"}`))
			}
		case strings.Contains(r.URL.Path, "/audio/translations"):
			if respMode == "text" {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("translated plain"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"translated json","language":"en"}`))
		case strings.Contains(r.URL.Path, "/audio/speech"):
			gotAccept = r.Header.Get("Accept")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"speech.audio.delta\"}\n\n"))
		}
	}))
	defer srv.Close()

	ep, err := NewEndpoint("eastus", srv.URL, "az-key", "v1")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	respMode = "verbose_json"
	res, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:                  "gpt-4o-transcribe",
		Filename:               "a.wav",
		AudioData:              audioBytes,
		ResponseFormat:         ptr("verbose_json"),
		TimestampGranularities: []string{"word"},
		Include:                []string{"logprobs"},
		ChunkingStrategy:       "auto",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"word"}, gotGranularities)
	assert.Equal(t, []string{"logprobs"}, gotIncludes)
	assert.Equal(t, "auto", gotChunking)
	assert.Equal(t, "hello", res.Text)
	assert.Equal(t, "application/json", res.ContentType)
	assert.Contains(t, string(res.RawBody), `"extra":"kept"`)

	respMode = "srt"
	res, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:          "gpt-4o-transcribe",
		Filename:       "a.wav",
		AudioData:      audioBytes,
		ResponseFormat: ptr("srt"),
	})
	require.NoError(t, err)
	assert.Contains(t, res.Text, "00:00:00,000")
	assert.Equal(t, "text/plain; charset=utf-8", res.ContentType)

	respMode = "vtt"
	res, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:          "gpt-4o-transcribe",
		Filename:       "a.wav",
		AudioData:      audioBytes,
		ResponseFormat: ptr("vtt"),
	})
	require.NoError(t, err)
	assert.Contains(t, res.Text, "WEBVTT")
	assert.Equal(t, "text/vtt; charset=utf-8", res.ContentType)

	respMode = "text-ct"
	res, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
		Model:     "gpt-4o-transcribe",
		Filename:  "a.wav",
		AudioData: audioBytes,
	})
	require.NoError(t, err)
	assert.Equal(t, "raw text", res.Text)
	assert.Equal(t, "text/plain", res.ContentType)

	respMode = "text"
	tRes, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
		Model:          "whisper",
		Filename:       "a.wav",
		AudioData:      audioBytes,
		ResponseFormat: ptr("text"),
	})
	require.NoError(t, err)
	assert.Equal(t, "translated plain", tRes.Text)
	assert.Equal(t, "text/plain", tRes.ContentType)

	respMode = "json"
	tRes, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
		Model:          "whisper",
		Filename:       "a.wav",
		AudioData:      audioBytes,
		ResponseFormat: ptr("json"),
	})
	require.NoError(t, err)
	assert.Equal(t, "translated json", tRes.Text)
	assert.Equal(t, "application/json", tRes.ContentType)

	sseResp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
		Model:        "gpt-4o-mini-tts",
		Input:        "hi",
		Voice:        "alloy",
		StreamFormat: ptr("sse"),
	})
	require.NoError(t, err)
	assert.Equal(t, "text/event-stream", gotAccept)
	assert.Contains(t, string(sseResp.Data), "speech.audio.delta")
}

func TestAzureExtendedCapabilities(t *testing.T) {
	failNext := false
	emptyUploadID := false
	var (
		lastImageFields []string
		lastEditFields  map[string]string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/batches"):
			_, _ = w.Write([]byte(`{"id":"batch_az_1","object":"batch","status":"validating"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/batches/batch_az_1"):
			_, _ = w.Write([]byte(`{"id":"batch_az_1","object":"batch","status":"completed"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/batches"):
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"batch_az_1","status":"completed"}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/batches/batch_az_1/cancel"):
			_, _ = w.Write([]byte(`{"id":"batch_az_1","object":"batch","status":"cancelling"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files"):
			if emptyUploadID {
				_, _ = w.Write([]byte(`{"id":""}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"file_az_1"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/files/file_az_1/content"):
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("{\"custom_id\":\"1\"}\n"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/completions"):
			_, _ = w.Write([]byte(`{"id":"cmpl-az","object":"text_completion","model":"gpt-35","choices":[{"text":"ok","index":0}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/edits"):
			lastImageFields = nil
			lastEditFields = make(map[string]string)
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				data, err := io.ReadAll(p)
				require.NoError(t, err)
				if p.FormName() == "image" || p.FormName() == "image[]" || p.FormName() == "mask" {
					lastImageFields = append(lastImageFields, p.FormName())
				} else {
					lastEditFields[p.FormName()] = string(data)
				}
			}
			_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"aW1n"}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"ev-1","message":"step 1"}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/checkpoints"):
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"ck-1","step_number":5}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
			_, _ = w.Write([]byte(`{"id":"ft-1","status":"paused"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			_, _ = w.Write([]byte(`{"id":"ft-1","status":"running"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep, err := NewEndpoint("eastus", srv.URL, "az-key", "2024-10-21")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	ctx := context.Background()
	after := "cur-1"
	limit := int32(10)

	// BatchEndpoint.
	_, err = ep.CreateBatch(ctx, nil)
	require.Error(t, err)
	b, err := ep.CreateBatch(ctx, &openai.CreateBatchRequest{InputFileID: "file_az_1", Endpoint: "/v1/chat/completions", CompletionWindow: "24h"})
	require.NoError(t, err)
	assert.Equal(t, "batch_az_1", b.ID)

	_, err = ep.GetBatch(ctx, "../bad")
	require.Error(t, err)
	b, err = ep.GetBatch(ctx, "batch_az_1")
	require.NoError(t, err)
	assert.Equal(t, "completed", b.Status)

	bList, err := ep.ListBatches(ctx, &after, &limit)
	require.NoError(t, err)
	require.Len(t, bList.Data, 1)

	_, err = ep.CancelBatch(ctx, "")
	require.Error(t, err)
	b, err = ep.CancelBatch(ctx, "batch_az_1")
	require.NoError(t, err)
	assert.Equal(t, "cancelling", b.Status)

	// FileStagingEndpoint.
	_, err = ep.UploadUpstreamFile(ctx, "a.jsonl", "", []byte("x"))
	require.Error(t, err)
	fid, err := ep.UploadUpstreamFile(ctx, "dir/../a.jsonl", "batch", []byte("{\"a\":1}\n"))
	require.NoError(t, err)
	assert.Equal(t, "file_az_1", fid)

	emptyUploadID = true
	_, err = ep.UploadUpstreamFile(ctx, "a.jsonl", "batch", []byte("x"))
	emptyUploadID = false
	require.ErrorContains(t, err, "empty file ID")

	_, err = ep.DownloadUpstreamFileContent(ctx, "../bad")
	require.Error(t, err)
	content, err := ep.DownloadUpstreamFileContent(ctx, "file_az_1")
	require.NoError(t, err)
	assert.Contains(t, string(content), `"custom_id":"1"`)

	// TextCompletionEndpoint.
	_, err = ep.GenerateCompletion(ctx, nil)
	require.Error(t, err)
	_, err = ep.GenerateCompletion(ctx, &openai.LegacyCompletionRequest{Model: "", Prompt: "p"})
	require.Error(t, err)
	comp, err := ep.GenerateCompletion(ctx, &openai.LegacyCompletionRequest{Model: "gpt-35", Prompt: "hi"})
	require.NoError(t, err)
	assert.Equal(t, "ok", comp.Choices[0].Text)

	// ImageEditEndpoint.
	_, err = ep.EditImage(ctx, nil)
	require.Error(t, err)
	_, err = ep.EditImage(ctx, &openai.ImageEditRequest{Prompt: "x"})
	require.Error(t, err)
	_, err = ep.EditImage(ctx, &openai.ImageEditRequest{ImageData: []byte("img")})
	require.Error(t, err)
	_, err = ep.EditImage(ctx, &openai.ImageEditRequest{Prompt: "x", ImageData: []byte("img"), AdditionalImages: [][]byte{nil}})
	require.Error(t, err)

	n := int32(2)
	compPct := int32(90)
	imgResp, err := ep.EditImage(ctx, &openai.ImageEditRequest{
		Prompt:               "edit",
		ImageData:            []byte("img0"),
		ImageFilename:        "../a.png",
		MaskData:             []byte("mask0"),
		MaskFilename:         "m.png",
		AdditionalImages:     [][]byte{[]byte("img1")},
		AdditionalImageNames: []string{"b.png"},
		N:                    &n,
		Size:                 ptr("1024x1024"),
		ResponseFormat:       ptr("b64_json"),
		User:                 ptr("u1"),
		Background:           ptr("opaque"),
		Quality:              ptr("high"),
		InputFidelity:        ptr("high"),
		OutputFormat:         ptr("png"),
		OutputCompression:    &compPct,
	})
	require.NoError(t, err)
	require.Len(t, imgResp.Data, 1)
	assert.Equal(t, []string{"image[]", "image[]", "mask"}, lastImageFields)
	assert.Equal(t, "gpt-image-1.5", lastEditFields["model"])
	assert.Equal(t, "opaque", lastEditFields["background"])
	assert.Equal(t, "high", lastEditFields["quality"])
	assert.Equal(t, "high", lastEditFields["input_fidelity"])
	assert.Equal(t, "png", lastEditFields["output_format"])
	assert.Equal(t, "90", lastEditFields["output_compression"])

	// Single image edit uses "image" field name.
	_, err = ep.EditImage(ctx, &openai.ImageEditRequest{
		Model:     "gpt-image-1.5",
		Prompt:    "single",
		ImageData: []byte("img0"),
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"image"}, lastImageFields)

	// FineTuningExtendedEndpoint.
	_, err = ep.ListFineTuningJobEvents(ctx, "../bad", nil, nil)
	require.Error(t, err)
	evList, err := ep.ListFineTuningJobEvents(ctx, "ft-1", &after, &limit)
	require.NoError(t, err)
	require.Len(t, evList.Data, 1)

	_, err = ep.ListFineTuningJobCheckpoints(ctx, "", nil, nil)
	require.Error(t, err)
	ckList, err := ep.ListFineTuningJobCheckpoints(ctx, "ft-1", &after, &limit)
	require.NoError(t, err)
	require.Len(t, ckList.Data, 1)

	_, err = ep.PauseFineTuningJob(ctx, "../bad")
	require.Error(t, err)
	pJob, err := ep.PauseFineTuningJob(ctx, "ft-1")
	require.NoError(t, err)
	assert.Equal(t, "paused", pJob.Status)

	_, err = ep.ResumeFineTuningJob(ctx, "")
	require.Error(t, err)
	rJob, err := ep.ResumeFineTuningJob(ctx, "ft-1")
	require.NoError(t, err)
	assert.Equal(t, "running", rJob.Status)

	// Error paths when upstream returns 500.
	failNext = true
	_, err = ep.CreateBatch(ctx, &openai.CreateBatchRequest{InputFileID: "f"})
	require.Error(t, err)
	_, err = ep.GetBatch(ctx, "batch_az_1")
	require.Error(t, err)
	_, err = ep.ListBatches(ctx, nil, nil)
	require.Error(t, err)
	_, err = ep.CancelBatch(ctx, "batch_az_1")
	require.Error(t, err)
	_, err = ep.UploadUpstreamFile(ctx, "a.jsonl", "batch", []byte("x"))
	require.Error(t, err)
	_, err = ep.DownloadUpstreamFileContent(ctx, "file_az_1")
	require.Error(t, err)
	_, err = ep.GenerateCompletion(ctx, &openai.LegacyCompletionRequest{Model: "m", Prompt: "p"})
	require.Error(t, err)
	_, err = ep.EditImage(ctx, &openai.ImageEditRequest{Prompt: "p", ImageData: []byte("img")})
	require.Error(t, err)
	_, err = ep.ListFineTuningJobEvents(ctx, "ft-1", nil, nil)
	require.Error(t, err)
	_, err = ep.ListFineTuningJobCheckpoints(ctx, "ft-1", nil, nil)
	require.Error(t, err)
	_, err = ep.PauseFineTuningJob(ctx, "ft-1")
	require.Error(t, err)
	_, err = ep.ResumeFineTuningJob(ctx, "ft-1")
	require.Error(t, err)

	// Transport & decode error branches for EditImage, UploadUpstreamFile, DownloadUpstreamFileContent.
	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{bad-json`))
	}))
	defer badJSONSrv.Close()
	badEp, err := NewEndpoint("eastus", badJSONSrv.URL, "az-key", "v1")
	require.NoError(t, err)
	defer func() { _ = badEp.Shutdown() }()

	_, err = badEp.EditImage(ctx, &openai.ImageEditRequest{Prompt: "p", ImageData: []byte("img")})
	require.ErrorContains(t, err, "failed to decode response")
	_, err = badEp.UploadUpstreamFile(ctx, "", "batch", []byte("x"))
	require.ErrorContains(t, err, "failed to decode file upload response")

	ctxCancel, cancel := context.WithCancel(ctx)
	cancel()
	_, err = badEp.EditImage(ctxCancel, &openai.ImageEditRequest{Prompt: "p", ImageData: []byte("img")})
	require.ErrorContains(t, err, "failed to send request")
	_, err = badEp.UploadUpstreamFile(ctxCancel, "a.jsonl", "batch", []byte("x"))
	require.ErrorContains(t, err, "failed to send request")
	_, err = badEp.DownloadUpstreamFileContent(ctxCancel, "file_1")
	require.ErrorContains(t, err, "failed to send request")
	assert.Equal(t, "fallback.png", sanitizeMultipartFilename("..", "fallback.png"))
	assert.Equal(t, "text/plain; charset=utf-8", defaultAudioTextContentType(ptr("text"), ""))
	assert.True(t, isJSONAudioFormat(ptr("diarized_json")))
	assert.False(t, isJSONAudioFormat(nil))

	// Marshal errors on NaN float fields & SSE speech transport error.
	nanTemp := float32(0)
	nanTemp /= nanTemp // NaN
	_, err = badEp.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:       "gpt-5.4",
		Temperature: &nanTemp,
	})
	require.ErrorContains(t, err, "failed to marshal request")

	chNan, errChNan := badEp.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:       "gpt-5.4",
		Temperature: &nanTemp,
	})
	for range chNan {
	}
	require.ErrorContains(t, <-errChNan, "failed to marshal request")

	_, err = badEp.GenerateSpeech(ctx, &openai.TextToSpeechRequest{
		Model: "tts",
		Input: "hi",
		Voice: "alloy",
		Speed: &nanTemp,
	})
	require.ErrorContains(t, err, "failed to marshal request")

	_, err = badEp.GenerateSpeech(ctxCancel, &openai.TextToSpeechRequest{
		Model:        "tts",
		Input:        "hi",
		Voice:        "alloy",
		StreamFormat: ptr("sse"),
	})
	require.ErrorContains(t, err, "failed to send request")
}
