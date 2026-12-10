package vertex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/yanolja/ogem/provider"
)

type mockVertexJobRecord struct {
	Name            string                    `json:"name"`
	DisplayName     string                    `json:"displayName"`
	Model           string                    `json:"model"`
	State           string                    `json:"state"`
	CreateTime      string                    `json:"createTime,omitempty"`
	EndTime         string                    `json:"endTime,omitempty"`
	UpdateTime      string                    `json:"updateTime,omitempty"`
	CompletionStats *mockVertexCompletionStat `json:"completionStats,omitempty"`
	Error           *vertexRPCStatus          `json:"error,omitempty"`
	InputConfig     vertexBatchInputConfig    `json:"inputConfig"`
	OutputConfig    vertexBatchOutputCfg      `json:"outputConfig"`
	Location        string                    `json:"-"`
}

type mockVertexCompletionStat struct {
	SuccessfulCount string `json:"successfulCount,omitempty"`
	FailedCount     string `json:"failedCount,omitempty"`
	IncompleteCount string `json:"incompleteCount,omitempty"`
}

type mockGCPBatchServer struct {
	server *httptest.Server

	mu                         sync.Mutex
	expectedToken              string
	bucket                     string
	objects                    map[string][]byte
	jobs                       map[string]*mockVertexJobRecord
	nextJobSeq                 int
	listPageSize               int
	ifGenerationMatchZeroCalls int
	preconditionFailures       int
	vertexCreateErrStatus      int
	vertexCreateErrBody        string
	gcsUploadErrStatus         int
	gcsListErrStatus           int
	cancelCalls                []string
	createdJobRequests         []vertexBatchJobRequest
	createdLocations           []string
	totalHTTPRequests          atomic.Int64
	atomicUploadBarrier        chan struct{}
	atomicUploadArrived        chan struct{}
}

func newMockGCPBatchServer(t *testing.T, bucket string) *mockGCPBatchServer {
	t.Helper()
	m := &mockGCPBatchServer{ //nolint:gosec // synthetic test bearer token
		expectedToken: "test-vertex-token",
		bucket:        bucket,
		objects:       make(map[string][]byte),
		jobs:          make(map[string]*mockVertexJobRecord),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockGCPBatchServer) handle(w http.ResponseWriter, r *http.Request) {
	m.totalHTTPRequests.Add(1)

	if auth := r.Header.Get("Authorization"); auth != "Bearer "+m.expectedToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"invalid bearer token"}}`))
		return
	}

	rawPath := r.URL.EscapedPath()

	// 1. GCS Upload: POST /upload/storage/v1/b/{bucket}/o?uploadType=media&name=...
	uploadPrefix := "/upload/storage/v1/b/" + url.PathEscape(m.bucket) + "/o"
	if r.Method == http.MethodPost && rawPath == uploadPrefix {
		m.handleGCSUpload(w, r)
		return
	}

	// 2. GCS List / Download / Delete: /storage/v1/b/{bucket}/o...
	storagePrefix := "/storage/v1/b/" + url.PathEscape(m.bucket) + "/o"
	if rawPath == storagePrefix && r.Method == http.MethodGet {
		m.handleGCSList(w, r)
		return
	}
	if strings.HasPrefix(rawPath, storagePrefix+"/") {
		escapedObj := strings.TrimPrefix(rawPath, storagePrefix+"/")
		objName, err := url.PathUnescape(escapedObj)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet:
			m.handleGCSDownload(w, objName)
		case http.MethodDelete:
			m.handleGCSDelete(w, objName)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}

	// 3. Vertex AI BatchPredictionJobs REST API
	if strings.HasPrefix(rawPath, "/projects/") {
		m.handleVertex(w, r, rawPath)
		return
	}

	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"unknown route"}}`))
}

func (m *mockGCPBatchServer) handleGCSUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("uploadType") != "media" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"uploadType=media required"}}`))
		return
	}
	objName := q.Get("name")
	if objName == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	m.mu.Lock()
	barrier := m.atomicUploadBarrier
	arrived := m.atomicUploadArrived
	errStatus := m.gcsUploadErrStatus
	m.mu.Unlock()

	if errStatus != 0 {
		w.WriteHeader(errStatus)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"injected gcs upload error"}}`, errStatus)
		return
	}

	if q.Get("ifGenerationMatch") == "0" && barrier != nil {
		if arrived != nil {
			arrived <- struct{}{}
		}
		<-barrier
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if q.Get("ifGenerationMatch") == "0" {
		m.ifGenerationMatchZeroCalls++
		if _, exists := m.objects[objName]; exists {
			m.preconditionFailures++
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte(`{"error":{"code":412,"status":"FAILED_PRECONDITION","message":"object already exists"}}`))
			return
		}
	}
	cp := make([]byte, len(body))
	copy(cp, body)
	m.objects[objName] = cp
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"name": objName, "bucket": m.bucket})
}

func (m *mockGCPBatchServer) handleGCSDownload(w http.ResponseWriter, objName string) {
	m.mu.Lock()
	data, ok := m.objects[objName]
	m.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"No such object"}}`))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (m *mockGCPBatchServer) handleGCSDelete(w http.ResponseWriter, objName string) {
	m.mu.Lock()
	_, ok := m.objects[objName]
	delete(m.objects, objName)
	m.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockGCPBatchServer) handleGCSList(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	errStatus := m.gcsListErrStatus
	pageSize := m.listPageSize
	prefix := r.URL.Query().Get("prefix")
	var matched []string
	for name := range m.objects {
		if strings.HasPrefix(name, prefix) {
			matched = append(matched, name)
		}
	}
	m.mu.Unlock()

	if errStatus != 0 {
		w.WriteHeader(errStatus)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"injected gcs list error"}}`, errStatus)
		return
	}

	sort.Strings(matched)
	start := 0
	if rawTok := r.URL.Query().Get("pageToken"); rawTok != "" {
		if parsed, err := strconv.Atoi(rawTok); err == nil && parsed >= 0 && parsed <= len(matched) {
			start = parsed
		}
	}
	end := len(matched)
	nextToken := ""
	if pageSize > 0 && start+pageSize < len(matched) {
		end = start + pageSize
		nextToken = strconv.Itoa(end)
	}

	items := make([]map[string]string, 0, end-start)
	for _, name := range matched[start:end] {
		items = append(items, map[string]string{"name": name})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind":          "storage#objects",
		"nextPageToken": nextToken,
		"items":         items,
	})
}

func (m *mockGCPBatchServer) handleVertex(w http.ResponseWriter, r *http.Request, rawPath string) {
	// POST /projects/{project}/locations/{location}/batchPredictionJobs
	if r.Method == http.MethodPost && strings.HasSuffix(rawPath, "/batchPredictionJobs") {
		m.mu.Lock()
		errStatus := m.vertexCreateErrStatus
		errBody := m.vertexCreateErrBody
		m.mu.Unlock()
		if errStatus != 0 {
			w.WriteHeader(errStatus)
			if errBody != "" {
				_, _ = w.Write([]byte(errBody))
			}
			return
		}

		var req vertexBatchJobRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		parts := strings.Split(strings.TrimPrefix(rawPath, "/"), "/")
		// projects / {p} / locations / {loc} / batchPredictionJobs
		location := ""
		if len(parts) >= 4 {
			location = parts[3]
		}

		m.mu.Lock()
		m.nextJobSeq++
		jobName := fmt.Sprintf("%s/%d", strings.TrimPrefix(rawPath, "/"), m.nextJobSeq)
		rec := &mockVertexJobRecord{
			Name:         jobName,
			DisplayName:  req.DisplayName,
			Model:        req.Model,
			State:        "JOB_STATE_PENDING",
			CreateTime:   time.Now().UTC().Format(time.RFC3339Nano),
			InputConfig:  req.InputConfig,
			OutputConfig: req.OutputConfig,
			Location:     location,
		}
		m.jobs[jobName] = rec
		m.createdJobRequests = append(m.createdJobRequests, req)
		m.createdLocations = append(m.createdLocations, location)
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rec)
		return
	}

	// POST /projects/{project}/locations/{location}/batchPredictionJobs/{id}:cancel
	if r.Method == http.MethodPost && strings.HasSuffix(rawPath, ":cancel") {
		jobName := strings.TrimSuffix(strings.TrimPrefix(rawPath, "/"), ":cancel")
		m.mu.Lock()
		rec, ok := m.jobs[jobName]
		if ok {
			rec.State = "JOB_STATE_CANCELLING"
			rec.UpdateTime = time.Now().UTC().Format(time.RFC3339)
			m.cancelCalls = append(m.cancelCalls, jobName)
		}
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
		return
	}

	// GET /projects/{project}/locations/{location}/batchPredictionJobs/{id}
	if r.Method == http.MethodGet && strings.Contains(rawPath, "/batchPredictionJobs/") {
		jobName := strings.TrimPrefix(rawPath, "/")
		m.mu.Lock()
		rec, ok := m.jobs[jobName]
		var snap mockVertexJobRecord
		if ok {
			snap = *rec
		}
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"job not found"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&snap)
		return
	}

	w.WriteHeader(http.StatusNotFound)
}

func (m *mockGCPBatchServer) setJobState(jobName, state string, stats *mockVertexCompletionStat, rpcErr *vertexRPCStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.jobs[jobName]
	if rec == nil {
		return
	}
	rec.State = state
	rec.CompletionStats = stats
	rec.Error = rpcErr
	now := time.Now().UTC().Format(time.RFC3339)
	rec.UpdateTime = now
	if mapVertexStateToAnthropic(state) == "ended" {
		rec.EndTime = now
	}
}

func (m *mockGCPBatchServer) putObject(name string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	m.objects[name] = cp
}

func (m *mockGCPBatchServer) getObject(name string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[name]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, true
}

func (m *mockGCPBatchServer) objectCountWithPrefix(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

func newTestBatchClient(t *testing.T, mock *mockGCPBatchServer, mutate func(*BatchConfig)) *VertexBatchClient {
	t.Helper()
	cfg := BatchConfig{
		Project:        "test-gcp-project",
		Region:         "us-east5",
		GeminiRegion:   "global",
		Bucket:         mock.bucket,
		APIBaseURL:     mock.server.URL,
		StorageBaseURL: mock.server.URL,
		HTTPClient:     mock.server.Client(),
		TokenSource:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: mock.expectedToken}),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	client, err := NewVertexBatchClient(cfg)
	require.NoError(t, err)
	return client
}

func TestVertexBatchHelpersAndURLs(t *testing.T) {
	assert.True(t, IsVertexBatchID("msgbatch_vtx_123456"))
	assert.False(t, IsVertexBatchID("msgbatch_01abcdef"))
	assert.False(t, IsVertexBatchID(""))

	modelCases := []struct {
		model    string
		wantOK   bool
		wantKind string
		wantRes  string
	}{
		{"claude-sonnet-4-6", true, batchKindClaude, "claude-sonnet-4-6"},
		{"vertex/claude-sonnet-4-5-20250929", true, batchKindClaude, "claude-sonnet-4-5@20250929"},
		{"vertex_ai/claude-haiku-4.5-20251001", true, batchKindClaude, "claude-haiku-4-5@20251001"},
		{"publishers/anthropic/models/claude-opus-4-8", true, batchKindClaude, "claude-opus-4-8"},
		{"claude-sonnet-latest", true, batchKindClaude, "claude-sonnet-5-5"},
		{"claude-3.5-sonnet-v2@20241022", true, batchKindClaude, "claude-3-5-sonnet-v2@20241022"},
		{"gemini-2.5-pro", true, batchKindGemini, "gemini-2.5-pro"},
		{"vertex/gemini-3.8-flash", true, batchKindGemini, "gemini-3.8-flash"},
		{"vertex_ai/gemini-2.5-flash", true, batchKindGemini, "gemini-2.5-flash"},
		{"publishers/google/models/gemini-2.5-flash-lite", true, batchKindGemini, "gemini-2.5-flash-lite"},
		{"gpt-5", false, "", ""},
		{"o3-mini", false, "", ""},
		{"", false, "", ""},
		{"claude-sonnet-4-6/../evil", false, "", ""},
		{"gemini-2.5-pro?inject=1", false, "", ""},
	}
	for _, tc := range modelCases {
		assert.Equal(t, tc.wantOK, SupportsModel(tc.model), "SupportsModel(%q)", tc.model)
		kind, res, ok := classifyVertexBatchModel(tc.model)
		assert.Equal(t, tc.wantOK, ok, "classify(%q)", tc.model)
		assert.Equal(t, tc.wantKind, kind, "kind(%q)", tc.model)
		assert.Equal(t, tc.wantRes, res, "resolved(%q)", tc.model)
	}

	c, err := NewVertexBatchClient(BatchConfig{
		Project: "proj-1",
		Bucket:  "bucket-1",
	})
	require.NoError(t, err)
	assert.Equal(t, DefaultClaudeBatchRegion, c.cfg.Region)
	assert.Equal(t, DefaultGeminiBatchRegion, c.cfg.GeminiRegion)
	assert.Equal(t, DefaultBatchMaxRequests, c.cfg.MaxRequests)
	assert.Equal(t, "https://us-east5-aiplatform.googleapis.com/v1", c.vertexBaseURL("us-east5"))
	assert.Equal(t, "https://aiplatform.googleapis.com/v1", c.vertexBaseURL("global"))
	assert.Equal(t, "https://storage.googleapis.com", c.storageBaseURL())
}

func TestNewVertexBatchClientValidation(t *testing.T) {
	_, err := NewVertexBatchClient(BatchConfig{Bucket: "b"})
	require.ErrorContains(t, err, "project")

	_, err = NewVertexBatchClient(BatchConfig{Project: "p"})
	require.ErrorContains(t, err, "bucket")

	_, err = NewVertexBatchClient(BatchConfig{Project: "p/../x", Bucket: "b"})
	require.ErrorContains(t, err, "project")

	_, err = NewVertexBatchClient(BatchConfig{Project: "p", Bucket: "b/nested"})
	require.ErrorContains(t, err, "bucket")

	_, err = NewVertexBatchClient(BatchConfig{Project: "p", Bucket: "b", Region: "us/east5"})
	require.ErrorContains(t, err, "region")

	_, err = NewVertexBatchClient(BatchConfig{Project: "p", Bucket: "b", GeminiRegion: "global?x=1"})
	require.ErrorContains(t, err, "gemini region")
}

func TestClaudeBatchFullLifecycleAndAtomicSingleBilling(t *testing.T) {
	ctx := context.Background()
	mock := newMockGCPBatchServer(t, "ogem-batch-bucket")
	mock.listPageSize = 2 // Exercise GCS nextPageToken pagination too!

	var billingCount atomic.Int32
	var billingMu sync.Mutex
	var capturedSummary BatchBillingSummary

	client := newTestBatchClient(t, mock, func(cfg *BatchConfig) {
		cfg.OnBatchCompleted = func(_ context.Context, summary BatchBillingSummary) {
			billingCount.Add(1)
			billingMu.Lock()
			capturedSummary = summary
			billingMu.Unlock()
		}
	})

	// 1. Create Claude-on-Vertex batch (with mixed provider prefix forms resolving to same canonical model).
	createPayload := `{
		"requests": [
			{
				"custom_id": "claude-req-1",
				"params": {
					"model": "vertex/claude-sonnet-4-5-20250929",
					"max_tokens": 256,
					"stream": true,
					"system": "Be brief.",
					"messages": [{"role": "user", "content": "Hello 1"}]
				}
			},
			{
				"custom_id": "claude-req-2",
				"params": {
					"model": "claude-sonnet-4-5-20250929",
					"max_tokens": 256,
					"messages": [{"role": "user", "content": "Hello 2"}]
				}
			},
			{
				"custom_id": "claude-req-3",
				"params": {
					"model": "vertex_ai/claude-sonnet-4-5@20250929",
					"max_tokens": 256,
					"messages": [{"role": "user", "content": "Hello 3"}]
				}
			}
		]
	}`

	createdRaw, err := client.CreateMessageBatch(ctx, []byte(createPayload), "message-batches-2024-09-24")
	require.NoError(t, err)

	var createdBatch anthropicMessageBatch
	require.NoError(t, json.Unmarshal(createdRaw, &createdBatch))
	assert.True(t, IsVertexBatchID(createdBatch.ID))
	assert.Equal(t, "message_batch", createdBatch.Type)
	assert.Equal(t, "in_progress", createdBatch.ProcessingStatus)
	assert.Equal(t, int64(3), createdBatch.RequestCounts.Processing)
	assert.Nil(t, createdBatch.ResultsURL)
	assert.Nil(t, createdBatch.EndedAt)

	createdAt, err := time.Parse(time.RFC3339, createdBatch.CreatedAt)
	require.NoError(t, err)
	expiresAt, err := time.Parse(time.RFC3339, createdBatch.ExpiresAt)
	require.NoError(t, err)
	assert.Equal(t, 24*time.Hour, expiresAt.Sub(createdAt))

	// Ensure Anthropic Go SDK can also decode the response cleanly.
	var sdkBatch anthropic.MessageBatch
	require.NoError(t, json.Unmarshal(createdRaw, &sdkBatch))
	assert.Equal(t, createdBatch.ID, sdkBatch.ID)

	// Verify Vertex submission details & uploaded GCS input.jsonl / meta.json.
	mock.mu.Lock()
	require.Len(t, mock.createdJobRequests, 1)
	submitted := mock.createdJobRequests[0]
	submittedLoc := mock.createdLocations[0]
	mock.mu.Unlock()

	assert.Equal(t, "us-east5", submittedLoc)
	assert.Equal(t, createdBatch.ID, submitted.DisplayName)
	assert.Equal(t, "publishers/anthropic/models/claude-sonnet-4-5@20250929", submitted.Model)
	assert.Equal(t, "jsonl", submitted.InputConfig.InstancesFormat)
	assert.Equal(t, []string{"gs://ogem-batch-bucket/batches/" + createdBatch.ID + "/input.jsonl"}, submitted.InputConfig.GCSSource.URIs)
	assert.Equal(t, "jsonl", submitted.OutputConfig.PredictionsFormat)
	assert.Equal(t, "gs://ogem-batch-bucket/batches/"+createdBatch.ID+"/output/", submitted.OutputConfig.GCSDestination.OutputURIPrefix)

	inputBytes, ok := mock.getObject(batchInputObject(createdBatch.ID))
	require.True(t, ok)
	inputLines := strings.Split(strings.TrimSpace(string(inputBytes)), "\n")
	require.Len(t, inputLines, 3)

	var firstRow struct {
		CustomID string         `json:"custom_id"`
		Request  map[string]any `json:"request"`
	}
	require.NoError(t, json.Unmarshal([]byte(inputLines[0]), &firstRow))
	assert.Equal(t, "claude-req-1", firstRow.CustomID)
	assert.Equal(t, VertexAnthropicVersion, firstRow.Request["anthropic_version"])
	assert.NotContains(t, firstRow.Request, "model")
	assert.NotContains(t, firstRow.Request, "stream")

	metaBytes, ok := mock.getObject(batchMetaObject(createdBatch.ID))
	require.True(t, ok)
	var manifest batchManifest
	require.NoError(t, json.Unmarshal(metaBytes, &manifest))
	assert.Equal(t, batchKindClaude, manifest.Kind)
	assert.Equal(t, "claude-sonnet-4-5@20250929", manifest.Model)
	assert.Equal(t, 3, manifest.RequestCount)
	assert.Equal(t, []string{"claude-req-1", "claude-req-2", "claude-req-3"}, manifest.CustomIDs)

	// 2. GetMessageBatch while RUNNING: still in_progress, no results_url, no billing.
	mock.setJobState(manifest.JobName, "JOB_STATE_RUNNING", nil, nil)
	runningRaw, err := client.GetMessageBatch(ctx, createdBatch.ID, "")
	require.NoError(t, err)
	var runningBatch anthropicMessageBatch
	require.NoError(t, json.Unmarshal(runningRaw, &runningBatch))
	assert.Equal(t, "in_progress", runningBatch.ProcessingStatus)
	assert.Nil(t, runningBatch.ResultsURL)
	assert.Equal(t, int32(0), billingCount.Load())

	// 3. Transition job to SUCCEEDED and populate two output JSONL shards in GCS.
	shard1 := strings.Join([]string{
		`{"custom_id":"claude-req-1","status":"","response":{"id":"msg_vrtx_1","type":"message","role":"assistant","model":"claude-sonnet-4-5@20250929","content":[{"type":"text","text":"Hi 1"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":100,"output_tokens":40,"cache_creation_input_tokens":20,"cache_read_input_tokens":10}}}`,
		`{"custom_id":"claude-req-2","status":"","response":{"id":"msg_vrtx_2","type":"message","role":"assistant","model":"claude-sonnet-4-5@20250929","content":[{"type":"text","text":"Hi 2"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":50,"output_tokens":25}}}`,
	}, "\n") + "\n"
	shard2 := `{"custom_id":"claude-req-3","status":"INVALID_ARGUMENT: prompt exceeded context window"}` + "\n"

	mock.putObject(batchOutputPrefix(createdBatch.ID)+"prediction-model-001/000000000000.jsonl", []byte(shard1))
	mock.putObject(batchOutputPrefix(createdBatch.ID)+"prediction-model-001/000000000001.jsonl", []byte(shard2))
	mock.putObject(batchOutputPrefix(createdBatch.ID)+"prediction-model-001/prediction.errors_stats-00000", []byte(`{}`))
	mock.setJobState(manifest.JobName, "JOB_STATE_SUCCEEDED", &mockVertexCompletionStat{
		SuccessfulCount: "2",
		FailedCount:     "1",
		IncompleteCount: "0",
	}, nil)

	// 4. Atomic single-billing race test: 6 concurrent GetMessageBatch calls race on ifGenerationMatch=0.
	const racers = 6
	barrier := make(chan struct{})
	arrived := make(chan struct{}, racers)
	mock.mu.Lock()
	mock.atomicUploadBarrier = barrier
	mock.atomicUploadArrived = arrived
	mock.mu.Unlock()

	var wg sync.WaitGroup
	errCh := make(chan error, racers)
	respCh := make(chan anthropicMessageBatch, racers)

	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, gErr := client.GetMessageBatch(ctx, createdBatch.ID, "")
			if gErr != nil {
				errCh <- gErr
				return
			}
			var b anthropicMessageBatch
			if uErr := json.Unmarshal(raw, &b); uErr != nil {
				errCh <- uErr
				return
			}
			respCh <- b
		}()
	}

	// Wait until every racer reaches the atomic ifGenerationMatch=0 GCS upload, then release together.
	for i := 0; i < racers; i++ {
		<-arrived
	}
	close(barrier)
	wg.Wait()
	close(errCh)
	close(respCh)

	for rErr := range errCh {
		require.NoError(t, rErr)
	}
	for b := range respCh {
		assert.Equal(t, "ended", b.ProcessingStatus)
		assert.Equal(t, int64(2), b.RequestCounts.Succeeded)
		assert.Equal(t, int64(1), b.RequestCounts.Errored)
		require.NotNil(t, b.ResultsURL)
		assert.Equal(t, "/v1/messages/batches/"+createdBatch.ID+"/results", *b.ResultsURL)
		assert.NotNil(t, b.EndedAt)
	}

	// Verify OnBatchCompleted fired EXACTLY ONCE with 5 atomic 412 conflicts and exact aggregated usage!
	assert.Equal(t, int32(1), billingCount.Load())
	mock.mu.Lock()
	assert.Equal(t, racers, mock.ifGenerationMatchZeroCalls)
	assert.Equal(t, racers-1, mock.preconditionFailures)
	mock.atomicUploadBarrier = nil
	mock.atomicUploadArrived = nil
	mock.mu.Unlock()

	billingMu.Lock()
	assert.Equal(t, createdBatch.ID, capturedSummary.BatchID)
	assert.Equal(t, manifest.JobName, capturedSummary.JobName)
	assert.Equal(t, batchKindClaude, capturedSummary.Kind)
	assert.Equal(t, "claude-sonnet-4-5@20250929", capturedSummary.Model)
	assert.Equal(t, 3, capturedSummary.RequestCount)
	assert.Equal(t, 2, capturedSummary.SucceededCount)
	assert.Equal(t, 1, capturedSummary.ErroredCount)
	assert.Equal(t, int64(150), capturedSummary.InputTokens)
	assert.Equal(t, int64(65), capturedSummary.OutputTokens)
	assert.Equal(t, int64(20), capturedSummary.CacheCreationInputTokens)
	assert.Equal(t, int64(10), capturedSummary.CacheReadInputTokens)
	assert.Equal(t, int64(245), capturedSummary.TotalTokens)
	billingMu.Unlock()

	// 5. GetMessageBatchResults: streams both shards, normalizes succeeded + errored rows, does NOT double-bill.
	rc, err := client.GetMessageBatchResults(ctx, createdBatch.ID, "")
	require.NoError(t, err)
	resultData, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	assert.Equal(t, int32(1), billingCount.Load(), "GetMessageBatchResults must not double-bill")

	resultLines := strings.Split(strings.TrimSpace(string(resultData)), "\n")
	require.Len(t, resultLines, 3)

	var r1, r2, r3 anthropic.MessageBatchIndividualResponse
	require.NoError(t, json.Unmarshal([]byte(resultLines[0]), &r1))
	require.NoError(t, json.Unmarshal([]byte(resultLines[1]), &r2))
	require.NoError(t, json.Unmarshal([]byte(resultLines[2]), &r3))

	assert.Equal(t, "claude-req-1", r1.CustomID)
	assert.Equal(t, "succeeded", r1.Result.Type)
	assert.Equal(t, "Hi 1", r1.Result.Message.Content[0].Text)
	assert.Equal(t, int64(100), r1.Result.Message.Usage.InputTokens)

	assert.Equal(t, "claude-req-2", r2.CustomID)
	assert.Equal(t, "succeeded", r2.Result.Type)
	assert.Equal(t, "Hi 2", r2.Result.Message.Content[0].Text)

	assert.Equal(t, "claude-req-3", r3.CustomID)
	assert.Equal(t, "errored", r3.Result.Type)
	assert.Contains(t, r3.Result.Error.RawJSON(), "invalid_request_error")
	assert.Contains(t, r3.Result.Error.RawJSON(), "prompt exceeded context window")

	// 6. Create a second batch, cancel it, and test ListMessageBatches pagination.
	time.Sleep(10 * time.Millisecond)
	createdRaw2, err := client.CreateMessageBatch(ctx, []byte(`{
		"requests": [
			{"custom_id": "c2", "params": {"model": "claude-sonnet-4-6", "max_tokens": 64, "messages": [{"role": "user", "content": "Cancel me"}]}}
		]
	}`), "")
	require.NoError(t, err)
	var batch2 anthropicMessageBatch
	require.NoError(t, json.Unmarshal(createdRaw2, &batch2))

	cancelRaw, err := client.CancelMessageBatch(ctx, batch2.ID, "")
	require.NoError(t, err)
	var canceledBatch anthropicMessageBatch
	require.NoError(t, json.Unmarshal(cancelRaw, &canceledBatch))
	assert.Equal(t, "canceling", canceledBatch.ProcessingStatus)
	assert.NotNil(t, canceledBatch.CancelInitiatedAt)

	// List page 1 (limit=1 -> newest batch2 first, has_more=true).
	listRaw1, err := client.ListMessageBatches(ctx, "limit=1", "")
	require.NoError(t, err)
	var listPage1 anthropicBatchList
	require.NoError(t, json.Unmarshal(listRaw1, &listPage1))
	require.Len(t, listPage1.Data, 1)
	assert.True(t, listPage1.HasMore)
	assert.Equal(t, batch2.ID, listPage1.Data[0].ID)
	require.NotNil(t, listPage1.FirstID)
	require.NotNil(t, listPage1.LastID)
	assert.Equal(t, batch2.ID, *listPage1.FirstID)

	// List page 2 (after_id=batch2.ID -> older createdBatch, has_more=false).
	listRaw2, err := client.ListMessageBatches(ctx, "limit=1&after_id="+batch2.ID, "")
	require.NoError(t, err)
	var listPage2 anthropicBatchList
	require.NoError(t, json.Unmarshal(listRaw2, &listPage2))
	require.Len(t, listPage2.Data, 1)
	assert.False(t, listPage2.HasMore)
	assert.Equal(t, createdBatch.ID, listPage2.Data[0].ID)

	// 7. Delete first batch and confirm all GCS artifacts removed + subsequent Get returns 404.
	delRaw, err := client.DeleteMessageBatch(ctx, createdBatch.ID, "")
	require.NoError(t, err)
	var deleted anthropic.DeletedMessageBatch
	require.NoError(t, json.Unmarshal(delRaw, &deleted))
	assert.Equal(t, createdBatch.ID, deleted.ID)
	assert.Equal(t, "message_batch_deleted", string(deleted.Type))
	assert.Equal(t, 0, mock.objectCountWithPrefix(batchPrefix(createdBatch.ID)))

	_, err = client.GetMessageBatch(ctx, createdBatch.ID, "")
	var httpErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotFound, httpErr.StatusCode)
}

func TestGeminiBatchDualParamsAndResultNormalization(t *testing.T) {
	ctx := context.Background()
	mock := newMockGCPBatchServer(t, "ogem-gemini-batch")

	var billingCalls atomic.Int32
	var billedSummary BatchBillingSummary
	client := newTestBatchClient(t, mock, func(cfg *BatchConfig) {
		cfg.OnBatchCompleted = func(_ context.Context, summary BatchBillingSummary) {
			billingCalls.Add(1)
			billedSummary = summary
		}
	})

	pngB64 := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})

	// Mix OpenAI Chat Completions params AND Anthropic Messages params in the same Gemini batch!
	createPayload := fmt.Sprintf(`{
		"requests": [
			{
				"custom_id": "gem-openai-1",
				"params": {
					"model": "vertex_ai/gemini-2.5-flash",
					"messages": [
						{"role": "system", "content": "Respond in JSON only."},
						{"role": "user", "content": [
							{"type": "text", "text": "Describe this image."},
							{"type": "image_url", "image_url": {"url": "data:image/png;base64,%s"}}
						]}
					],
					"max_tokens": 512,
					"temperature": 0.25,
					"top_p": 0.9,
					"stop": ["DONE"],
					"response_format": {
						"type": "json_schema",
						"json_schema": {
							"name": "answer",
							"schema": {
								"type": "object",
								"properties": {"label": {"type": "string"}},
								"required": ["label"]
							}
						}
					},
					"tools": [
						{
							"type": "function",
							"function": {
								"name": "lookup",
								"description": "Lookup item",
								"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}
							}
						}
					],
					"tool_choice": "auto"
				}
			},
			{
				"custom_id": "gem-anthropic-2",
				"params": {
					"model": "gemini-2.5-flash",
					"system": [{"type": "text", "text": "You are a weather bot."}],
					"messages": [
						{"role": "user", "content": [{"type": "text", "text": "Weather in Seoul?"}]}
					],
					"max_tokens": 256,
					"top_k": 32,
					"stop_sequences": ["END"],
					"thinking": {"type": "enabled", "budget_tokens": 1024},
					"tools": [
						{
							"name": "get_weather",
							"description": "Get weather",
							"input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}
						}
					],
					"tool_choice": {"type": "tool", "name": "get_weather"}
				}
			},
			{
				"custom_id": "gem-err-3",
				"params": {
					"model": "vertex/gemini-2.5-flash",
					"messages": [{"role": "user", "content": "Trigger row error"}]
				}
			},
			{
				"custom_id": "gem-blocked-4",
				"params": {
					"model": "gemini-2.5-flash",
					"messages": [{"role": "user", "content": "Blocked prompt"}]
				}
			}
		]
	}`, pngB64)

	createdRaw, err := client.CreateMessageBatch(ctx, []byte(createPayload), "")
	require.NoError(t, err)

	var batch anthropicMessageBatch
	require.NoError(t, json.Unmarshal(createdRaw, &batch))
	assert.True(t, IsVertexBatchID(batch.ID))
	assert.Equal(t, "in_progress", batch.ProcessingStatus)

	// Verify Vertex Gemini submission used global location + publishers/google/models/gemini-2.5-flash.
	mock.mu.Lock()
	require.Len(t, mock.createdJobRequests, 1)
	jobReq := mock.createdJobRequests[0]
	loc := mock.createdLocations[0]
	mock.mu.Unlock()
	assert.Equal(t, "global", loc)
	assert.Equal(t, "publishers/google/models/gemini-2.5-flash", jobReq.Model)

	// Inspect uploaded Gemini GenerateContent JSONL rows.
	inputRaw, ok := mock.getObject(batchInputObject(batch.ID))
	require.True(t, ok)
	lines := strings.Split(strings.TrimSpace(string(inputRaw)), "\n")
	require.Len(t, lines, 4)

	var row1 struct {
		CustomID string             `json:"custom_id"`
		Request  geminiBatchRequest `json:"request"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &row1))
	assert.Equal(t, "gem-openai-1", row1.CustomID)
	require.NotNil(t, row1.Request.SystemInstruction)
	assert.Equal(t, "Respond in JSON only.", row1.Request.SystemInstruction.Parts[0].Text)
	require.Len(t, row1.Request.Contents, 1)
	assert.Equal(t, "user", row1.Request.Contents[0].Role)
	require.Len(t, row1.Request.Contents[0].Parts, 2)
	assert.Equal(t, "Describe this image.", row1.Request.Contents[0].Parts[0].Text)
	require.NotNil(t, row1.Request.Contents[0].Parts[1].InlineData)
	assert.Equal(t, "image/png", row1.Request.Contents[0].Parts[1].InlineData.MIMEType)
	require.NotNil(t, row1.Request.GenerationConfig)
	assert.Equal(t, int32(512), *row1.Request.GenerationConfig.MaxOutputTokens)
	assert.InDelta(t, 0.25, *row1.Request.GenerationConfig.Temperature, 1e-6)
	assert.InDelta(t, 0.9, *row1.Request.GenerationConfig.TopP, 1e-6)
	assert.Equal(t, []string{"DONE"}, row1.Request.GenerationConfig.StopSequences)
	assert.Equal(t, "application/json", row1.Request.GenerationConfig.ResponseMIMEType)
	assert.NotNil(t, row1.Request.GenerationConfig.ResponseJSONSchema)
	require.Len(t, row1.Request.Tools, 1)
	assert.Equal(t, "lookup", row1.Request.Tools[0].FunctionDeclarations[0].Name)
	require.NotNil(t, row1.Request.ToolConfig)
	assert.Equal(t, "AUTO", row1.Request.ToolConfig.FunctionCallingConfig.Mode)

	var row2 struct {
		CustomID string             `json:"custom_id"`
		Request  geminiBatchRequest `json:"request"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &row2))
	assert.Equal(t, "gem-anthropic-2", row2.CustomID)
	require.NotNil(t, row2.Request.SystemInstruction)
	assert.Equal(t, "You are a weather bot.", row2.Request.SystemInstruction.Parts[0].Text)
	require.NotNil(t, row2.Request.GenerationConfig)
	assert.Equal(t, int32(256), *row2.Request.GenerationConfig.MaxOutputTokens)
	assert.Equal(t, int32(32), *row2.Request.GenerationConfig.TopK)
	assert.Equal(t, []string{"END"}, row2.Request.GenerationConfig.StopSequences)
	require.NotNil(t, row2.Request.GenerationConfig.ThinkingConfig)
	assert.True(t, row2.Request.GenerationConfig.ThinkingConfig.IncludeThoughts)
	assert.Equal(t, int32(1024), *row2.Request.GenerationConfig.ThinkingConfig.ThinkingBudget)
	require.NotNil(t, row2.Request.ToolConfig)
	assert.Equal(t, "ANY", row2.Request.ToolConfig.FunctionCallingConfig.Mode)
	assert.Equal(t, []string{"get_weather"}, row2.Request.ToolConfig.FunctionCallingConfig.AllowedFunctionNames)

	// Load manifest and write Vertex Gemini prediction output JSONL directly (testing billing via GetMessageBatchResults directly!).
	metaBytes, ok := mock.getObject(batchMetaObject(batch.ID))
	require.True(t, ok)
	var manifest batchManifest
	require.NoError(t, json.Unmarshal(metaBytes, &manifest))

	geminiOut := strings.Join([]string{
		`{"custom_id":"gem-openai-1","status":"","response":{"responseId":"resp_gem_1","modelVersion":"gemini-2.5-flash-001","candidates":[{"content":{"role":"model","parts":[{"text":"Thinking step","thought":true,"thoughtSignature":"sig123"},{"text":"{\"label\":\"cat\"}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":40,"candidatesTokenCount":12,"totalTokenCount":60,"cachedContentTokenCount":5,"thoughtsTokenCount":8}}}`,
		`{"custom_id":"gem-anthropic-2","status":"","response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_w1","name":"get_weather","args":{"city":"Seoul"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":10,"totalTokenCount":30}}}`,
		`{"custom_id":"gem-err-3","status":{"code":8,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded for row"}}`,
		`{"custom_id":"gem-blocked-4","status":"","response":{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":0,"totalTokenCount":10}}}`,
	}, "\n") + "\n"

	mock.putObject(batchOutputPrefix(batch.ID)+"predictions.jsonl", []byte(geminiOut))
	mock.setJobState(manifest.JobName, "JOB_STATE_SUCCEEDED", &mockVertexCompletionStat{
		SuccessfulCount: "3",
		FailedCount:     "1",
	}, nil)

	// Call GetMessageBatchResults directly (before GetMessageBatch!) to verify billing fires once from results stream.
	rc, err := client.GetMessageBatchResults(ctx, batch.ID, "")
	require.NoError(t, err)
	streamed, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	outLines := strings.Split(strings.TrimSpace(string(streamed)), "\n")
	require.Len(t, outLines, 4)

	// Row 1: succeeded with thinking + text + both Anthropic and OpenAI-compatible usage fields.
	var parsed1 struct {
		CustomID string `json:"custom_id"`
		Result   struct {
			Type    string `json:"type"`
			Message struct {
				ID         string           `json:"id"`
				Type       string           `json:"type"`
				Role       string           `json:"role"`
				Model      string           `json:"model"`
				Content    []map[string]any `json:"content"`
				StopReason string           `json:"stop_reason"`
				Usage      struct {
					InputTokens          int64 `json:"input_tokens"`
					OutputTokens         int64 `json:"output_tokens"`
					CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
					PromptTokens         int64 `json:"prompt_tokens"`
					CompletionTokens     int64 `json:"completion_tokens"`
					TotalTokens          int64 `json:"total_tokens"`
					ReasoningTokens      int64 `json:"reasoning_tokens"`
				} `json:"usage"`
			} `json:"message"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(outLines[0]), &parsed1))
	assert.Equal(t, "gem-openai-1", parsed1.CustomID)
	assert.Equal(t, "succeeded", parsed1.Result.Type)
	assert.Equal(t, "resp_gem_1", parsed1.Result.Message.ID)
	assert.Equal(t, "message", parsed1.Result.Message.Type)
	assert.Equal(t, "assistant", parsed1.Result.Message.Role)
	assert.Equal(t, "gemini-2.5-flash-001", parsed1.Result.Message.Model)
	assert.Equal(t, "end_turn", parsed1.Result.Message.StopReason)
	require.Len(t, parsed1.Result.Message.Content, 2)
	assert.Equal(t, "thinking", parsed1.Result.Message.Content[0]["type"])
	assert.Equal(t, "Thinking step", parsed1.Result.Message.Content[0]["thinking"])
	assert.Equal(t, "text", parsed1.Result.Message.Content[1]["type"])
	assert.Equal(t, `{"label":"cat"}`, parsed1.Result.Message.Content[1]["text"])
	assert.Equal(t, int64(40), parsed1.Result.Message.Usage.InputTokens)
	assert.Equal(t, int64(12), parsed1.Result.Message.Usage.OutputTokens)
	assert.Equal(t, int64(5), parsed1.Result.Message.Usage.CacheReadInputTokens)
	assert.Equal(t, int64(40), parsed1.Result.Message.Usage.PromptTokens)
	assert.Equal(t, int64(12), parsed1.Result.Message.Usage.CompletionTokens)
	assert.Equal(t, int64(60), parsed1.Result.Message.Usage.TotalTokens)
	assert.Equal(t, int64(8), parsed1.Result.Message.Usage.ReasoningTokens)

	// Row 2: tool_use block & stop_reason == "tool_use".
	var parsed2 anthropic.MessageBatchIndividualResponse
	require.NoError(t, json.Unmarshal([]byte(outLines[1]), &parsed2))
	assert.Equal(t, "gem-anthropic-2", parsed2.CustomID)
	assert.Equal(t, "succeeded", parsed2.Result.Type)
	assert.Equal(t, "tool_use", string(parsed2.Result.Message.StopReason))
	require.Len(t, parsed2.Result.Message.Content, 1)
	assert.Equal(t, "tool_use", parsed2.Result.Message.Content[0].Type)
	assert.Equal(t, "call_w1", parsed2.Result.Message.Content[0].ID)
	assert.Equal(t, "get_weather", parsed2.Result.Message.Content[0].Name)

	// Row 3: errored row mapped to Anthropic errored envelope.
	var parsed3 anthropic.MessageBatchIndividualResponse
	require.NoError(t, json.Unmarshal([]byte(outLines[2]), &parsed3))
	assert.Equal(t, "gem-err-3", parsed3.CustomID)
	assert.Equal(t, "errored", parsed3.Result.Type)
	assert.Contains(t, parsed3.Result.Error.RawJSON(), "rate_limit_error")
	assert.Contains(t, parsed3.Result.Error.RawJSON(), "quota exceeded for row")

	// Row 4: prompt safety block mapped to refusal.
	var parsed4 anthropic.MessageBatchIndividualResponse
	require.NoError(t, json.Unmarshal([]byte(outLines[3]), &parsed4))
	assert.Equal(t, "gem-blocked-4", parsed4.CustomID)
	assert.Equal(t, "succeeded", parsed4.Result.Type)
	assert.Equal(t, "refusal", string(parsed4.Result.Message.StopReason))

	// Billing triggered once via GetMessageBatchResults, and subsequent GetMessageBatch does NOT double-bill.
	assert.Equal(t, int32(1), billingCalls.Load())
	assert.Equal(t, batchKindGemini, billedSummary.Kind)
	assert.Equal(t, 3, billedSummary.SucceededCount)
	assert.Equal(t, 1, billedSummary.ErroredCount)
	assert.Equal(t, int64(70), billedSummary.InputTokens)
	assert.Equal(t, int64(22), billedSummary.OutputTokens)
	assert.Equal(t, int64(5), billedSummary.CacheReadInputTokens)
	assert.Equal(t, int64(8), billedSummary.ReasoningTokens)
	assert.Equal(t, int64(100), billedSummary.TotalTokens)

	gotRaw, err := client.GetMessageBatch(ctx, batch.ID, "")
	require.NoError(t, err)
	var gotBatch anthropicMessageBatch
	require.NoError(t, json.Unmarshal(gotRaw, &gotBatch))
	assert.Equal(t, "ended", gotBatch.ProcessingStatus)
	assert.Equal(t, int32(1), billingCalls.Load(), "GetMessageBatch after results must not double-bill")
}

func TestBatchValidationTraversalAndUpstreamErrors(t *testing.T) {
	ctx := context.Background()
	mock := newMockGCPBatchServer(t, "ogem-err-bucket")
	client := newTestBatchClient(t, mock, func(cfg *BatchConfig) {
		cfg.MaxRequests = 2
	})

	assertBadRequest := func(t *testing.T, err error, substr string) {
		t.Helper()
		require.Error(t, err)
		var httpErr *provider.HTTPStatusError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.StatusCode)
		if substr != "" {
			assert.Contains(t, strings.ToLower(httpErr.Message), strings.ToLower(substr))
		}
	}

	// 1. CreateMessageBatch validation cases (zero HTTP calls should be made!).
	badPayloads := []struct {
		name    string
		body    string
		wantMsg string
	}{
		{"empty body", "", "required"},
		{"invalid json", "{not-json", "invalid json"},
		{"empty requests", `{"requests":[]}`, "non-empty"},
		{
			"exceeds MaxRequests",
			`{"requests":[
				{"custom_id":"a","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"1"}]}},
				{"custom_id":"b","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"2"}]}},
				{"custom_id":"c","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"3"}]}}
			]}`,
			"exceeds maximum",
		},
		{
			"empty custom_id",
			`{"requests":[{"custom_id":"   ","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"1"}]}}]}`,
			"custom_id",
		},
		{
			"duplicate custom_id",
			`{"requests":[
				{"custom_id":"dup","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"1"}]}},
				{"custom_id":"dup","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"2"}]}}
			]}`,
			"duplicate",
		},
		{
			"unsupported model",
			`{"requests":[{"custom_id":"a","params":{"model":"gpt-5","messages":[{"role":"user","content":"1"}]}}]}`,
			"unsupported",
		},
		{
			"mixed models same family",
			`{"requests":[
				{"custom_id":"a","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"1"}]}},
				{"custom_id":"b","params":{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"2"}]}}
			]}`,
			"mixed models",
		},
		{
			"mixed incompatible families",
			`{"requests":[
				{"custom_id":"a","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"1"}]}},
				{"custom_id":"b","params":{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"2"}]}}
			]}`,
			"mixed models",
		},
		{
			"claude missing messages",
			`{"requests":[{"custom_id":"a","params":{"model":"claude-sonnet-4-6","max_tokens":10}}]}`,
			"messages",
		},
		{
			"gemini only system message",
			`{"requests":[{"custom_id":"a","params":{"model":"gemini-2.5-flash","messages":[{"role":"system","content":"sys"}]}}]}`,
			"non-system",
		},
	}

	for _, tc := range badPayloads {
		t.Run("CreateValidation/"+tc.name, func(t *testing.T) {
			before := mock.totalHTTPRequests.Load()
			_, err := client.CreateMessageBatch(ctx, []byte(tc.body), "")
			assertBadRequest(t, err, tc.wantMsg)
			assert.Equal(t, before, mock.totalHTTPRequests.Load(), "validation error should not hit GCS/Vertex")
		})
	}

	// 2. Path-traversal & malformed batchID validation across all ID-taking methods.
	badIDs := []string{
		"",
		"../etc/passwd",
		"msgbatch_vtx_../secret",
		"batches/msgbatch_vtx_1",
		"msgbatch_vtx_1\\evil",
		"msgbatch_vtx_1?alt=media",
		"msgbatch_vtx_1#frag",
		"msgbatch with spaces",
		strings.Repeat("a", 129),
	}
	for _, id := range badIDs {
		t.Run("InvalidBatchID/"+id, func(t *testing.T) {
			before := mock.totalHTTPRequests.Load()
			_, err := client.GetMessageBatch(ctx, id, "")
			assertBadRequest(t, err, "invalid batch ID")
			_, err = client.CancelMessageBatch(ctx, id, "")
			assertBadRequest(t, err, "invalid batch ID")
			_, err = client.DeleteMessageBatch(ctx, id, "")
			assertBadRequest(t, err, "invalid batch ID")
			_, err = client.GetMessageBatchResults(ctx, id, "")
			assertBadRequest(t, err, "invalid batch ID")
			assert.Equal(t, before, mock.totalHTTPRequests.Load())
		})
	}

	// 3. ListMessageBatches query validation.
	for _, q := range []string{"limit=0", "limit=-5", "limit=abc", "after_id=../bad", "before_id=a/b"} {
		_, err := client.ListMessageBatches(ctx, q, "")
		assertBadRequest(t, err, "")
	}

	// 4. Upstream Vertex 429 error during Create cleans up uploaded input.jsonl and propagates *provider.HTTPStatusError.
	mock.mu.Lock()
	mock.vertexCreateErrStatus = http.StatusTooManyRequests
	mock.vertexCreateErrBody = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"batch quota exceeded"}}`
	mock.mu.Unlock()

	_, err := client.CreateMessageBatch(ctx, []byte(`{
		"requests": [{"custom_id":"q1","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}}]
	}`), "")
	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	assert.True(t, statusErr.IsRateLimit())
	assert.Equal(t, 0, mock.objectCountWithPrefix("batches/"), "failed Vertex job creation must clean up uploaded input.jsonl")

	mock.mu.Lock()
	mock.vertexCreateErrStatus = 0
	mock.vertexCreateErrBody = ""
	mock.mu.Unlock()

	// 5. Upstream GCS 503 error during upload propagates *provider.HTTPStatusError.
	mock.mu.Lock()
	mock.gcsUploadErrStatus = http.StatusServiceUnavailable
	mock.mu.Unlock()

	_, err = client.CreateMessageBatch(ctx, []byte(`{
		"requests": [{"custom_id":"q2","params":{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}}]
	}`), "")
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusServiceUnavailable, statusErr.StatusCode)

	mock.mu.Lock()
	mock.gcsUploadErrStatus = 0
	mock.mu.Unlock()

	// 6. GetMessageBatchResults while still in_progress returns 404; when CANCELLED/FAILED with 0 outputs emits synthetic rows.
	createdRaw, err := client.CreateMessageBatch(ctx, []byte(`{
		"requests": [
			{"custom_id":"term-1","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi 1"}]}},
			{"custom_id":"term-2","params":{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi 2"}]}}
		]
	}`), "")
	require.NoError(t, err)
	var termBatch anthropicMessageBatch
	require.NoError(t, json.Unmarshal(createdRaw, &termBatch))

	_, err = client.GetMessageBatchResults(ctx, termBatch.ID, "")
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusNotFound, statusErr.StatusCode)

	metaBytes, ok := mock.getObject(batchMetaObject(termBatch.ID))
	require.True(t, ok)
	var termManifest batchManifest
	require.NoError(t, json.Unmarshal(metaBytes, &termManifest))

	mock.setJobState(termManifest.JobName, "JOB_STATE_CANCELLED", nil, nil)
	rc, err := client.GetMessageBatchResults(ctx, termBatch.ID, "")
	require.NoError(t, err)
	canceledResults, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	canceledLines := strings.Split(strings.TrimSpace(string(canceledResults)), "\n")
	require.Len(t, canceledLines, 2)
	assert.Contains(t, canceledLines[0], `"custom_id":"term-1"`)
	assert.Contains(t, canceledLines[0], `"type":"canceled"`)
	assert.Contains(t, canceledLines[1], `"custom_id":"term-2"`)

	mock.setJobState(termManifest.JobName, "JOB_STATE_FAILED", nil, &vertexRPCStatus{Code: 13, Message: "internal vertex failure"})
	rc, err = client.GetMessageBatchResults(ctx, termBatch.ID, "")
	require.NoError(t, err)
	failedResults, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.True(t, bytes.Contains(failedResults, []byte(`"type":"errored"`)))
	assert.True(t, bytes.Contains(failedResults, []byte(`internal vertex failure`)))

	// 7. Delete non-existent batch returns 404.
	_, err = client.DeleteMessageBatch(ctx, "msgbatch_vtx_does_not_exist", "")
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusNotFound, statusErr.StatusCode)

	// 8. GCS 500 on ListMessageBatches propagates cleanly.
	mock.mu.Lock()
	mock.gcsListErrStatus = http.StatusInternalServerError
	mock.mu.Unlock()
	_, err = client.ListMessageBatches(ctx, "", "")
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusInternalServerError, statusErr.StatusCode)
	assert.True(t, errors.Is(err, statusErr))
}

func TestGeminiBatchMultiTurnToolsReasoningAndStateMappings(t *testing.T) {
	ctx := context.Background()
	mock := newMockGCPBatchServer(t, "ogem-gem-extra")
	client := newTestBatchClient(t, mock, nil)

	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n"))

	payload := fmt.Sprintf(`{
		"requests": [
			{
				"custom_id": "gem3-tools-1",
				"params": {
					"model": "gemini-3.8-flash",
					"messages": [
						{"role": "developer", "content": "Follow schema strictly."},
						{"role": "user", "content": "Run calc"},
						{
							"role": "assistant",
							"content": null,
							"tool_calls": [
								{"id": "tc_1", "type": "function", "function": {"name": "calc", "arguments": "{\"x\":2}"}}
							]
						},
						{"role": "tool", "tool_call_id": "tc_1", "content": "{\"result\":4}"}
					],
					"max_completion_tokens": 128,
					"stop": "STOP_NOW",
					"response_format": {"type": "json_object"},
					"reasoning_effort": "high"
				}
			},
			{
				"custom_id": "gem3-anthropic-blocks-2",
				"params": {
					"model": "vertex/gemini-3.8-flash",
					"system": "System text",
					"messages": [
						{
							"role": "user",
							"content": [
								{"type": "text", "text": "Inspect doc"},
								{"type": "document", "source": {"type": "base64", "media_type": "application/pdf", "data": "%s"}},
								{"type": "image", "source": {"type": "url", "url": "gs://ogem-gem-extra/pic.png"}}
							]
						},
						{
							"role": "assistant",
							"content": [
								{"type": "tool_use", "id": "tu_1", "name": "parse_pdf", "input": {"page": 1}}
							]
						},
						{
							"role": "user",
							"content": [
								{"type": "tool_result", "tool_use_id": "tu_1", "content": "Page 1 content"}
							]
						}
					],
					"output_config": {
						"format": {
							"type": "json_schema",
							"schema": {"type": "object", "properties": {"ok": {"type": "boolean"}}}
						}
					}
				}
			}
		]
	}`, pdfB64)

	createdRaw, err := client.CreateMessageBatch(ctx, []byte(payload), "")
	require.NoError(t, err)
	var batch anthropicMessageBatch
	require.NoError(t, json.Unmarshal(createdRaw, &batch))

	inputRaw, ok := mock.getObject(batchInputObject(batch.ID))
	require.True(t, ok)
	lines := strings.Split(strings.TrimSpace(string(inputRaw)), "\n")
	require.Len(t, lines, 2)

	var r1 struct {
		Request geminiBatchRequest `json:"request"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &r1))
	require.NotNil(t, r1.Request.SystemInstruction)
	assert.Equal(t, "Follow schema strictly.", r1.Request.SystemInstruction.Parts[0].Text)
	require.Len(t, r1.Request.Contents, 3)
	assert.Equal(t, "model", r1.Request.Contents[1].Role)
	require.NotNil(t, r1.Request.Contents[1].Parts[0].FunctionCall)
	assert.Equal(t, "calc", r1.Request.Contents[1].Parts[0].FunctionCall.Name)
	assert.Equal(t, "user", r1.Request.Contents[2].Role)
	require.NotNil(t, r1.Request.Contents[2].Parts[0].FunctionResponse)
	assert.Equal(t, "calc", r1.Request.Contents[2].Parts[0].FunctionResponse.Name)
	require.NotNil(t, r1.Request.GenerationConfig)
	assert.Equal(t, int32(128), *r1.Request.GenerationConfig.MaxOutputTokens)
	assert.Equal(t, []string{"STOP_NOW"}, r1.Request.GenerationConfig.StopSequences)
	assert.Equal(t, "application/json", r1.Request.GenerationConfig.ResponseMIMEType)
	require.NotNil(t, r1.Request.GenerationConfig.ThinkingConfig)
	assert.Equal(t, "HIGH", r1.Request.GenerationConfig.ThinkingConfig.ThinkingLevel)

	var r2 struct {
		Request geminiBatchRequest `json:"request"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &r2))
	require.Len(t, r2.Request.Contents, 3)
	require.Len(t, r2.Request.Contents[0].Parts, 3)
	assert.Equal(t, "application/pdf", r2.Request.Contents[0].Parts[1].InlineData.MIMEType)
	assert.Equal(t, "gs://ogem-gem-extra/pic.png", r2.Request.Contents[0].Parts[2].FileData.FileURI)
	assert.Equal(t, "parse_pdf", r2.Request.Contents[1].Parts[0].FunctionCall.Name)
	assert.Equal(t, "parse_pdf", r2.Request.Contents[2].Parts[0].FunctionResponse.Name)
	require.NotNil(t, r2.Request.GenerationConfig)
	assert.Equal(t, "application/json", r2.Request.GenerationConfig.ResponseMIMEType)
	assert.NotNil(t, r2.Request.GenerationConfig.ResponseJSONSchema)

	// Verify state mapping across QUEUED, EXPIRED, and PARTIALLY_SUCCEEDED.
	metaBytes, ok := mock.getObject(batchMetaObject(batch.ID))
	require.True(t, ok)
	var manifest batchManifest
	require.NoError(t, json.Unmarshal(metaBytes, &manifest))

	for _, tc := range []struct {
		vertexState string
		wantStatus  string
		wantEnded   bool
	}{
		{"JOB_STATE_QUEUED", "in_progress", false},
		{"JOB_STATE_EXPIRED", "ended", true},
		{"JOB_STATE_PARTIALLY_SUCCEEDED", "ended", true},
	} {
		mock.setJobState(manifest.JobName, tc.vertexState, nil, nil)
		raw, gErr := client.GetMessageBatch(ctx, batch.ID, "")
		require.NoError(t, gErr)
		var b anthropicMessageBatch
		require.NoError(t, json.Unmarshal(raw, &b))
		assert.Equal(t, tc.wantStatus, b.ProcessingStatus, "state=%s", tc.vertexState)
		assert.Equal(t, tc.wantEnded, b.ResultsURL != nil, "state=%s", tc.vertexState)
	}

	// Verify malformed JSONL output line + executableCode/codeExecutionResult normalize cleanly without panicking.
	mixedOut := strings.Join([]string{
		`{"custom_id":"gem3-tools-1","status":"","response":{"candidates":[{"content":{"role":"model","parts":[{"executableCode":{"language":"PYTHON","code":"print(4)"}},{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":"4\n"}}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3}}}`,
		`{not-valid-json`,
	}, "\n") + "\n"
	mock.putObject(batchOutputPrefix(batch.ID)+"out.jsonl", []byte(mixedOut))

	rc, err := client.GetMessageBatchResults(ctx, batch.ID, "")
	require.NoError(t, err)
	outBytes, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	outLines := strings.Split(strings.TrimSpace(string(outBytes)), "\n")
	require.Len(t, outLines, 2)
	assert.Contains(t, outLines[0], `"stop_reason":"max_tokens"`)
	assert.Contains(t, outLines[0], "print(4)")
	assert.Contains(t, outLines[1], `"type":"errored"`)
}
