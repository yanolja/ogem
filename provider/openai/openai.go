package openai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const REGION = "openai"

const (
	BatchJobStatusPending   BatchJobStatus = "pending"
	BatchJobStatusCompleted BatchJobStatus = "completed"
	BatchJobStatusFailed    BatchJobStatus = "failed"
	BatchJobStatusCancelled BatchJobStatus = "cancelled"
	BatchJobStatusExpired   BatchJobStatus = "expired"
)

const (
	ChatCompletionMethod BatchJobMethod = "POST"

	defaultBatchFlushInterval = 10 * time.Second
	defaultBatchPollInterval  = 10 * time.Second
	maxBatchPollInterval      = 24 * time.Hour
)

var (
	_ provider.AiEndpoint             = (*Endpoint)(nil)
	_ provider.BatchEndpoint          = (*Endpoint)(nil)
	_ provider.TextCompletionEndpoint = (*Endpoint)(nil)
	_ provider.ImageEditEndpoint      = (*Endpoint)(nil)
	_ provider.FileStagingEndpoint    = (*Endpoint)(nil)
)

type (
	BatchJobStatus string
	BatchJobMethod string
)

type BatchJob struct {
	Id           string                         `json:"custom_id"`
	Method       BatchJobMethod                 `json:"method"`
	Url          string                         `json:"url"`
	Body         *openai.ChatCompletionRequest  `json:"body"`
	Status       BatchJobStatus                 `json:"-"`
	Result       *openai.ChatCompletionResponse `json:"-"`
	Error        error                          `json:"-"`
	Waiters      []chan struct{}                `json:"-"`
	BatchId      string                         `json:"-"`
	InputFileId  string                         `json:"-"`
	OutputFileId string                         `json:"-"`
}

type Endpoint struct {
	apiKey       string
	baseUrl      *url.URL
	client       *http.Client
	streamClient *http.Client
	providerName string
	region       string

	batchJobs          map[string]*BatchJob
	batchJobMutex      sync.RWMutex
	batchChan          chan *BatchJob
	stopOnce           sync.Once
	stopBatchSignal    chan struct{}
	batchWG            sync.WaitGroup
	batchCtx           context.Context
	batchCancel        context.CancelFunc
	batchFlushInterval time.Duration
	batchPollInterval  time.Duration
}

func NewEndpoint(providerName string, region string, baseUrl string, apiKey string) (*Endpoint, error) {
	parsedBaseUrl, err := url.Parse(baseUrl)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint: %w", err)
	}

	if parsedBaseUrl.Scheme != "http" && parsedBaseUrl.Scheme != "https" {
		return nil, fmt.Errorf("invalid endpoint: URL must use http or https scheme, got: %s", baseUrl)
	}

	batchCtx, batchCancel := context.WithCancel(context.Background())
	endpoint := &Endpoint{
		providerName:       providerName,
		region:             region,
		apiKey:             apiKey,
		baseUrl:            parsedBaseUrl,
		client:             provider.NewHTTPClient(),
		streamClient:       provider.NewStreamHTTPClient(),
		batchJobs:          make(map[string]*BatchJob),
		batchChan:          make(chan *BatchJob),
		stopBatchSignal:    make(chan struct{}),
		batchCtx:           batchCtx,
		batchCancel:        batchCancel,
		batchFlushInterval: defaultBatchFlushInterval,
		batchPollInterval:  defaultBatchPollInterval,
	}

	endpoint.batchWG.Add(1)
	go endpoint.batchManager()
	return endpoint, nil
}

func (p *Endpoint) endpointURL(elem ...string) (string, error) {
	base := strings.TrimRight(p.baseUrl.String(), "/")
	return url.JoinPath(base, elem...)
}

func (p *Endpoint) setAuthHeader(req *http.Request) {
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
}

func (p *Endpoint) doJSONRequest(ctx context.Context, method string, endpointPath string, payload any, out any) error {
	var bodyReader io.Reader
	if payload != nil {
		jsonData, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("failed to marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(jsonData)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, method, endpointPath, bodyReader)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	if payload != nil {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	p.setAuthHeader(httpRequest)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return err
	}

	if out == nil {
		return nil
	}

	body, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if batchModel, found := strings.CutSuffix(openaiRequest.Model, "@batch"); found {
		reqCopy := *openaiRequest
		reqCopy.Model = batchModel
		return p.GenerateBatchChatCompletion(ctx, &reqCopy)
	}

	endpointPath, err := p.endpointURL("chat", "completions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var openAiResponse openai.ChatCompletionResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, openaiRequest, &openAiResponse); err != nil {
		return nil, err
	}
	return &openAiResponse, nil
}

func (p *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	responseCh := make(chan *openai.ChatCompletionStreamResponse)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if openaiRequest == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}

		streamRequest := *openaiRequest
		streamingEnabled := true
		streamRequest.Stream = &streamingEnabled

		jsonData, err := json.Marshal(streamRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		endpointPath, err := p.endpointURL("chat", "completions")
		if err != nil {
			errorCh <- fmt.Errorf("failed to build endpoint path: %w", err)
			return
		}

		httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
		if err != nil {
			errorCh <- fmt.Errorf("failed to create request: %w", err)
			return
		}

		httpRequest.Header.Set("Content-Type", "application/json")
		httpRequest.Header.Set("Accept", "text/event-stream")
		p.setAuthHeader(httpRequest)

		httpResponse, err := p.streamClient.Do(httpRequest)
		if err != nil {
			errorCh <- fmt.Errorf("failed to send request: %w", err)
			return
		}
		defer func() { _ = httpResponse.Body.Close() }()

		if err := provider.CheckHTTPStatus(httpResponse); err != nil {
			provider.DrainAndClose(httpResponse.Body)
			errorCh <- err
			return
		}

		provider.StreamOpenAICompatibleSSE(ctx, httpResponse.Body, responseCh, errorCh)
	}()

	return responseCh, errorCh
}

// GenerateCompletion implements provider.TextCompletionEndpoint for legacy /v1/completions calls.
func (p *Endpoint) GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("completions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var resp openai.LegacyCompletionResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("embeddings")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var embeddingResponse openai.EmbeddingResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, embeddingRequest, &embeddingResponse); err != nil {
		return nil, err
	}
	return &embeddingResponse, nil
}

// CreateBatch implements provider.BatchEndpoint.
func (p *Endpoint) CreateBatch(ctx context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error) {
	if req == nil {
		return nil, fmt.Errorf("batch request is required")
	}
	endpointPath, err := p.endpointURL("batches")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, req, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

// GetBatch implements provider.BatchEndpoint.
func (p *Endpoint) GetBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("batches", url.PathEscape(batchID))
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodGet, endpointPath, nil, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

// ListBatches implements provider.BatchEndpoint.
func (p *Endpoint) ListBatches(ctx context.Context, after *string, limit *int32) (*openai.BatchListResponse, error) {
	endpointPath, err := p.endpointURL("batches")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	parsedURL, err := url.Parse(endpointPath)
	if err != nil {
		return nil, fmt.Errorf("failed to parse endpoint URL: %w", err)
	}
	q := parsedURL.Query()
	if after != nil {
		q.Set("after", *after)
	}
	if limit != nil {
		q.Set("limit", fmt.Sprintf("%d", *limit))
	}
	parsedURL.RawQuery = q.Encode()

	var list openai.BatchListResponse
	if err := p.doJSONRequest(ctx, http.MethodGet, parsedURL.String(), nil, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// CancelBatch implements provider.BatchEndpoint.
func (p *Endpoint) CancelBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("batches", url.PathEscape(batchID), "cancel")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

func (p *Endpoint) GenerateBatchChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	job, waiter, err := p.registerOrJoinBatchJob(ctx, openaiRequest)
	if err != nil {
		return nil, err
	}

	return p.waitForBatchJobHandle(ctx, job, waiter)
}

func (p *Endpoint) registerOrJoinBatchJob(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*BatchJob, chan struct{}, error) {
	select {
	case <-p.stopBatchSignal:
		return nil, nil, fmt.Errorf("endpoint is shutting down")
	default:
	}

	jobId := generateJobId(openaiRequest)
	waiter := make(chan struct{})

	p.batchJobMutex.Lock()
	if existing, exists := p.batchJobs[jobId]; exists && existing.Status == BatchJobStatusPending {
		existing.Waiters = append(existing.Waiters, waiter)
		p.batchJobMutex.Unlock()
		return existing, waiter, nil
	}

	job := &BatchJob{
		Id:      jobId,
		Method:  ChatCompletionMethod,
		Url:     "/v1/chat/completions",
		Body:    openaiRequest,
		Status:  BatchJobStatusPending,
		Waiters: []chan struct{}{waiter},
	}

	p.batchJobs[jobId] = job
	p.batchJobMutex.Unlock()

	select {
	case p.batchChan <- job:
		return job, waiter, nil
	case <-p.stopBatchSignal:
		err := fmt.Errorf("endpoint is shutting down")
		p.settleBatchJob(job, BatchJobStatusFailed, nil, err)
		return nil, nil, err
	case <-ctx.Done():
		p.settleBatchJob(job, BatchJobStatusFailed, nil, ctx.Err())
		return nil, nil, ctx.Err()
	}
}

func (p *Endpoint) waitForBatchJobHandle(ctx context.Context, job *BatchJob, waiter chan struct{}) (*openai.ChatCompletionResponse, error) {
	select {
	case <-ctx.Done():
		p.removeBatchWaiter(job, waiter)
		return nil, ctx.Err()
	case <-p.stopBatchSignal:
		p.removeBatchWaiter(job, waiter)
		return nil, fmt.Errorf("endpoint is shutting down")
	case <-waiter:
		p.batchJobMutex.RLock()
		res := job.Result
		err := job.Error
		p.batchJobMutex.RUnlock()
		return res, err
	}
}

func (p *Endpoint) removeBatchWaiter(job *BatchJob, target chan struct{}) {
	if job == nil || target == nil {
		return
	}
	p.batchJobMutex.Lock()
	defer p.batchJobMutex.Unlock()
	for i, w := range job.Waiters {
		if w == target {
			last := len(job.Waiters) - 1
			job.Waiters[i] = job.Waiters[last]
			job.Waiters[last] = nil
			job.Waiters = job.Waiters[:last]
			return
		}
	}
}

func (p *Endpoint) createOrGetBatchJob(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (string, error) {
	select {
	case <-p.stopBatchSignal:
		return "", fmt.Errorf("endpoint is shutting down")
	default:
	}

	jobId := generateJobId(openaiRequest)

	p.batchJobMutex.Lock()
	if existing, exists := p.batchJobs[jobId]; exists && existing.Status == BatchJobStatusPending {
		p.batchJobMutex.Unlock()
		return jobId, nil
	}

	job := &BatchJob{
		Id:      jobId,
		Method:  ChatCompletionMethod,
		Url:     "/v1/chat/completions",
		Body:    openaiRequest,
		Status:  BatchJobStatusPending,
		Waiters: []chan struct{}{},
	}

	p.batchJobs[jobId] = job
	p.batchJobMutex.Unlock()

	select {
	case p.batchChan <- job:
		return jobId, nil
	case <-p.stopBatchSignal:
		err := fmt.Errorf("endpoint is shutting down")
		p.handleBatchError([]*BatchJob{job}, err)
		return "", err
	case <-ctx.Done():
		p.handleBatchError([]*BatchJob{job}, ctx.Err())
		return "", ctx.Err()
	}
}

func (p *Endpoint) waitForBatchJob(ctx context.Context, jobId string) (*BatchJob, error) {
	p.batchJobMutex.Lock()
	job, exists := p.batchJobs[jobId]
	if !exists {
		p.batchJobMutex.Unlock()
		return nil, fmt.Errorf("batch job not found")
	}

	if job.Status != "" && job.Status != BatchJobStatusPending {
		err := job.Error
		p.batchJobMutex.Unlock()
		return job, err
	}

	waiter := make(chan struct{})
	job.Waiters = append(job.Waiters, waiter)
	p.batchJobMutex.Unlock()

	select {
	case <-ctx.Done():
		p.removeBatchWaiter(job, waiter)
		return nil, ctx.Err()
	case <-p.stopBatchSignal:
		p.removeBatchWaiter(job, waiter)
		return nil, fmt.Errorf("endpoint is shutting down")
	case <-waiter:
		p.batchJobMutex.RLock()
		defer p.batchJobMutex.RUnlock()
		return job, job.Error
	}
}

func (p *Endpoint) batchManager() {
	defer p.batchWG.Done()

	var (
		batch  []*BatchJob
		timer  *time.Timer
		timerC <-chan time.Time
	)

	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timerC = nil
		}
	}

	for {
		select {
		case job := <-p.batchChan:
			if job == nil {
				continue
			}
			batch = append(batch, job)
			if len(batch) >= 50000 {
				stopTimer()
				p.sendBatch(batch)
				batch = nil
				continue
			}

			if timer == nil {
				timer = time.NewTimer(p.batchFlushInterval)
			} else {
				stopTimer()
				timer.Reset(p.batchFlushInterval)
			}
			timerC = timer.C

		case <-timerC:
			timerC = nil
			p.sendBatch(batch)
			batch = nil

		case <-p.stopBatchSignal:
			stopTimer()
			if len(batch) > 0 {
				p.handleBatchError(batch, fmt.Errorf("endpoint shutting down"))
			}
			return
		}
	}
}

func (p *Endpoint) sendBatch(batch []*BatchJob) {
	if len(batch) == 0 {
		return
	}

	buffer, fileName, err := p.createBatchFileInMemory(batch)
	if err != nil {
		p.handleBatchError(batch, err)
		return
	}

	inputFileId, err := p.uploadFileFromBuffer(p.batchCtx, buffer, fileName, "batch")
	if err != nil {
		p.handleBatchError(batch, err)
		return
	}

	batchId, err := p.createBatchJob(p.batchCtx, inputFileId)
	if err != nil {
		p.handleBatchError(batch, err)
		return
	}

	p.batchJobMutex.Lock()
	for _, job := range batch {
		if job != nil {
			job.BatchId = batchId
			job.InputFileId = inputFileId
		}
	}
	p.batchJobMutex.Unlock()

	p.batchWG.Add(1)
	go func() {
		defer p.batchWG.Done()
		p.monitorBatchJob(p.batchCtx, batchId, batch)
	}()
}

func (p *Endpoint) createBatchFileInMemory(batch []*BatchJob) (*bytes.Buffer, string, error) {
	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	for _, job := range batch {
		if err := encoder.Encode(job); err != nil {
			return nil, "", err
		}
	}
	fileName := fmt.Sprintf("ogem_openai_batch_%d.jsonl", time.Now().UnixNano())
	return buffer, fileName, nil
}

func (p *Endpoint) uploadFileFromBuffer(ctx context.Context, buffer *bytes.Buffer, fileName string, purpose string) (string, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := writer.WriteField("purpose", purpose); err != nil {
		return "", fmt.Errorf("failed to write purpose field: %w", err)
	}

	part, err := writer.CreateFormFile("file", fileName)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, buffer); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("files")
	if err != nil {
		return "", fmt.Errorf("failed to build files endpoint path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return "", err
	}
	p.setAuthHeader(req)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return "", fmt.Errorf("file upload failed: %w", err)
	}

	raw, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read file upload response: %w", err)
	}

	var fileResponse struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &fileResponse); err != nil {
		return "", err
	}

	return fileResponse.ID, nil
}

func (p *Endpoint) createBatchJob(ctx context.Context, inputFileId string) (string, error) {
	batch, err := p.CreateBatch(ctx, &openai.CreateBatchRequest{
		InputFileID:      inputFileId,
		Endpoint:         "/v1/chat/completions",
		CompletionWindow: "24h",
	})
	if err != nil {
		return "", fmt.Errorf("batch creation failed: %w", err)
	}
	return batch.ID, nil
}

func (p *Endpoint) monitorBatchJob(ctx context.Context, batchId string, batch []*BatchJob) {
	delay := p.batchPollInterval
	if delay <= 0 {
		delay = defaultBatchPollInterval
	}

	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			p.handleBatchError(batch, ctx.Err())
			return
		case <-timer.C:
		}

		status, outputFileId, errorFileId, err := p.checkBatchStatus(ctx, batchId)
		if err != nil {
			p.handleBatchError(batch, err)
			return
		}

		switch status {
		case BatchJobStatusCompleted, BatchJobStatusFailed, BatchJobStatusCancelled, BatchJobStatusExpired:
			p.settleBatchTerminal(ctx, batchId, status, batch, outputFileId, errorFileId)
			return
		}

		delay *= 2
		if delay > maxBatchPollInterval {
			delay = maxBatchPollInterval
		}
	}
}

func (p *Endpoint) checkBatchStatus(ctx context.Context, batchID string) (BatchJobStatus, string, string, error) {
	batch, err := p.GetBatch(ctx, batchID)
	if err != nil {
		return "", "", "", fmt.Errorf("batch status check failed: %w", err)
	}
	var outputFileID, errorFileID string
	if batch.OutputFileID != nil {
		outputFileID = strings.TrimSpace(*batch.OutputFileID)
	}
	if batch.ErrorFileID != nil {
		errorFileID = strings.TrimSpace(*batch.ErrorFileID)
	}
	return BatchJobStatus(batch.Status), outputFileID, errorFileID, nil
}

func (p *Endpoint) settleBatchTerminal(
	ctx context.Context,
	batchID string,
	status BatchJobStatus,
	batch []*BatchJob,
	outputFileID string,
	errorFileID string,
) {
	retrieveErr := p.retrieveBatchResults(ctx, batch, outputFileID, errorFileID)

	if status != BatchJobStatusCompleted {
		fallback := fmt.Errorf("batch %s ended with status %s", batchID, status)
		if retrieveErr != nil {
			fallback = fmt.Errorf("%s: %w", fallback.Error(), retrieveErr)
		}
		p.handleBatchError(batch, fallback)
		return
	}

	if retrieveErr != nil {
		p.handleBatchError(batch, retrieveErr)
		return
	}

	// Guarantee every submitted job waiter is settled exactly once even if its custom_id
	// was absent from both output_file_id and error_file_id.
	for _, job := range batch {
		if job == nil {
			continue
		}
		p.settleBatchJob(
			job,
			BatchJobStatusFailed,
			nil,
			fmt.Errorf("batch %s completed without result or error for custom_id %s", batchID, job.Id),
		)
	}
}

func (p *Endpoint) retrieveBatchResults(ctx context.Context, batch []*BatchJob, outputFileID string, errorFileID string) error {
	jobsByID := make(map[string]*BatchJob, len(batch))
	for _, job := range batch {
		if job != nil && strings.TrimSpace(job.Id) != "" {
			jobsByID[job.Id] = job
		}
	}

	var errs []error

	if outputFileID != "" {
		content, err := p.downloadFileContent(ctx, outputFileID)
		if err != nil {
			errs = append(errs, fmt.Errorf("output file %s: %w", outputFileID, err))
		} else if err := p.processBatchResultFile(content, jobsByID, false); err != nil {
			errs = append(errs, fmt.Errorf("output file %s: %w", outputFileID, err))
		}
	}

	if errorFileID != "" {
		content, err := p.downloadFileContent(ctx, errorFileID)
		if err != nil {
			errs = append(errs, fmt.Errorf("error file %s: %w", errorFileID, err))
		} else if err := p.processBatchResultFile(content, jobsByID, true); err != nil {
			errs = append(errs, fmt.Errorf("error file %s: %w", errorFileID, err))
		}
	}

	return errors.Join(errs...)
}

func (p *Endpoint) processBatchResultFile(content []byte, jobsByID map[string]*BatchJob, isErrorFile bool) error {
	decoder := json.NewDecoder(bytes.NewReader(content))
	for decoder.More() {
		var rawLine json.RawMessage
		if err := decoder.Decode(&rawLine); err != nil {
			return fmt.Errorf("failed to decode batch line: %w", err)
		}

		var envelope struct {
			CustomID string `json:"custom_id"`
			Response *struct {
				StatusCode int             `json:"status_code"`
				Body       json.RawMessage `json:"body"`
			} `json:"response"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rawLine, &envelope); err != nil {
			return fmt.Errorf("failed to parse batch envelope: %w", err)
		}

		// Correlate rows strictly by custom_id; never fall back to slice position.
		customID := strings.TrimSpace(envelope.CustomID)
		if customID == "" {
			continue
		}
		job, ok := jobsByID[customID]
		if !ok || job == nil {
			continue
		}

		if envelope.Error != nil && (strings.TrimSpace(envelope.Error.Message) != "" || strings.TrimSpace(envelope.Error.Code) != "") {
			itemErr := &provider.HTTPStatusError{
				Code:    strings.TrimSpace(envelope.Error.Code),
				Message: strings.TrimSpace(envelope.Error.Message),
			}
			p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("batch item %s failed: %w", customID, itemErr))
			continue
		}

		if envelope.Response != nil {
			statusCode := envelope.Response.StatusCode
			if isErrorFile || (statusCode != 0 && (statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices)) {
				if statusCode == 0 || (statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices) {
					statusCode = http.StatusBadGateway
				}
				synthResp := &http.Response{
					StatusCode: statusCode,
					Body:       io.NopCloser(bytes.NewReader(envelope.Response.Body)),
				}
				itemErr := provider.CheckHTTPStatus(synthResp)
				p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("batch item %s failed: %w", customID, itemErr))
				continue
			}

			if len(bytes.TrimSpace(envelope.Response.Body)) == 0 {
				p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("batch item %s returned empty response body", customID))
				continue
			}

			var response openai.ChatCompletionResponse
			if err := json.Unmarshal(envelope.Response.Body, &response); err != nil {
				p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("failed to decode batch item %s response: %w", customID, err))
				continue
			}

			resCopy := response
			p.settleBatchJob(job, BatchJobStatusCompleted, &resCopy, nil)
			continue
		}

		p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("batch item %s had neither response nor error", customID))
	}

	return nil
}

// UploadUpstreamFile implements provider.FileStagingEndpoint via multipart POST /v1/files.
func (p *Endpoint) UploadUpstreamFile(ctx context.Context, filename string, purpose string, content []byte) (string, error) {
	trimmedPurpose := strings.TrimSpace(purpose)
	if trimmedPurpose == "" {
		return "", fmt.Errorf("purpose is required")
	}
	safeName := sanitizeMultipartFilename(filename, "upload.jsonl")
	fileID, err := p.uploadFileFromBuffer(ctx, bytes.NewBuffer(content), safeName, trimmedPurpose)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(fileID) == "" {
		return "", fmt.Errorf("upstream file upload returned empty file ID")
	}
	return fileID, nil
}

// DownloadUpstreamFileContent implements provider.FileStagingEndpoint via bounded GET /v1/files/{id}/content.
func (p *Endpoint) DownloadUpstreamFileContent(ctx context.Context, upstreamFileID string) ([]byte, error) {
	return p.downloadFileContent(ctx, upstreamFileID)
}

func (p *Endpoint) downloadFileContent(ctx context.Context, fileID string) ([]byte, error) {
	if err := provider.ValidatePathSegmentID(fileID, "file ID"); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("files", url.PathEscape(fileID), "content")
	if err != nil {
		return nil, fmt.Errorf("failed to build file download path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointPath, nil)
	if err != nil {
		return nil, err
	}
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, fmt.Errorf("file download failed: %w", err)
	}

	return provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
}

// settleBatchJob transitions an unsettled BatchJob exactly once, closes all registered waiters,
// and removes the completed/failed entry from batchJobs so in-flight deduplication never leaks
// memory or serves stale cached failures to retried requests.
func (p *Endpoint) settleBatchJob(job *BatchJob, status BatchJobStatus, result *openai.ChatCompletionResponse, err error) bool {
	if job == nil {
		return false
	}

	p.batchJobMutex.Lock()
	defer p.batchJobMutex.Unlock()

	if job.Status != "" && job.Status != BatchJobStatusPending {
		if p.batchJobs[job.Id] == job {
			delete(p.batchJobs, job.Id)
		}
		return false
	}

	job.Status = status
	job.Result = result
	job.Error = err
	for _, waiter := range job.Waiters {
		close(waiter)
	}
	job.Waiters = nil
	if p.batchJobs[job.Id] == job {
		delete(p.batchJobs, job.Id)
	}
	return true
}

func (p *Endpoint) handleBatchError(batch []*BatchJob, err error) {
	for _, job := range batch {
		p.settleBatchJob(job, BatchJobStatusFailed, nil, err)
	}
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("images", "generations")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var imageResponse openai.ImageGenerationResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, imageRequest, &imageResponse); err != nil {
		return nil, err
	}
	return &imageResponse, nil
}

// EditImage implements provider.ImageEditEndpoint for multipart POST /v1/images/edits.
func (p *Endpoint) EditImage(ctx context.Context, request *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	if len(request.ImageData) == 0 {
		return nil, fmt.Errorf("image data is required")
	}
	if strings.TrimSpace(request.Prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	imageName := sanitizeMultipartFilename(request.ImageFilename, "image.png")
	imagePart, err := writer.CreateFormFile("image", imageName)
	if err != nil {
		return nil, fmt.Errorf("failed to create image form part: %w", err)
	}
	if _, err := imagePart.Write(request.ImageData); err != nil {
		return nil, fmt.Errorf("failed to write image data: %w", err)
	}

	if len(request.MaskData) > 0 {
		maskName := sanitizeMultipartFilename(request.MaskFilename, "mask.png")
		maskPart, err := writer.CreateFormFile("mask", maskName)
		if err != nil {
			return nil, fmt.Errorf("failed to create mask form part: %w", err)
		}
		if _, err := maskPart.Write(request.MaskData); err != nil {
			return nil, fmt.Errorf("failed to write mask data: %w", err)
		}
	}

	if err := writer.WriteField("prompt", request.Prompt); err != nil {
		return nil, fmt.Errorf("failed to write prompt field: %w", err)
	}

	model := strings.TrimSpace(request.Model)
	if model == "" {
		model = "gpt-image-1.5"
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
	}

	if request.N != nil && *request.N > 0 {
		if err := writer.WriteField("n", strconv.FormatInt(int64(*request.N), 10)); err != nil {
			return nil, fmt.Errorf("failed to write n field: %w", err)
		}
	}
	if request.Size != nil && strings.TrimSpace(*request.Size) != "" {
		if err := writer.WriteField("size", strings.TrimSpace(*request.Size)); err != nil {
			return nil, fmt.Errorf("failed to write size field: %w", err)
		}
	}
	if request.ResponseFormat != nil && strings.TrimSpace(*request.ResponseFormat) != "" {
		if err := writer.WriteField("response_format", strings.TrimSpace(*request.ResponseFormat)); err != nil {
			return nil, fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if request.User != nil && strings.TrimSpace(*request.User) != "" {
		if err := writer.WriteField("user", strings.TrimSpace(*request.User)); err != nil {
			return nil, fmt.Errorf("failed to write user field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("images", "edits")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var imageResponse openai.ImageGenerationResponse
	if err := json.Unmarshal(responseBody, &imageResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &imageResponse, nil
}

func sanitizeMultipartFilename(raw, fallback string) string {
	name := strings.TrimSpace(raw)
	if name != "" {
		name = filepath.Base(name)
	}
	if name == "" || name == "." || name == "/" || name == ".." {
		name = fallback
	}
	return strings.NewReplacer(`\`, "_", `"`, "_", "\r", "", "\n", "").Replace(name)
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := provider.WriteAudioFormFile(writer, "file", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}

	model := request.Model
	if model == "" {
		model = "gpt-4o-transcribe"
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
	}
	if request.Language != nil {
		if err := writer.WriteField("language", *request.Language); err != nil {
			return nil, fmt.Errorf("failed to write language field: %w", err)
		}
	}
	if request.Prompt != nil {
		if err := writer.WriteField("prompt", *request.Prompt); err != nil {
			return nil, fmt.Errorf("failed to write prompt field: %w", err)
		}
	}
	if request.ResponseFormat != nil {
		if err := writer.WriteField("response_format", *request.ResponseFormat); err != nil {
			return nil, fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if request.Temperature != nil {
		if err := writer.WriteField("temperature", fmt.Sprintf("%.2f", *request.Temperature)); err != nil {
			return nil, fmt.Errorf("failed to write temperature field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "transcriptions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var transcriptionResponse openai.AudioTranscriptionResponse
	if err := json.Unmarshal(responseBody, &transcriptionResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &transcriptionResponse, nil
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := provider.WriteAudioFormFile(writer, "file", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}

	model := request.Model
	if model == "" {
		model = "gpt-4o-transcribe"
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
	}
	if request.Prompt != nil {
		if err := writer.WriteField("prompt", *request.Prompt); err != nil {
			return nil, fmt.Errorf("failed to write prompt field: %w", err)
		}
	}
	if request.ResponseFormat != nil {
		if err := writer.WriteField("response_format", *request.ResponseFormat); err != nil {
			return nil, fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if request.Temperature != nil {
		if err := writer.WriteField("temperature", fmt.Sprintf("%.2f", *request.Temperature)); err != nil {
			return nil, fmt.Errorf("failed to write temperature field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "translations")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var translationResponse openai.AudioTranslationResponse
	if err := json.Unmarshal(responseBody, &translationResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &translationResponse, nil
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	jsonData, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "speech")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	p.setAuthHeader(httpRequest)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	audioData, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read audio data: %w", err)
	}

	return &openai.TextToSpeechResponse{
		Data: audioData,
	}, nil
}

func (p *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("moderations")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var moderationResponse openai.ModerationResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, request, &moderationResponse); err != nil {
		return nil, err
	}
	return &moderationResponse, nil
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, request, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs", url.PathEscape(jobID))
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodGet, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	endpointPath, err := p.endpointURL("fine_tuning", "jobs")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	parsedURL, err := url.Parse(endpointPath)
	if err != nil {
		return nil, fmt.Errorf("failed to parse endpoint URL: %w", err)
	}
	q := parsedURL.Query()
	if after != nil {
		q.Set("after", *after)
	}
	if limit != nil {
		q.Set("limit", fmt.Sprintf("%d", *limit))
	}
	parsedURL.RawQuery = q.Encode()

	var jobList openai.FineTuningJobList
	if err := p.doJSONRequest(ctx, http.MethodGet, parsedURL.String(), nil, &jobList); err != nil {
		return nil, err
	}
	return &jobList, nil
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs", url.PathEscape(jobID), "cancel")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (p *Endpoint) Provider() string {
	return p.providerName
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	endpointPath, err := p.endpointURL("models")
	if err != nil {
		return 0, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointPath, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (p *Endpoint) Shutdown() error {
	p.stopOnce.Do(func() {
		p.batchCancel()
		close(p.stopBatchSignal)
	})
	p.batchWG.Wait()
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
	if p.streamClient != nil {
		p.streamClient.CloseIdleConnections()
	}
	return nil
}

func validateJobID(jobID string) error {
	return provider.ValidatePathSegmentID(jobID, "job ID")
}

func generateJobId(openAiRequest *openai.ChatCompletionRequest) string {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode(openAiRequest)
	return "ogem-" + hex.EncodeToString(h.Sum(nil))
}
