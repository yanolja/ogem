package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
)

func (s *ModelProxy) HandleEmbeddings(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var embeddingRequest openai.EmbeddingRequest
	if err := json.Unmarshal(bodyBytes, &embeddingRequest); err != nil {
		s.logger.Warnw("Invalid request body", "error", err, "body", string(bodyBytes))
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}

	models := strings.Split(embeddingRequest.Model, ",")
	s.logger.Infow("Received embeddings request", "models", models)

	var embeddingResponse *openai.EmbeddingResponse
	var lastError error
	lastIndex := len(models) - 1
	for index, model := range models {
		embeddingRequest.Model = strings.TrimSpace(model)
		embeddingResponse, err = s.generateEmbedding(httpRequest.Context(), &embeddingRequest, index == lastIndex)
		if err != nil {
			s.logger.Warnw("Failed to get embeddings", "error", err, "model", model)
			lastError = err
			continue
		}
		break
	}

	if embeddingResponse == nil {
		handleError(httpResponse, lastError)
		return
	}

	if err := writeJSON(httpResponse, embeddingResponse); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) generateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest, keepRetry bool) (*openai.EmbeddingResponse, error) {
	endpointProvider, endpointRegion, modelOrAlias, err := parseModelIdentifier(embeddingRequest.Model)
	if err != nil {
		s.logger.Warnw("Invalid model name", "error", err, "model", embeddingRequest.Model)
		return nil, BadRequestError{fmt.Errorf("invalid model name: %s", embeddingRequest.Model)}
	}

	if len(embeddingRequest.Input) == 0 {
		s.logger.Warn("No input provided")
		return nil, BadRequestError{fmt.Errorf("no input provided")}
	}

	// Check virtual key permissions if using virtual key authentication
	if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
		if _, err := s.authManager.ValidateKey(ctx, key.Key, embeddingRequest.Model); err != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", embeddingRequest.Model)
			return nil, BadRequestError{fmt.Errorf("key validation failed: %w", err)}
		}
	}

	endpoints, err := s.sortedEndpoints(endpointProvider, endpointRegion, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		s.logger.Warnw("Failed to select endpoint", "error", err, "provider", endpointProvider, "region", endpointRegion, "model", modelOrAlias)
		return nil, UnavailableError{fmt.Errorf("no available endpoints")}
	}

	for {
		var bestEndpoint *endpointStatus
		var shortestWaiting time.Duration
		for _, endpoint := range endpoints {
			if ctx.Err() != nil {
				s.logger.Warn("Request canceled")
				return nil, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			accepted, waiting, err := s.stateManager.Allow(
				ctx,
				endpoint.endpoint.Provider(),
				endpoint.endpoint.Region(),
				modelOrAlias,
				requestInterval(endpoint.modelStatus),
			)
			if err != nil {
				s.logger.Warnw("Failed to check rate limit", "error", err, "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias)
				return nil, InternalServerError{fmt.Errorf("rate limit check failed")}
			}
			if !accepted {
				if bestEndpoint == nil || waiting < shortestWaiting {
					bestEndpoint = endpoint
					shortestWaiting = waiting
				}
				s.logger.Infow("Rate limit exceeded", "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias, "waiting", waiting)
				continue
			}

			embeddingRequest.Model = endpoint.modelStatus.Name
			embeddingResponse, err := endpoint.endpoint.GenerateEmbedding(ctx, embeddingRequest)
			if err != nil {
				if isRateLimitError(err) {
					s.disableRateLimitedEndpoint(ctx, endpoint, modelOrAlias)
					continue
				}
				s.logger.Warnw("Failed to generate embedding", "error", err, "request", embeddingRequest, "response", embeddingResponse)
				return nil, InternalServerError{fmt.Errorf("failed to generate embedding")}
			}

			// Update virtual key usage if using virtual key authentication
			if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
				tokens := int64(embeddingResponse.Usage.TotalTokens)
				calculatedCost := cost.CalculateEmbeddingCost(embeddingRequest.Model, embeddingResponse.Usage)
				if err := s.authManager.UpdateUsage(ctx, key.Key, tokens, calculatedCost); err != nil {
					s.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", key.ID)
				}
			}

			return embeddingResponse, nil
		}
		if bestEndpoint == nil {
			if keepRetry {
				s.logger.Warnw("No available endpoints", "waiting", s.retryInterval)
				time.Sleep(s.retryInterval)
				continue
			}
			s.logger.Warn("No available endpoints")
			return nil, UnavailableError{fmt.Errorf("no available endpoints")}
		}
		time.Sleep(shortestWaiting)
	}
}

func (s *ModelProxy) HandleImages(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var imageRequest openai.ImageGenerationRequest
	if err := json.Unmarshal(bodyBytes, &imageRequest); err != nil {
		s.logger.Warnw("Invalid request body", "error", err, "body", string(bodyBytes))
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Set default model if not specified
	if imageRequest.Model == nil {
		defaultModel := "dall-e-3"
		imageRequest.Model = &defaultModel
	}

	models := strings.Split(*imageRequest.Model, ",")
	s.logger.Infow("Received image generation request", "models", models)

	var imageResponse *openai.ImageGenerationResponse
	var lastError error
	lastIndex := len(models) - 1
	for index, model := range models {
		*imageRequest.Model = strings.TrimSpace(model)
		imageResponse, err = s.generateImage(httpRequest.Context(), &imageRequest, index == lastIndex)
		if err != nil {
			s.logger.Warnw("Failed to generate image", "error", err, "model", model)
			lastError = err
			continue
		}
		break
	}

	if imageResponse == nil {
		handleError(httpResponse, lastError)
		return
	}

	if err := writeJSON(httpResponse, imageResponse); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) generateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest, keepRetry bool) (*openai.ImageGenerationResponse, error) {
	endpointProvider, endpointRegion, modelOrAlias, err := parseModelIdentifier(*imageRequest.Model)
	if err != nil {
		s.logger.Warnw("Invalid model name", "error", err, "model", *imageRequest.Model)
		return nil, BadRequestError{fmt.Errorf("invalid model name: %s", *imageRequest.Model)}
	}

	// Check virtual key permissions if using virtual key authentication
	if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
		if _, err := s.authManager.ValidateKey(ctx, key.Key, *imageRequest.Model); err != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", *imageRequest.Model)
			return nil, BadRequestError{fmt.Errorf("key validation failed: %w", err)}
		}
	}

	endpoints, err := s.sortedEndpoints(endpointProvider, endpointRegion, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		s.logger.Warnw("Failed to select endpoint", "error", err, "provider", endpointProvider, "region", endpointRegion, "model", modelOrAlias)
		return nil, UnavailableError{fmt.Errorf("no available endpoints")}
	}

	for {
		var bestEndpoint *endpointStatus
		var shortestWaiting time.Duration
		for _, endpoint := range endpoints {
			if ctx.Err() != nil {
				s.logger.Warn("Request canceled")
				return nil, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			accepted, waiting, err := s.stateManager.Allow(
				ctx,
				endpoint.endpoint.Provider(),
				endpoint.endpoint.Region(),
				modelOrAlias,
				requestInterval(endpoint.modelStatus),
			)
			if err != nil {
				s.logger.Warnw("Failed to check rate limit", "error", err, "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias)
				return nil, InternalServerError{fmt.Errorf("rate limit check failed")}
			}
			if !accepted {
				if bestEndpoint == nil || waiting < shortestWaiting {
					bestEndpoint = endpoint
					shortestWaiting = waiting
				}
				s.logger.Infow("Rate limit exceeded", "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias, "waiting", waiting)
				continue
			}

			*imageRequest.Model = endpoint.modelStatus.Name
			imageResponse, err := endpoint.endpoint.GenerateImage(ctx, imageRequest)
			if err != nil {
				if isRateLimitError(err) {
					s.disableRateLimitedEndpoint(ctx, endpoint, modelOrAlias)
					continue
				}
				s.logger.Warnw("Failed to generate image", "error", err, "request", imageRequest, "response", imageResponse)
				return nil, InternalServerError{fmt.Errorf("failed to generate image")}
			}

			// Update virtual key usage if using virtual key authentication
			if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
				numImages := len(imageResponse.Data)
				tokens := int64(numImages) // Use number of images as token count for simplicity
				calculatedCost := cost.CalculateImageCost(*imageRequest.Model, imageRequest, numImages)
				if err := s.authManager.UpdateUsage(ctx, key.Key, tokens, calculatedCost); err != nil {
					s.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", key.ID)
				}
			}

			return imageResponse, nil
		}
		if bestEndpoint == nil {
			if keepRetry {
				s.logger.Warnw("No available endpoints", "waiting", s.retryInterval)
				time.Sleep(s.retryInterval)
				continue
			}
			s.logger.Warn("No available endpoints")
			return nil, UnavailableError{fmt.Errorf("no available endpoints")}
		}
		time.Sleep(shortestWaiting)
	}
}

func (s *ModelProxy) HandleAudioTranscriptions(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body == nil {
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}
	httpRequest.Body = http.MaxBytesReader(httpResponse, httpRequest.Body, maxInferenceBodyBytes)
	defer func() { _ = httpRequest.Body.Close() }()

	// Parse multipart form with hard request body cap
	// #nosec G120 -- request body bounded by http.MaxBytesReader above
	err := httpRequest.ParseMultipartForm(maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to parse multipart form", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if httpRequest.MultipartForm != nil {
		defer func() { _ = httpRequest.MultipartForm.RemoveAll() }()
	}

	// Extract form values
	audioRequest := &openai.AudioTranscriptionRequest{
		Model: httpRequest.FormValue("model"),
	}

	if language := httpRequest.FormValue("language"); language != "" {
		audioRequest.Language = &language
	}
	if prompt := httpRequest.FormValue("prompt"); prompt != "" {
		audioRequest.Prompt = &prompt
	}
	if responseFormat := httpRequest.FormValue("response_format"); responseFormat != "" {
		audioRequest.ResponseFormat = &responseFormat
	}
	if tempStr := httpRequest.FormValue("temperature"); tempStr != "" {
		if temp, err := strconv.ParseFloat(tempStr, 32); err == nil {
			tempFloat := float32(temp)
			audioRequest.Temperature = &tempFloat
		}
	}

	// Handle file upload - for now just get the filename
	file, handler, err := httpRequest.FormFile("file")
	if err != nil {
		s.logger.Warnw("Failed to get file from form", "error", err)
		http.Error(httpResponse, "File required", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()
	audioRequest.File = handler.Filename

	// Set default model if not specified
	if audioRequest.Model == "" {
		audioRequest.Model = "whisper-1"
	}

	models := strings.Split(audioRequest.Model, ",")
	s.logger.Infow("Received audio transcription request", "models", models)

	var audioResponse *openai.AudioTranscriptionResponse
	var lastError error
	lastIndex := len(models) - 1
	for index, model := range models {
		audioRequest.Model = strings.TrimSpace(model)
		audioResponse, err = s.transcribeAudio(httpRequest.Context(), audioRequest, index == lastIndex)
		if err != nil {
			s.logger.Warnw("Failed to transcribe audio", "error", err, "model", model)
			lastError = err
			continue
		}
		break
	}

	if audioResponse == nil {
		handleError(httpResponse, lastError)
		return
	}

	if err := writeJSON(httpResponse, audioResponse); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) transcribeAudio(ctx context.Context, audioRequest *openai.AudioTranscriptionRequest, keepRetry bool) (*openai.AudioTranscriptionResponse, error) {
	endpointProvider, endpointRegion, modelOrAlias, err := parseModelIdentifier(audioRequest.Model)
	if err != nil {
		s.logger.Warnw("Invalid model name", "error", err, "model", audioRequest.Model)
		return nil, BadRequestError{fmt.Errorf("invalid model name: %s", audioRequest.Model)}
	}

	// Check virtual key permissions if using virtual key authentication
	if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
		if _, err := s.authManager.ValidateKey(ctx, key.Key, audioRequest.Model); err != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", audioRequest.Model)
			return nil, BadRequestError{fmt.Errorf("key validation failed: %w", err)}
		}
	}

	endpoints, err := s.sortedEndpoints(endpointProvider, endpointRegion, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		s.logger.Warnw("Failed to select endpoint", "error", err, "provider", endpointProvider, "region", endpointRegion, "model", modelOrAlias)
		return nil, UnavailableError{fmt.Errorf("no available endpoints")}
	}

	for {
		var bestEndpoint *endpointStatus
		var shortestWaiting time.Duration
		for _, endpoint := range endpoints {
			if ctx.Err() != nil {
				s.logger.Warn("Request canceled")
				return nil, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			accepted, waiting, err := s.stateManager.Allow(
				ctx,
				endpoint.endpoint.Provider(),
				endpoint.endpoint.Region(),
				modelOrAlias,
				requestInterval(endpoint.modelStatus),
			)
			if err != nil {
				s.logger.Warnw("Failed to check rate limit", "error", err, "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias)
				return nil, InternalServerError{fmt.Errorf("rate limit check failed")}
			}
			if !accepted {
				if bestEndpoint == nil || waiting < shortestWaiting {
					bestEndpoint = endpoint
					shortestWaiting = waiting
				}
				s.logger.Infow("Rate limit exceeded", "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias, "waiting", waiting)
				continue
			}

			audioRequest.Model = endpoint.modelStatus.Name
			audioResponse, err := endpoint.endpoint.TranscribeAudio(ctx, audioRequest)
			if err != nil {
				if isRateLimitError(err) {
					s.disableRateLimitedEndpoint(ctx, endpoint, modelOrAlias)
					continue
				}
				s.logger.Warnw("Failed to transcribe audio", "error", err, "request", audioRequest, "response", audioResponse)
				return nil, InternalServerError{fmt.Errorf("failed to transcribe audio")}
			}

			// Update virtual key usage if using virtual key authentication
			if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
				tokens := int64(100) // Approximate token usage for audio transcription
				calculatedCost := cost.CalculateChatCost(audioRequest.Model, openai.Usage{PromptTokens: clampInt32(tokens)})
				if err := s.authManager.UpdateUsage(ctx, key.Key, tokens, calculatedCost); err != nil {
					s.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", key.ID)
				}
			}

			return audioResponse, nil
		}
		if bestEndpoint == nil {
			if keepRetry {
				s.logger.Warnw("No available endpoints", "waiting", s.retryInterval)
				time.Sleep(s.retryInterval)
				continue
			}
			s.logger.Warn("No available endpoints")
			return nil, UnavailableError{fmt.Errorf("no available endpoints")}
		}
		time.Sleep(shortestWaiting)
	}
}

func (s *ModelProxy) HandleAudioTranslations(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body == nil {
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}
	httpRequest.Body = http.MaxBytesReader(httpResponse, httpRequest.Body, maxInferenceBodyBytes)
	defer func() { _ = httpRequest.Body.Close() }()

	// Parse multipart form with hard request body cap
	// #nosec G120 -- request body bounded by http.MaxBytesReader above
	err := httpRequest.ParseMultipartForm(maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to parse multipart form", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if httpRequest.MultipartForm != nil {
		defer func() { _ = httpRequest.MultipartForm.RemoveAll() }()
	}

	// Extract form values
	audioRequest := &openai.AudioTranslationRequest{
		Model: httpRequest.FormValue("model"),
	}

	if prompt := httpRequest.FormValue("prompt"); prompt != "" {
		audioRequest.Prompt = &prompt
	}
	if responseFormat := httpRequest.FormValue("response_format"); responseFormat != "" {
		audioRequest.ResponseFormat = &responseFormat
	}
	if tempStr := httpRequest.FormValue("temperature"); tempStr != "" {
		if temp, err := strconv.ParseFloat(tempStr, 32); err == nil {
			tempFloat := float32(temp)
			audioRequest.Temperature = &tempFloat
		}
	}

	// Handle file upload - for now just get the filename
	file, handler, err := httpRequest.FormFile("file")
	if err != nil {
		s.logger.Warnw("Failed to get file from form", "error", err)
		http.Error(httpResponse, "File required", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()
	audioRequest.File = handler.Filename

	// Set default model if not specified
	if audioRequest.Model == "" {
		audioRequest.Model = "whisper-1"
	}

	models := strings.Split(audioRequest.Model, ",")
	s.logger.Infow("Received audio translation request", "models", models)

	var audioResponse *openai.AudioTranslationResponse
	var lastError error
	lastIndex := len(models) - 1
	for index, model := range models {
		audioRequest.Model = strings.TrimSpace(model)
		audioResponse, err = s.translateAudio(httpRequest.Context(), audioRequest, index == lastIndex)
		if err != nil {
			s.logger.Warnw("Failed to translate audio", "error", err, "model", model)
			lastError = err
			continue
		}
		break
	}

	if audioResponse == nil {
		handleError(httpResponse, lastError)
		return
	}

	if err := writeJSON(httpResponse, audioResponse); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) translateAudio(ctx context.Context, audioRequest *openai.AudioTranslationRequest, keepRetry bool) (*openai.AudioTranslationResponse, error) {
	endpointProvider, endpointRegion, modelOrAlias, err := parseModelIdentifier(audioRequest.Model)
	if err != nil {
		s.logger.Warnw("Invalid model name", "error", err, "model", audioRequest.Model)
		return nil, BadRequestError{fmt.Errorf("invalid model name: %s", audioRequest.Model)}
	}

	// Check virtual key permissions if using virtual key authentication
	if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
		if _, err := s.authManager.ValidateKey(ctx, key.Key, audioRequest.Model); err != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", audioRequest.Model)
			return nil, BadRequestError{fmt.Errorf("key validation failed: %w", err)}
		}
	}

	endpoints, err := s.sortedEndpoints(endpointProvider, endpointRegion, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		s.logger.Warnw("Failed to select endpoint", "error", err, "provider", endpointProvider, "region", endpointRegion, "model", modelOrAlias)
		return nil, UnavailableError{fmt.Errorf("no available endpoints")}
	}

	for {
		var bestEndpoint *endpointStatus
		var shortestWaiting time.Duration
		for _, endpoint := range endpoints {
			if ctx.Err() != nil {
				s.logger.Warn("Request canceled")
				return nil, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			accepted, waiting, err := s.stateManager.Allow(
				ctx,
				endpoint.endpoint.Provider(),
				endpoint.endpoint.Region(),
				modelOrAlias,
				requestInterval(endpoint.modelStatus),
			)
			if err != nil {
				s.logger.Warnw("Failed to check rate limit", "error", err, "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias)
				return nil, InternalServerError{fmt.Errorf("rate limit check failed")}
			}
			if !accepted {
				if bestEndpoint == nil || waiting < shortestWaiting {
					bestEndpoint = endpoint
					shortestWaiting = waiting
				}
				s.logger.Infow("Rate limit exceeded", "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias, "waiting", waiting)
				continue
			}

			audioRequest.Model = endpoint.modelStatus.Name
			audioResponse, err := endpoint.endpoint.TranslateAudio(ctx, audioRequest)
			if err != nil {
				if isRateLimitError(err) {
					s.disableRateLimitedEndpoint(ctx, endpoint, modelOrAlias)
					continue
				}
				s.logger.Warnw("Failed to translate audio", "error", err, "request", audioRequest, "response", audioResponse)
				return nil, InternalServerError{fmt.Errorf("failed to translate audio")}
			}

			// Update virtual key usage if using virtual key authentication
			if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
				tokens := int64(100) // Approximate token usage for audio translation
				calculatedCost := cost.CalculateChatCost(audioRequest.Model, openai.Usage{PromptTokens: clampInt32(tokens)})
				if err := s.authManager.UpdateUsage(ctx, key.Key, tokens, calculatedCost); err != nil {
					s.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", key.ID)
				}
			}

			return audioResponse, nil
		}
		if bestEndpoint == nil {
			if keepRetry {
				s.logger.Warnw("No available endpoints", "waiting", s.retryInterval)
				time.Sleep(s.retryInterval)
				continue
			}
			s.logger.Warn("No available endpoints")
			return nil, UnavailableError{fmt.Errorf("no available endpoints")}
		}
		time.Sleep(shortestWaiting)
	}
}

func (s *ModelProxy) HandleAudioSpeech(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var speechRequest openai.TextToSpeechRequest
	if err := json.Unmarshal(bodyBytes, &speechRequest); err != nil {
		s.logger.Warnw("Invalid request body", "error", err, "body", string(bodyBytes))
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Set default model if not specified
	if speechRequest.Model == "" {
		speechRequest.Model = "tts-1"
	}

	models := strings.Split(speechRequest.Model, ",")
	s.logger.Infow("Received speech generation request", "models", models)

	var speechResponse *openai.TextToSpeechResponse
	var lastError error
	lastIndex := len(models) - 1
	for index, model := range models {
		speechRequest.Model = strings.TrimSpace(model)
		speechResponse, err = s.generateSpeech(httpRequest.Context(), &speechRequest, index == lastIndex)
		if err != nil {
			s.logger.Warnw("Failed to generate speech", "error", err, "model", model)
			lastError = err
			continue
		}
		break
	}

	if speechResponse == nil {
		handleError(httpResponse, lastError)
		return
	}

	// Return raw audio data
	httpResponse.Header().Set("Content-Type", "audio/mpeg")
	if _, err := httpResponse.Write(speechResponse.Data); err != nil {
		s.logger.Warnw("Failed to write speech response", "error", err)
	}
}

func (s *ModelProxy) generateSpeech(ctx context.Context, speechRequest *openai.TextToSpeechRequest, keepRetry bool) (*openai.TextToSpeechResponse, error) {
	endpointProvider, endpointRegion, modelOrAlias, err := parseModelIdentifier(speechRequest.Model)
	if err != nil {
		s.logger.Warnw("Invalid model name", "error", err, "model", speechRequest.Model)
		return nil, BadRequestError{fmt.Errorf("invalid model name: %s", speechRequest.Model)}
	}

	// Check virtual key permissions if using virtual key authentication
	if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
		if _, err := s.authManager.ValidateKey(ctx, key.Key, speechRequest.Model); err != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", speechRequest.Model)
			return nil, BadRequestError{fmt.Errorf("key validation failed: %w", err)}
		}
	}

	endpoints, err := s.sortedEndpoints(endpointProvider, endpointRegion, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		s.logger.Warnw("Failed to select endpoint", "error", err, "provider", endpointProvider, "region", endpointRegion, "model", modelOrAlias)
		return nil, UnavailableError{fmt.Errorf("no available endpoints")}
	}

	for {
		var bestEndpoint *endpointStatus
		var shortestWaiting time.Duration
		for _, endpoint := range endpoints {
			if ctx.Err() != nil {
				s.logger.Warn("Request canceled")
				return nil, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			accepted, waiting, err := s.stateManager.Allow(
				ctx,
				endpoint.endpoint.Provider(),
				endpoint.endpoint.Region(),
				modelOrAlias,
				requestInterval(endpoint.modelStatus),
			)
			if err != nil {
				s.logger.Warnw("Failed to check rate limit", "error", err, "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias)
				return nil, InternalServerError{fmt.Errorf("rate limit check failed")}
			}
			if !accepted {
				if bestEndpoint == nil || waiting < shortestWaiting {
					bestEndpoint = endpoint
					shortestWaiting = waiting
				}
				s.logger.Infow("Rate limit exceeded", "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias, "waiting", waiting)
				continue
			}

			speechRequest.Model = endpoint.modelStatus.Name
			speechResponse, err := endpoint.endpoint.GenerateSpeech(ctx, speechRequest)
			if err != nil {
				if isRateLimitError(err) {
					s.disableRateLimitedEndpoint(ctx, endpoint, modelOrAlias)
					continue
				}
				s.logger.Warnw("Failed to generate speech", "error", err, "request", speechRequest, "response", speechResponse)
				return nil, InternalServerError{fmt.Errorf("failed to generate speech")}
			}

			// Update virtual key usage if using virtual key authentication
			if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
				// Estimate token usage based on input text length
				inputLength := len(speechRequest.Input)
				tokens := int64(inputLength) // Approximate token usage
				calculatedCost := cost.CalculateChatCost(speechRequest.Model, openai.Usage{PromptTokens: clampInt32(tokens)})
				if err := s.authManager.UpdateUsage(ctx, key.Key, tokens, calculatedCost); err != nil {
					s.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", key.ID)
				}
			}

			return speechResponse, nil
		}
		if bestEndpoint == nil {
			if keepRetry {
				s.logger.Warnw("No available endpoints", "waiting", s.retryInterval)
				time.Sleep(s.retryInterval)
				continue
			}
			s.logger.Warn("No available endpoints")
			return nil, UnavailableError{fmt.Errorf("no available endpoints")}
		}
		time.Sleep(shortestWaiting)
	}
}

func (s *ModelProxy) HandleModerations(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var moderationRequest openai.ModerationRequest
	if err := json.Unmarshal(bodyBytes, &moderationRequest); err != nil {
		s.logger.Warnw("Invalid request body", "error", err, "body", string(bodyBytes))
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Set default model if not specified
	if moderationRequest.Model == nil {
		defaultModel := "text-moderation-latest"
		moderationRequest.Model = &defaultModel
	}

	models := strings.Split(*moderationRequest.Model, ",")
	s.logger.Infow("Received moderation request", "models", models)

	var moderationResponse *openai.ModerationResponse
	var lastError error
	lastIndex := len(models) - 1
	for index, model := range models {
		*moderationRequest.Model = strings.TrimSpace(model)
		moderationResponse, err = s.moderateContent(httpRequest.Context(), &moderationRequest, index == lastIndex)
		if err != nil {
			s.logger.Warnw("Failed to moderate content", "error", err, "model", model)
			lastError = err
			continue
		}
		break
	}

	if moderationResponse == nil {
		handleError(httpResponse, lastError)
		return
	}

	if err := writeJSON(httpResponse, moderationResponse); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) moderateContent(ctx context.Context, moderationRequest *openai.ModerationRequest, keepRetry bool) (*openai.ModerationResponse, error) {
	endpointProvider, endpointRegion, modelOrAlias, err := parseModelIdentifier(*moderationRequest.Model)
	if err != nil {
		s.logger.Warnw("Invalid model name", "error", err, "model", *moderationRequest.Model)
		return nil, BadRequestError{fmt.Errorf("invalid model name: %s", *moderationRequest.Model)}
	}

	// Check virtual key permissions if using virtual key authentication
	if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
		if _, err := s.authManager.ValidateKey(ctx, key.Key, *moderationRequest.Model); err != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", *moderationRequest.Model)
			return nil, BadRequestError{fmt.Errorf("key validation failed: %w", err)}
		}
	}

	endpoints, err := s.sortedEndpoints(endpointProvider, endpointRegion, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		s.logger.Warnw("Failed to select endpoint", "error", err, "provider", endpointProvider, "region", endpointRegion, "model", modelOrAlias)
		return nil, UnavailableError{fmt.Errorf("no available endpoints")}
	}

	for {
		var bestEndpoint *endpointStatus
		var shortestWaiting time.Duration
		for _, endpoint := range endpoints {
			if ctx.Err() != nil {
				s.logger.Warn("Request canceled")
				return nil, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			accepted, waiting, err := s.stateManager.Allow(
				ctx,
				endpoint.endpoint.Provider(),
				endpoint.endpoint.Region(),
				modelOrAlias,
				requestInterval(endpoint.modelStatus),
			)
			if err != nil {
				s.logger.Warnw("Failed to check rate limit", "error", err, "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias)
				return nil, InternalServerError{fmt.Errorf("rate limit check failed")}
			}
			if !accepted {
				if bestEndpoint == nil || waiting < shortestWaiting {
					bestEndpoint = endpoint
					shortestWaiting = waiting
				}
				s.logger.Infow("Rate limit exceeded", "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias, "waiting", waiting)
				continue
			}

			*moderationRequest.Model = endpoint.modelStatus.Name
			moderationResponse, err := endpoint.endpoint.ModerateContent(ctx, moderationRequest)
			if err != nil {
				if isRateLimitError(err) {
					s.disableRateLimitedEndpoint(ctx, endpoint, modelOrAlias)
					continue
				}
				s.logger.Warnw("Failed to moderate content", "error", err, "request", moderationRequest, "response", moderationResponse)
				return nil, InternalServerError{fmt.Errorf("failed to moderate content")}
			}

			// Update virtual key usage if using virtual key authentication
			if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
				// Estimate token usage based on input text length
				totalInputLength := 0
				for _, input := range moderationRequest.Input {
					totalInputLength += len(input)
				}
				tokens := int64(totalInputLength / 4) // Rough token estimate (4 chars per token)
				calculatedCost := cost.CalculateChatCost(*moderationRequest.Model, openai.Usage{PromptTokens: clampInt32(tokens)})
				if err := s.authManager.UpdateUsage(ctx, key.Key, tokens, calculatedCost); err != nil {
					s.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", key.ID)
				}
			}

			return moderationResponse, nil
		}
		if bestEndpoint == nil {
			if keepRetry {
				s.logger.Warnw("No available endpoints", "waiting", s.retryInterval)
				time.Sleep(s.retryInterval)
				continue
			}
			s.logger.Warn("No available endpoints")
			return nil, UnavailableError{fmt.Errorf("no available endpoints")}
		}
		time.Sleep(shortestWaiting)
	}
}

func (s *ModelProxy) HandleCostEstimate(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxEstimateBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var costRequest cost.CostEstimateRequest
	if err := json.Unmarshal(bodyBytes, &costRequest); err != nil {
		s.logger.Warnw("Invalid request body", "error", err, "body", string(bodyBytes))
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}

	if costRequest.Model == "" {
		http.Error(httpResponse, "Model is required", http.StatusBadRequest)
		return
	}

	costResponse, err := cost.EstimateCost(costRequest)
	if err != nil {
		s.logger.Warnw("Failed to estimate cost", "error", err, "model", costRequest.Model)
		http.Error(httpResponse, fmt.Sprintf("Failed to estimate cost: %v", err), http.StatusBadRequest)
		return
	}

	if err := writeJSON(httpResponse, costResponse); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}
