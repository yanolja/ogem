package server

import (
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
)

func (s *ModelProxy) generateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, executionMeta, error) {
	reqStart := time.Now()
	if embeddingRequest == nil || !embeddingRequest.HasInput() {
		return nil, executionMeta{}, BadRequestError{fmt.Errorf("no input provided")}
	}
	if strings.TrimSpace(embeddingRequest.Model) == "" {
		return nil, executionMeta{}, BadRequestError{fmt.Errorf("model is required")}
	}
	if embeddingRequest.EncodingFormat != nil {
		switch strings.ToLower(strings.TrimSpace(*embeddingRequest.EncodingFormat)) {
		case "", "float", "base64":
		default:
			return nil, executionMeta{}, BadRequestError{fmt.Errorf("unsupported encoding_format: must be float or base64")}
		}
	}

	estTokens := 0
	for _, item := range embeddingRequest.Input {
		estTokens += protocol.EstimateTextTokens(item)
	}
	estTokens += embeddingRequest.TokenInputCount()
	resolvedRawModel := s.resolveModelAlias(strings.TrimSpace(embeddingRequest.Model))

	cacheMgr := s.getCacheManager()
	tenantID := cacheTenantPrefix(ctx)
	if cacheMgr != nil {
		if err := s.validateVirtualKeyForModel(ctx, resolvedRawModel); err != nil {
			return nil, executionMeta{Model: resolvedRawModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, err
		}
		if err := s.admitTenantRequest(ctx, resolvedRawModel, 0, 0); err != nil {
			return nil, executionMeta{Model: resolvedRawModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, err
		}
		if cached, hit, err := cacheMgr.GetEmbedding(ctx, embeddingRequest, tenantID); err == nil && hit && cached != nil {
			hitLease, admitErr := s.admitAndReserveInference(ctx, "/v1/embeddings", resolvedRawModel, 0)
			if admitErr != nil {
				return nil, executionMeta{Model: resolvedRawModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, admitErr
			}
			s.totalRequests.Add(1)
			meta := executionMeta{
				Provider:       "cache",
				Region:         "local",
				Model:          resolvedRawModel,
				RequestedModel: embeddingRequest.Model,
				TotalLatency:   time.Since(reqStart),
				CostUSD:        0,
				Cache:          cacheStatusHit,
			}
			hitLease.Settle(resolvedRawModel, 0, 0)
			s.recordInferenceOutcome(ctx, "/v1/embeddings", http.MethodPost, http.StatusOK, meta, "")
			return cached, meta, nil
		}
	}

	resp, meta, err := executeModelOperation(ctx, s, modelExecOptions[*openai.EmbeddingResponse]{
		EndpointPath:    "/v1/embeddings",
		RawModel:        resolvedRawModel,
		EstimatedTokens: estTokens,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.EmbeddingResponse], error) {
			reqCopy := *embeddingRequest
			reqCopy.Model = resolvedModel
			resp, callErr := ep.endpoint.GenerateEmbedding(withOpenRouterAttribution(callCtx, ep), &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.EmbeddingResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.EmbeddingResponse]{}, fmt.Errorf("empty embedding response")
			}
			totalTokens := int64(resp.Usage.TotalTokens)
			if totalTokens == 0 {
				totalTokens = int64(resp.Usage.PromptTokens)
			}
			calcCost := cost.CalculateEmbeddingCostForProvider(ep.endpoint.Provider(), resolvedModel, resp.Usage)
			return endpointCallResult[*openai.EmbeddingResponse]{
				Value:       resp,
				InputTokens: int64(resp.Usage.PromptTokens),
				TotalTokens: totalTokens,
				CostUSD:     calcCost,
			}, nil
		},
	})
	if err != nil {
		return nil, meta, err
	}
	if cacheMgr != nil && resp != nil {
		meta.Cache = cacheStatusMiss
		cacheCtx, cacheCancel := context.WithTimeout(
			auth.WithIdentity(context.Background(), auth.IdentityFromContext(ctx)),
			cacheStoreTimeout,
		)
		if storeErr := cacheMgr.SetEmbedding(cacheCtx, embeddingRequest, resp, tenantID, 0); storeErr != nil && s.logger != nil {
			s.logger.Warnw("Failed to store embedding in cache", "error", storeErr)
		}
		cacheCancel()
	}
	return resp, meta, nil
}

func (s *ModelProxy) HandleEmbeddings(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	reqStart := time.Now()
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read embeddings request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var embeddingRequest openai.EmbeddingRequest
	if err := json.Unmarshal(bodyBytes, &embeddingRequest); err != nil {
		s.logger.Warnw("Invalid embeddings request JSON", "reason", classifyDecodeError(err))
		s.spoolRequestError(httpRequest, bodyBytes, "", "", http.StatusBadRequest, time.Since(reqStart), err.Error())
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if !embeddingRequest.HasInput() {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_input", "No input provided")
		return
	}
	if strings.TrimSpace(embeddingRequest.Model) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}
	if embeddingRequest.EncodingFormat != nil {
		switch strings.ToLower(strings.TrimSpace(*embeddingRequest.EncodingFormat)) {
		case "", "float", "base64":
		default:
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_encoding_format", "Unsupported encoding_format: must be float or base64")
			return
		}
	}

	embeddingResponse, meta, err := s.generateEmbedding(httpRequest.Context(), &embeddingRequest)
	if err != nil {
		ce := classifyError(err)
		s.spoolRequestError(httpRequest, bodyBytes, meta.Provider, embeddingRequest.Model, ce.status, time.Since(reqStart), err.Error())
		handleError(httpResponse, err)
		return
	}

	if embeddingRequest.EncodingFormat != nil && strings.TrimSpace(*embeddingRequest.EncodingFormat) != "" {
		embeddingResponse.ApplyEncodingFormat(*embeddingRequest.EncodingFormat)
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, embeddingResponse); err != nil {
		s.logger.Errorw("Failed to encode embeddings response", "error", err)
	}
}

func (s *ModelProxy) generateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, executionMeta, error) {
	if imageRequest == nil {
		return nil, executionMeta{}, BadRequestError{fmt.Errorf("image request is required")}
	}
	reqCopyBase := *imageRequest
	if reqCopyBase.Model == nil || strings.TrimSpace(*reqCopyBase.Model) == "" {
		defaultModel := "gpt-image-1.5"
		reqCopyBase.Model = &defaultModel
	}
	resolvedRawModel := s.resolveModelAlias(strings.TrimSpace(*reqCopyBase.Model))

	return executeModelOperation(ctx, s, modelExecOptions[*openai.ImageGenerationResponse]{
		EndpointPath:    "/v1/images/generations",
		RawModel:        resolvedRawModel,
		EstimatedTokens: protocol.EstimateTextTokens(reqCopyBase.Prompt),
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.ImageGenerationResponse], error) {
			reqCopy := reqCopyBase
			modelCopy := resolvedModel
			reqCopy.Model = &modelCopy
			resp, callErr := ep.endpoint.GenerateImage(withOpenRouterAttribution(callCtx, ep), &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.ImageGenerationResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.ImageGenerationResponse]{}, fmt.Errorf("empty image generation response")
			}
			numImages := len(resp.Data)
			calcCost := cost.CalculateImageCost(resolvedModel, &reqCopy, numImages)
			return endpointCallResult[*openai.ImageGenerationResponse]{
				Value:       resp,
				TotalTokens: int64(numImages),
				CostUSD:     calcCost,
			}, nil
		},
	})
}

func (s *ModelProxy) HandleImages(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read images request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var imageRequest openai.ImageGenerationRequest
	if err := json.Unmarshal(bodyBytes, &imageRequest); err != nil {
		s.logger.Warnw("Invalid images request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	imageResponse, meta, err := s.generateImage(httpRequest.Context(), &imageRequest)
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, imageResponse); err != nil {
		s.logger.Errorw("Failed to encode image generation response", "error", err)
	}
}

// HandleImageEdits implements POST /v1/images/edits accepting bounded multipart
// uploads with real image bytes and optional mask bytes, dispatching to endpoints
// implementing provider.ImageEditEndpoint.
func (s *ModelProxy) HandleImageEdits(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request body")
		return
	}
	defer func() { _ = httpRequest.Body.Close() }()

	if err := parseBoundedMultipartForm(httpResponse, httpRequest, maxUploadBodyBytes); err != nil {
		s.logger.Warnw("Failed to parse image edits multipart form", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if httpRequest.MultipartForm != nil {
		defer func() { _ = httpRequest.MultipartForm.RemoveAll() }()
	}

	prompt := strings.TrimSpace(httpRequest.FormValue("prompt"))
	if prompt == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_prompt", "Prompt is required")
		return
	}

	var imageHeaders []*multipart.FileHeader
	if httpRequest.MultipartForm != nil {
		imageHeaders = append(imageHeaders, httpRequest.MultipartForm.File["image"]...)
		imageHeaders = append(imageHeaders, httpRequest.MultipartForm.File["image[]"]...)
	}
	if len(imageHeaders) == 0 {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_image", "Image file is required")
		return
	}

	var (
		primaryData     []byte
		primaryName     string
		additionalData  [][]byte
		additionalNames []string
		totalImageBytes int64
	)
	for idx, fh := range imageHeaders {
		f, openErr := fh.Open()
		if openErr != nil {
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_image", "Failed to open image file")
			return
		}
		data, tooLarge, readErr := readBoundedAudioUpload(f)
		_ = f.Close()
		if readErr != nil {
			writeBodyReadError(httpResponse, readErr)
			return
		}
		totalImageBytes += int64(len(data))
		if tooLarge || totalImageBytes > maxUploadBodyBytes {
			protocol.WriteOpenAIError(httpResponse, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Image file exceeds maximum allowed size")
			return
		}
		if len(data) == 0 {
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "empty_image", "Image file must not be empty")
			return
		}
		if idx == 0 {
			primaryData = data
			primaryName = fh.Filename
		} else {
			additionalData = append(additionalData, data)
			additionalNames = append(additionalNames, fh.Filename)
		}
	}

	editReq := &openai.ImageEditRequest{
		Model:                strings.TrimSpace(httpRequest.FormValue("model")),
		Prompt:               prompt,
		ImageData:            primaryData,
		ImageFilename:        primaryName,
		AdditionalImages:     additionalData,
		AdditionalImageNames: additionalNames,
	}
	if editReq.Model == "" {
		editReq.Model = "gpt-image-1.5"
	}

	if maskFile, maskHeader, maskErr := httpRequest.FormFile("mask"); maskErr == nil {
		defer func() { _ = maskFile.Close() }()
		maskData, maskTooLarge, readErr := readBoundedAudioUpload(maskFile)
		if readErr != nil {
			writeBodyReadError(httpResponse, readErr)
			return
		}
		if maskTooLarge {
			protocol.WriteOpenAIError(httpResponse, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Mask file exceeds maximum allowed size")
			return
		}
		if len(maskData) > 0 {
			editReq.MaskData = maskData
			editReq.MaskFilename = maskHeader.Filename
		}
	}

	if nStr := strings.TrimSpace(httpRequest.FormValue("n")); nStr != "" {
		nParsed, parseErr := strconv.ParseInt(nStr, 10, 32)
		if parseErr != nil || nParsed <= 0 {
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_n", "Parameter 'n' must be a positive integer")
			return
		}
		nVal := int32(nParsed)
		editReq.N = &nVal
	}
	if size := strings.TrimSpace(httpRequest.FormValue("size")); size != "" {
		editReq.Size = &size
	}
	if respFmt := strings.TrimSpace(httpRequest.FormValue("response_format")); respFmt != "" {
		editReq.ResponseFormat = &respFmt
	}
	if user := strings.TrimSpace(httpRequest.FormValue("user")); user != "" {
		editReq.User = &user
	}
	if background := strings.TrimSpace(httpRequest.FormValue("background")); background != "" {
		editReq.Background = &background
	}
	if quality := strings.TrimSpace(httpRequest.FormValue("quality")); quality != "" {
		editReq.Quality = &quality
	}
	if fidelity := strings.TrimSpace(httpRequest.FormValue("input_fidelity")); fidelity != "" {
		editReq.InputFidelity = &fidelity
	}
	if outFmt := strings.TrimSpace(httpRequest.FormValue("output_format")); outFmt != "" {
		editReq.OutputFormat = &outFmt
	}
	if compStr := strings.TrimSpace(httpRequest.FormValue("output_compression")); compStr != "" {
		compParsed, parseErr := strconv.ParseInt(compStr, 10, 32)
		if parseErr != nil || compParsed < 0 || compParsed > 100 {
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_output_compression", "Parameter 'output_compression' must be an integer between 0 and 100")
			return
		}
		compVal := int32(compParsed)
		editReq.OutputCompression = &compVal
	}

	imageResponse, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.ImageGenerationResponse]{
		EndpointPath:    "/v1/images/edits",
		RawModel:        editReq.Model,
		EstimatedTokens: protocol.EstimateTextTokens(editReq.Prompt),
		FilterEndpoint: func(ep *endpointStatus) bool {
			_, ok := unwrapEndpoint(ep.endpoint).(provider.ImageEditEndpoint)
			return ok
		},
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.ImageGenerationResponse], error) {
			editEP, ok := unwrapEndpoint(ep.endpoint).(provider.ImageEditEndpoint)
			if !ok {
				return endpointCallResult[*openai.ImageGenerationResponse]{}, fmt.Errorf("endpoint does not support image edits")
			}
			reqCopy := *editReq
			reqCopy.Model = resolvedModel
			resp, callErr := editEP.EditImage(callCtx, &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.ImageGenerationResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.ImageGenerationResponse]{}, fmt.Errorf("empty image edit response")
			}
			numImages := len(resp.Data)
			calcCost := cost.CalculateImageCost(resolvedModel, &openai.ImageGenerationRequest{
				N:    reqCopy.N,
				Size: reqCopy.Size,
			}, numImages)
			return endpointCallResult[*openai.ImageGenerationResponse]{
				Value:       resp,
				TotalTokens: int64(numImages),
				CostUSD:     calcCost,
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, imageResponse); err != nil {
		s.logger.Errorw("Failed to encode image edit response", "error", err)
	}
}

// readBoundedAudioUpload reads an uploaded multipart audio file safely within maxInferenceBodyBytes.
func readBoundedAudioUpload(file io.Reader) ([]byte, bool, error) {
	data, err := io.ReadAll(io.LimitReader(file, maxInferenceBodyBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxInferenceBodyBytes {
		return nil, true, nil
	}
	return data, false, nil
}

func collectFormValues(form *multipart.Form, keys ...string) []string {
	if form == nil {
		return nil
	}
	var out []string
	for _, key := range keys {
		for _, v := range form.Value[key] {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func defaultAudioResponseContentType(responseFormat *string) string {
	if responseFormat != nil {
		switch strings.ToLower(strings.TrimSpace(*responseFormat)) {
		case "vtt":
			return "text/vtt; charset=utf-8"
		case "text", "srt":
			return "text/plain; charset=utf-8"
		}
	}
	return "application/json"
}

func (s *ModelProxy) HandleAudioTranscriptions(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request body")
		return
	}
	defer func() { _ = httpRequest.Body.Close() }()

	if err := parseBoundedMultipartForm(httpResponse, httpRequest, maxInferenceBodyBytes); err != nil {
		s.logger.Warnw("Failed to parse audio transcription multipart form", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if httpRequest.MultipartForm != nil {
		defer func() { _ = httpRequest.MultipartForm.RemoveAll() }()
	}

	audioRequest := &openai.AudioTranscriptionRequest{
		Model:                  strings.TrimSpace(httpRequest.FormValue("model")),
		TimestampGranularities: collectFormValues(httpRequest.MultipartForm, "timestamp_granularities[]", "timestamp_granularities"),
		Include:                collectFormValues(httpRequest.MultipartForm, "include[]", "include"),
		ChunkingStrategy:       strings.TrimSpace(httpRequest.FormValue("chunking_strategy")),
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

	file, handler, err := httpRequest.FormFile("file")
	if err != nil {
		s.logger.Warnw("Missing audio file in transcription request", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_file", "File required")
		return
	}
	defer func() { _ = file.Close() }()

	audioData, tooLarge, err := readBoundedAudioUpload(file)
	if err != nil {
		s.logger.Warnw("Failed to read audio transcription upload", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if tooLarge {
		protocol.WriteOpenAIError(httpResponse, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Audio file exceeds maximum allowed size")
		return
	}
	if len(audioData) == 0 {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "empty_file", "Audio file must not be empty")
		return
	}

	audioRequest.File = handler.Filename
	audioRequest.Filename = handler.Filename
	audioRequest.AudioData = audioData
	audioRequest.ContentType = handler.Header.Get("Content-Type")

	if audioRequest.Model == "" {
		audioRequest.Model = "whisper-1"
	}

	audioResponse, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.AudioTranscriptionResponse]{
		EndpointPath:    "/v1/audio/transcriptions",
		RawModel:        audioRequest.Model,
		EstimatedTokens: 100,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.AudioTranscriptionResponse], error) {
			reqCopy := *audioRequest
			reqCopy.Model = resolvedModel
			resp, callErr := ep.endpoint.TranscribeAudio(callCtx, &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.AudioTranscriptionResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.AudioTranscriptionResponse]{}, fmt.Errorf("empty transcription response")
			}
			estMinutes := max(float64(len(reqCopy.AudioData))/(16000.0*60.0), 0.1)
			calcCost := cost.CalculateAudioCost(ep.endpoint.Provider(), resolvedModel, estMinutes, 0)
			tokens := int64(max(protocol.EstimateTextTokens(resp.Text), 1))
			return endpointCallResult[*openai.AudioTranscriptionResponse]{
				Value:        resp,
				OutputTokens: tokens,
				TotalTokens:  tokens,
				CostUSD:      calcCost,
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if len(audioResponse.RawBody) > 0 {
		ct := strings.TrimSpace(audioResponse.ContentType)
		if ct == "" {
			ct = defaultAudioResponseContentType(audioRequest.ResponseFormat)
		}
		httpResponse.Header().Set("Content-Type", ct)
		// #nosec G705 -- upstream audio transcription payload with explicit Content-Type and nosniff
		if _, err := httpResponse.Write(audioResponse.RawBody); err != nil {
			s.logger.Warnw("Failed to write raw transcription response", "error", err)
		}
		return
	}
	if err := writeJSON(httpResponse, audioResponse); err != nil {
		s.logger.Errorw("Failed to encode transcription response", "error", err)
	}
}

func (s *ModelProxy) HandleAudioTranslations(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request body")
		return
	}
	defer func() { _ = httpRequest.Body.Close() }()

	if err := parseBoundedMultipartForm(httpResponse, httpRequest, maxInferenceBodyBytes); err != nil {
		s.logger.Warnw("Failed to parse audio translation multipart form", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if httpRequest.MultipartForm != nil {
		defer func() { _ = httpRequest.MultipartForm.RemoveAll() }()
	}

	audioRequest := &openai.AudioTranslationRequest{
		Model: strings.TrimSpace(httpRequest.FormValue("model")),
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

	file, handler, err := httpRequest.FormFile("file")
	if err != nil {
		s.logger.Warnw("Missing audio file in translation request", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_file", "File required")
		return
	}
	defer func() { _ = file.Close() }()

	audioData, tooLarge, err := readBoundedAudioUpload(file)
	if err != nil {
		s.logger.Warnw("Failed to read audio translation upload", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if tooLarge {
		protocol.WriteOpenAIError(httpResponse, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Audio file exceeds maximum allowed size")
		return
	}
	if len(audioData) == 0 {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "empty_file", "Audio file must not be empty")
		return
	}

	audioRequest.File = handler.Filename
	audioRequest.Filename = handler.Filename
	audioRequest.AudioData = audioData
	audioRequest.ContentType = handler.Header.Get("Content-Type")

	if audioRequest.Model == "" {
		audioRequest.Model = "whisper-1"
	}

	audioResponse, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.AudioTranslationResponse]{
		EndpointPath:    "/v1/audio/translations",
		RawModel:        audioRequest.Model,
		EstimatedTokens: 100,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.AudioTranslationResponse], error) {
			reqCopy := *audioRequest
			reqCopy.Model = resolvedModel
			resp, callErr := ep.endpoint.TranslateAudio(callCtx, &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.AudioTranslationResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.AudioTranslationResponse]{}, fmt.Errorf("empty translation response")
			}
			estMinutes := max(float64(len(reqCopy.AudioData))/(16000.0*60.0), 0.1)
			calcCost := cost.CalculateAudioCost(ep.endpoint.Provider(), resolvedModel, estMinutes, 0)
			tokens := int64(max(protocol.EstimateTextTokens(resp.Text), 1))
			return endpointCallResult[*openai.AudioTranslationResponse]{
				Value:        resp,
				OutputTokens: tokens,
				TotalTokens:  tokens,
				CostUSD:      calcCost,
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if len(audioResponse.RawBody) > 0 {
		ct := strings.TrimSpace(audioResponse.ContentType)
		if ct == "" {
			ct = defaultAudioResponseContentType(audioRequest.ResponseFormat)
		}
		httpResponse.Header().Set("Content-Type", ct)
		// #nosec G705 -- upstream audio translation payload with explicit Content-Type and nosniff
		if _, err := httpResponse.Write(audioResponse.RawBody); err != nil {
			s.logger.Warnw("Failed to write raw translation response", "error", err)
		}
		return
	}
	if err := writeJSON(httpResponse, audioResponse); err != nil {
		s.logger.Errorw("Failed to encode translation response", "error", err)
	}
}

// ttsContentType maps OpenAI speech response_format values to accurate audio MIME types.
func ttsContentType(format *string) string {
	if format == nil {
		return "audio/mpeg"
	}
	switch strings.ToLower(strings.TrimSpace(*format)) {
	case "", "mp3":
		return "audio/mpeg"
	case "opus":
		return "audio/opus"
	case "aac":
		return "audio/aac"
	case "flac":
		return "audio/flac"
	case "wav":
		return "audio/wav"
	case "pcm":
		return "audio/pcm"
	default:
		return "audio/mpeg"
	}
}

func (s *ModelProxy) HandleAudioSpeech(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read speech request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var speechRequest openai.TextToSpeechRequest
	if err := json.Unmarshal(bodyBytes, &speechRequest); err != nil {
		s.logger.Warnw("Invalid speech request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if strings.TrimSpace(speechRequest.Model) == "" {
		speechRequest.Model = "gpt-4o-mini-tts"
	}

	estTokens := protocol.EstimateTextTokens(speechRequest.Input)

	speechResponse, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.TextToSpeechResponse]{
		EndpointPath:    "/v1/audio/speech",
		RawModel:        speechRequest.Model,
		EstimatedTokens: estTokens,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.TextToSpeechResponse], error) {
			reqCopy := speechRequest
			reqCopy.Model = resolvedModel
			resp, callErr := ep.endpoint.GenerateSpeech(callCtx, &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.TextToSpeechResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.TextToSpeechResponse]{}, fmt.Errorf("empty speech response")
			}
			charCount := len(reqCopy.Input)
			calcCost := cost.CalculateAudioCost(ep.endpoint.Provider(), resolvedModel, 0, charCount)
			return endpointCallResult[*openai.TextToSpeechResponse]{
				Value:       resp,
				InputTokens: int64(estTokens),
				TotalTokens: int64(estTokens),
				CostUSD:     calcCost,
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if speechRequest.StreamFormat != nil && strings.EqualFold(strings.TrimSpace(*speechRequest.StreamFormat), "sse") {
		httpResponse.Header().Set("Content-Type", "text/event-stream")
	} else {
		httpResponse.Header().Set("Content-Type", ttsContentType(speechRequest.ResponseFormat))
	}
	// #nosec G705 -- binary audio synthesis or SSE audio response with explicit Content-Type and nosniff
	if _, err := httpResponse.Write(speechResponse.Data); err != nil {
		s.logger.Warnw("Failed to write speech response", "error", err)
	}
}

func (s *ModelProxy) HandleModerations(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read moderation request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var moderationRequest openai.ModerationRequest
	if err := json.Unmarshal(bodyBytes, &moderationRequest); err != nil {
		s.logger.Warnw("Invalid moderation request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if !moderationRequest.HasInput() {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_input", "No input provided")
		return
	}

	if moderationRequest.Model == nil || strings.TrimSpace(*moderationRequest.Model) == "" {
		defaultModel := "omni-moderation-latest"
		moderationRequest.Model = &defaultModel
	}

	estTokens := 0
	for _, input := range moderationRequest.Input {
		estTokens += protocol.EstimateTextTokens(input)
	}
	for _, part := range moderationRequest.MultiModalInput {
		if part.Text != nil {
			estTokens += protocol.EstimateTextTokens(*part.Text)
		}
		if part.ImageURL != nil {
			estTokens += 85
		}
	}

	moderationResponse, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.ModerationResponse]{
		EndpointPath:    "/v1/moderations",
		RawModel:        *moderationRequest.Model,
		EstimatedTokens: estTokens,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.ModerationResponse], error) {
			reqCopy := moderationRequest
			modelCopy := resolvedModel
			reqCopy.Model = &modelCopy
			resp, callErr := ep.endpoint.ModerateContent(callCtx, &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.ModerationResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.ModerationResponse]{}, fmt.Errorf("empty moderation response")
			}
			return endpointCallResult[*openai.ModerationResponse]{
				Value:       resp,
				InputTokens: int64(estTokens),
				TotalTokens: int64(estTokens),
				CostUSD:     0,
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, moderationResponse); err != nil {
		s.logger.Errorw("Failed to encode moderation response", "error", err)
	}
}

func (s *ModelProxy) HandleCostEstimate(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxEstimateBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read cost estimate request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var costRequest cost.CostEstimateRequest
	if err := json.Unmarshal(bodyBytes, &costRequest); err != nil {
		s.logger.Warnw("Invalid cost estimate request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if strings.TrimSpace(costRequest.Model) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}

	costResponse, err := cost.EstimateCost(costRequest)
	if err != nil {
		s.logger.Warnw("Failed to estimate cost", "error", err, "model", costRequest.Model)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "estimate_failed", "Failed to estimate cost")
		return
	}

	if err := writeJSON(httpResponse, costResponse); err != nil {
		s.logger.Errorw("Failed to encode cost estimate response", "error", err)
	}
}
