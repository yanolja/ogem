package openai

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

func TestOpenAIScopingHeadersAndSanitization(t *testing.T) {
	var (
		capturedOrg     string
		capturedProj    string
		capturedPayload map[string]any
		streamPayload   map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedOrg = r.Header.Get("OpenAI-Organization")
		capturedProj = r.Header.Get("OpenAI-Project")
		assert.Equal(t, "Bearer sk-scope", r.Header.Get("Authorization"))

		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(raw, &payload))

		if r.Header.Get("Accept") == "text/event-stream" {
			streamPayload = payload
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"cmpl-s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-5.4\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		capturedPayload = payload
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	ep, err := NewEndpointWithOptions("openai", "us", srv.URL+"/v1", "sk-scope", EndpointOptions{
		Organization: "org-initial\r\n",
		Project:      "proj-initial",
	})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	topK := float32(40)
	reasoning := "internal thought"
	text := "hello"
	req := &openai.ChatCompletionRequest{
		Model:              "gpt-5.4",
		CacheControl:       &openai.CacheControl{Type: "ephemeral"},
		Thinking:           &openai.ThinkingConfig{Type: "enabled"},
		TopK:               &topK,
		ResponseModalities: []string{"TEXT"},
		SafetySettings:     []openai.SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_NONE"}},
		Models:             []string{"gpt-5.4"},
		Messages: []openai.Message{
			{
				Role:             "assistant",
				ReasoningContent: &reasoning,
				CacheControl:     &openai.CacheControl{Type: "ephemeral"},
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{
							Type:             "text",
							Text:             &text,
							CacheControl:     &openai.CacheControl{Type: "ephemeral"},
							ThoughtSignature: "sig-123",
						},
					},
				},
				ToolCalls: []openai.ToolCall{
					{
						Id:               "call_1",
						Type:             "function",
						Function:         &openai.FunctionCall{Name: "fn", Arguments: "{}"},
						ThoughtSignature: "tc-sig",
					},
				},
			},
		},
		Tools: []openai.Tool{
			{
				Type:         "function",
				Function:     openai.FunctionTool{Name: "fn"},
				CacheControl: &openai.CacheControl{Type: "ephemeral"},
			},
		},
	}

	resp, err := ep.GenerateChatCompletion(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "chatcmpl-1", resp.Id)
	assert.Equal(t, "org-initial", capturedOrg)
	assert.Equal(t, "proj-initial", capturedProj)

	// Verify incompatible fields were stripped without mutating caller's request.
	for _, forbidden := range []string{"cache_control", "thinking", "top_k", "response_modalities", "safety_settings", "models"} {
		assert.NotContains(t, capturedPayload, forbidden)
	}
	msgs := capturedPayload["messages"].([]any)
	msg0 := msgs[0].(map[string]any)
	assert.NotContains(t, msg0, "reasoning_content")
	assert.NotContains(t, msg0, "cache_control")
	parts := msg0["content"].([]any)
	part0 := parts[0].(map[string]any)
	assert.NotContains(t, part0, "cache_control")
	assert.NotContains(t, part0, "thought_signature")
	tcs := msg0["tool_calls"].([]any)
	assert.NotContains(t, tcs[0].(map[string]any), "thought_signature")
	tools := capturedPayload["tools"].([]any)
	assert.NotContains(t, tools[0].(map[string]any), "cache_control")
	// Original request untouched.
	assert.NotNil(t, req.CacheControl)
	assert.NotNil(t, req.Thinking)
	assert.NotNil(t, req.TopK)

	// Update org/project dynamically and test streaming sanitization.
	ep.SetOrganization("org-updated")
	ep.SetProject("proj-updated")

	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), req)
	var chunks int
	for range respCh {
		chunks++
	}
	require.NoError(t, <-errCh)
	assert.Equal(t, 1, chunks)
	assert.Equal(t, "org-updated", capturedOrg)
	assert.Equal(t, "proj-updated", capturedProj)
	for _, forbidden := range []string{"cache_control", "thinking", "top_k", "safety_settings"} {
		assert.NotContains(t, streamPayload, forbidden)
	}
}

func TestOpenAIAudioFormatsAndFieldsAndSpeechSSE(t *testing.T) {
	audioBytes := []byte("RIFF-WAV-BYTES")

	t.Run("TranscribeAudio text, srt, vtt, text/*, and verbose_json with new fields", func(t *testing.T) {
		var (
			gotGranularities []string
			gotIncludes      []string
			gotChunking      string
			respMode         string
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			case "text":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("plain transcript"))
			case "srt":
				w.Header().Set("Content-Type", "")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"))
			case "vtt":
				w.Header().Set("Content-Type", "")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("WEBVTT\n\n00:00.000 --> 00:01.000\nHello\n"))
			case "text-ct":
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("unformatted text"))
			case "verbose_json":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"text":"hello","task":"transcribe","language":"en","duration":1.5,"words":[{"word":"hello"}],"extra_field":true}`))
			}
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")

		respMode = "verbose_json"
		res, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Filename:               "clip.wav",
			AudioData:              audioBytes,
			ResponseFormat:         stringPtr("verbose_json"),
			TimestampGranularities: []string{"word", "segment"},
			Include:                []string{"logprobs"},
			ChunkingStrategy:       "auto",
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"word", "segment"}, gotGranularities)
		assert.Equal(t, []string{"logprobs"}, gotIncludes)
		assert.Equal(t, "auto", gotChunking)
		assert.Equal(t, "hello", res.Text)
		assert.Equal(t, "transcribe", res.Task)
		assert.Equal(t, "application/json", res.ContentType)
		assert.Contains(t, string(res.RawBody), `"extra_field":true`)

		respMode = "text"
		res, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Filename:       "clip.wav",
			AudioData:      audioBytes,
			ResponseFormat: stringPtr("text"),
		})
		require.NoError(t, err)
		assert.Equal(t, "plain transcript", res.Text)
		assert.Equal(t, "plain transcript", string(res.RawBody))
		assert.Equal(t, "text/plain; charset=utf-8", res.ContentType)

		respMode = "srt"
		res, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Filename:       "clip.wav",
			AudioData:      audioBytes,
			ResponseFormat: stringPtr("srt"),
		})
		require.NoError(t, err)
		assert.Contains(t, res.Text, "00:00:00,000")
		assert.Equal(t, "text/plain; charset=utf-8", res.ContentType)

		respMode = "vtt"
		res, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Filename:       "clip.wav",
			AudioData:      audioBytes,
			ResponseFormat: stringPtr("vtt"),
		})
		require.NoError(t, err)
		assert.Contains(t, res.Text, "WEBVTT")
		assert.Equal(t, "text/vtt; charset=utf-8", res.ContentType)

		respMode = "text-ct"
		res, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Filename:  "clip.wav",
			AudioData: audioBytes,
		})
		require.NoError(t, err)
		assert.Equal(t, "unformatted text", res.Text)
		assert.Equal(t, "text/plain", res.ContentType)
	})

	t.Run("TranslateAudio text/srt/vtt and verbose_json", func(t *testing.T) {
		respMode := "vtt"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if respMode == "vtt" {
				w.Header().Set("Content-Type", "text/vtt")
				_, _ = w.Write([]byte("WEBVTT\n\nTranslated\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"translated","language":"en","extra":1}`))
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		res, err := ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Filename:       "clip.wav",
			AudioData:      audioBytes,
			ResponseFormat: stringPtr("vtt"),
		})
		require.NoError(t, err)
		assert.Contains(t, res.Text, "Translated")
		assert.Equal(t, "text/vtt", res.ContentType)
		assert.Equal(t, res.Text, string(res.RawBody))

		respMode = "json"
		res, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{
			Filename:       "clip.wav",
			AudioData:      audioBytes,
			ResponseFormat: stringPtr("verbose_json"),
		})
		require.NoError(t, err)
		assert.Equal(t, "translated", res.Text)
		assert.Equal(t, "application/json", res.ContentType)
		assert.Contains(t, string(res.RawBody), `"extra":1`)
	})

	t.Run("GenerateSpeech stream_format sse sets Accept header", func(t *testing.T) {
		var gotAccept string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAccept = r.Header.Get("Accept")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"speech.audio.delta\",\"audio\":\"AA==\"}\n\n"))
		}))
		defer srv.Close()

		ep := newBareTestEndpoint(t, srv.URL+"/v1")
		sse := "sse"
		resp, err := ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{
			Model:        "gpt-4o-mini-tts",
			Input:        "hello",
			Voice:        "alloy",
			StreamFormat: &sse,
		})
		require.NoError(t, err)
		assert.Equal(t, "text/event-stream", gotAccept)
		assert.Contains(t, string(resp.Data), "speech.audio.delta")
	})
}

func TestOpenAIImageEditMultiImageAndNewFields(t *testing.T) {
	var (
		imageFields []string
		imageNames  []string
		fields      map[string]string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imageFields = nil
		imageNames = nil
		fields = make(map[string]string)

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
			if p.FormName() == "image" || p.FormName() == "image[]" {
				imageFields = append(imageFields, p.FormName())
				imageNames = append(imageNames, p.FileName())
			} else {
				fields[p.FormName()] = string(data)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"aW1n"}]}`))
	}))
	defer srv.Close()

	ep := newBareTestEndpoint(t, srv.URL+"/v1")
	comp := int32(85)
	_, err := ep.EditImage(context.Background(), &openai.ImageEditRequest{
		Model:                "gpt-image-1.5",
		Prompt:               "combine images",
		ImageData:            []byte("img0"),
		ImageFilename:        "base.png",
		AdditionalImages:     [][]byte{[]byte("img1"), []byte("img2")},
		AdditionalImageNames: []string{"second.png"},
		Background:           stringPtr("transparent"),
		Quality:              stringPtr("high"),
		InputFidelity:        stringPtr("high"),
		OutputFormat:         stringPtr("webp"),
		OutputCompression:    &comp,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"image[]", "image[]", "image[]"}, imageFields)
	assert.Equal(t, []string{"base.png", "second.png", "image_2.png"}, imageNames)
	assert.Equal(t, "transparent", fields["background"])
	assert.Equal(t, "high", fields["quality"])
	assert.Equal(t, "high", fields["input_fidelity"])
	assert.Equal(t, "webp", fields["output_format"])
	assert.Equal(t, "85", fields["output_compression"])

	// Empty additional image fails closed.
	_, err = ep.EditImage(context.Background(), &openai.ImageEditRequest{
		Prompt:           "bad",
		ImageData:        []byte("img0"),
		AdditionalImages: [][]byte{nil},
	})
	require.ErrorContains(t, err, "additional image 0 data is required")
}

func TestOpenAIFineTuningExtendedAndDeleteModel(t *testing.T) {
	var methods []string
	var paths []string
	var queries []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		paths = append(paths, r.URL.Path)
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/events"):
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"ftevent-1","level":"info","message":"started"}],"has_more":false}`))
		case strings.HasSuffix(r.URL.Path, "/checkpoints"):
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"ftckpt-1","step_number":10}],"has_more":false}`))
		case strings.HasSuffix(r.URL.Path, "/pause"):
			_, _ = w.Write([]byte(`{"id":"ftjob-1","status":"paused"}`))
		case strings.HasSuffix(r.URL.Path, "/resume"):
			_, _ = w.Write([]byte(`{"id":"ftjob-1","status":"running"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/models/"):
			_, _ = w.Write([]byte(`{"id":"ft:gpt-5.4:org:1","object":"model","deleted":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep := newBareTestEndpoint(t, srv.URL+"/v1")
	after := "cursor-1"
	limit := int32(25)

	events, err := ep.ListFineTuningJobEvents(context.Background(), "ftjob-1", &after, &limit)
	require.NoError(t, err)
	require.Len(t, events.Data, 1)
	assert.Equal(t, "ftevent-1", events.Data[0].ID)

	ckpts, err := ep.ListFineTuningJobCheckpoints(context.Background(), "ftjob-1", &after, &limit)
	require.NoError(t, err)
	require.Len(t, ckpts.Data, 1)
	assert.Equal(t, int32(10), ckpts.Data[0].StepNumber)

	paused, err := ep.PauseFineTuningJob(context.Background(), "ftjob-1")
	require.NoError(t, err)
	assert.Equal(t, "paused", paused.Status)

	resumed, err := ep.ResumeFineTuningJob(context.Background(), "ftjob-1")
	require.NoError(t, err)
	assert.Equal(t, "running", resumed.Status)

	err = ep.DeleteModel(context.Background(), "ft:gpt-5.4:org:1")
	require.NoError(t, err)

	assert.Equal(t, []string{http.MethodGet, http.MethodGet, http.MethodPost, http.MethodPost, http.MethodDelete}, methods)
	assert.Equal(t, "/v1/fine_tuning/jobs/ftjob-1/events", paths[0])
	assert.Equal(t, "after=cursor-1&limit=25", queries[0])
	assert.Equal(t, "/v1/fine_tuning/jobs/ftjob-1/checkpoints", paths[1])
	assert.Equal(t, "/v1/fine_tuning/jobs/ftjob-1/pause", paths[2])
	assert.Equal(t, "/v1/fine_tuning/jobs/ftjob-1/resume", paths[3])
	assert.Equal(t, "/v1/models/ft:gpt-5.4:org:1", paths[4])

	// Validation errors.
	_, err = ep.ListFineTuningJobEvents(context.Background(), "../bad", nil, nil)
	require.Error(t, err)
	_, err = ep.ListFineTuningJobCheckpoints(context.Background(), "", nil, nil)
	require.Error(t, err)
	_, err = ep.PauseFineTuningJob(context.Background(), "../bad")
	require.Error(t, err)
	_, err = ep.ResumeFineTuningJob(context.Background(), "")
	require.Error(t, err)
	err = ep.DeleteModel(context.Background(), "../bad")
	require.Error(t, err)
}

func TestOpenAICompletionStream(t *testing.T) {
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/completions", r.URL.Path)
		assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
		switch mode {
		case "ok":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				": keepalive\n\n" +
					"event: message\n" +
					"data: {\"id\":\"cmpl-1\",\"object\":\"text_completion\",\"model\":\"gpt-3.5-turbo-instruct\",\"choices\":[{\"text\":\"hel\",\"index\":0}]}\n\n" +
					"data:{\"id\":\"cmpl-1\",\"object\":\"text_completion\",\"model\":\"gpt-3.5-turbo-instruct\",\"choices\":[{\"text\":\"lo\",\"index\":0,\"finish_reason\":\"stop\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
		case "inline-error":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"boom\"}}\n\n"))
		case "bad-json":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {bad\n\n"))
		case "truncated":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":[{\"text\":\"cut\"}]}\n\n"))
		case "empty":
			w.Header().Set("Content-Type", "text/event-stream")
		case "http-err":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
		}
	}))
	defer srv.Close()

	ep := newBareTestEndpoint(t, srv.URL+"/v1")
	req := &openai.LegacyCompletionRequest{Model: "gpt-3.5-turbo-instruct", Prompt: "say hi"}

	// Nil request.
	ch, errCh := ep.GenerateCompletionStream(context.Background(), nil)
	for range ch {
	}
	require.ErrorContains(t, <-errCh, "request is required")

	// Happy path.
	mode = "ok"
	ch, errCh = ep.GenerateCompletionStream(context.Background(), req)
	var out strings.Builder
	for chunk := range ch {
		for _, c := range chunk.Choices {
			out.WriteString(c.Text)
		}
	}
	require.NoError(t, <-errCh)
	assert.Equal(t, "hello", out.String())

	// Inline error frame.
	mode = "inline-error"
	ch, errCh = ep.GenerateCompletionStream(context.Background(), req)
	for range ch {
	}
	require.ErrorContains(t, <-errCh, "upstream stream error")

	// Malformed JSON frame.
	mode = "bad-json"
	ch, errCh = ep.GenerateCompletionStream(context.Background(), req)
	for range ch {
	}
	require.ErrorContains(t, <-errCh, "upstream stream decode error")

	// Truncated stream with chunk.
	mode = "truncated"
	ch, errCh = ep.GenerateCompletionStream(context.Background(), req)
	for range ch {
	}
	require.ErrorIs(t, <-errCh, provider.ErrStreamTruncated)

	// Empty stream.
	mode = "empty"
	ch, errCh = ep.GenerateCompletionStream(context.Background(), req)
	for range ch {
	}
	require.ErrorIs(t, <-errCh, provider.ErrStreamTruncated)

	// Non-2xx status.
	mode = "http-err"
	ch, errCh = ep.GenerateCompletionStream(context.Background(), req)
	for range ch {
	}
	require.ErrorContains(t, <-errCh, "quota")
}

func TestOpenAIResponsesAndRealtimeREST(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			if r.Header.Get("Accept") == "text/event-stream" {
				if r.Header.Get("OpenAI-Project") == "fail-stream" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"bad stream req"}}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("event: response.completed\ndata: {\"id\":\"resp_1\"}\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_1","status":"completed"}`))
		case "/v1/responses/compact":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_compact_1","output":[]}`))
		case "/v1/realtime/sessions":
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"sess_1"}`))
		case "/v1/realtime/calls/call_1/accept":
			assert.Equal(t, "application/sdp", r.Header.Get("Content-Type"))
			w.Header().Set("Content-Type", "application/sdp")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("v=0\r\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
		}
	}))
	defer srv.Close()

	ep := newBareTestEndpoint(t, srv.URL+"/v1")

	// CreateResponse & CompactResponse.
	_, err := ep.CreateResponse(context.Background(), nil)
	require.Error(t, err)
	body, err := ep.CreateResponse(context.Background(), []byte(`{"model":"gpt-5.4","input":"hi"}`))
	require.NoError(t, err)
	assert.Contains(t, string(body), `"resp_1"`)

	_, err = ep.CompactResponse(context.Background(), []byte("   "))
	require.Error(t, err)
	body, err = ep.CompactResponse(context.Background(), []byte(`{"model":"gpt-5.4","input":[]}`))
	require.NoError(t, err)
	assert.Contains(t, string(body), `"resp_compact_1"`)

	// CreateResponseStream happy & error.
	_, _, err = ep.CreateResponseStream(context.Background(), nil)
	require.Error(t, err)
	rc, ct, err := ep.CreateResponseStream(context.Background(), []byte(`{"model":"gpt-5.4","stream":true}`))
	require.NoError(t, err)
	assert.Equal(t, "text/event-stream", ct)
	streamBytes, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Contains(t, string(streamBytes), "response.completed")

	ep.SetProject("fail-stream")
	_, _, err = ep.CreateResponseStream(context.Background(), []byte(`{"model":"gpt-5.4","stream":true}`))
	require.Error(t, err)
	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
	ep.SetProject("")

	// ProxyRealtimeREST.
	_, _, rtSt, err := ep.ProxyRealtimeREST(context.Background(), "", "", nil)
	require.Error(t, err)
	assert.Zero(t, rtSt)
	_, _, rtSt, err = ep.ProxyRealtimeREST(context.Background(), "../escape", "", nil)
	require.Error(t, err)
	assert.Zero(t, rtSt)

	rtBody, rtCT, rtStatus, err := ep.ProxyRealtimeREST(context.Background(), "sessions", "", []byte(`{"model":"gpt-realtime"}`))
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rtStatus)
	assert.Equal(t, "application/json", rtCT)
	assert.Contains(t, string(rtBody), `"sess_1"`)

	sdpBody, sdpCT, sdpStatus, err := ep.ProxyRealtimeREST(context.Background(), "/calls/call_1/accept/", "application/sdp", []byte("v=0\r\n"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, sdpStatus)
	assert.Equal(t, "application/sdp", sdpCT)
	assert.Equal(t, "v=0\r\n", string(sdpBody))

	// Error paths for Responses, Realtime, FineTuningExtended, DeleteModel, CompletionStream.
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ep.CreateResponse(ctxCancel, []byte(`{"model":"gpt-5.4"}`))
	require.Error(t, err)
	_, _, err = ep.CreateResponseStream(ctxCancel, []byte(`{"model":"gpt-5.4"}`))
	require.Error(t, err)
	_, err = ep.CompactResponse(ctxCancel, []byte(`{"model":"gpt-5.4"}`))
	require.Error(t, err)
	_, _, rtSt, err = ep.ProxyRealtimeREST(ctxCancel, "sessions", "application/json", []byte(`{}`))
	require.Error(t, err)
	assert.Zero(t, rtSt)
	_, err = ep.ListFineTuningJobEvents(ctxCancel, "ftjob-1", nil, nil)
	require.Error(t, err)
	_, err = ep.ListFineTuningJobCheckpoints(ctxCancel, "ftjob-1", nil, nil)
	require.Error(t, err)
	_, err = ep.PauseFineTuningJob(ctxCancel, "ftjob-1")
	require.Error(t, err)
	_, err = ep.ResumeFineTuningJob(ctxCancel, "ftjob-1")
	require.Error(t, err)
	err = ep.DeleteModel(ctxCancel, "ft:model")
	require.Error(t, err)

	// Nil streamClient fallback on CreateResponseStream.
	ep.streamClient = nil
	rc2, _, err := ep.CreateResponseStream(context.Background(), []byte(`{"model":"gpt-5.4","stream":true}`))
	require.NoError(t, err)
	_ = rc2.Close()

	// HTTP non-2xx on doRawJSONPost.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"err"}}`))
	}))
	defer badSrv.Close()
	badEP := newBareTestEndpoint(t, badSrv.URL+"/v1")
	_, err = badEP.CreateResponse(context.Background(), []byte(`{"model":"gpt-5.4"}`))
	require.Error(t, err)
	chErr, eCh := badEP.GenerateCompletionStream(ctxCancel, &openai.LegacyCompletionRequest{Model: "m", Prompt: "p"})
	for range chErr {
	}
	require.Error(t, <-eCh)
}
