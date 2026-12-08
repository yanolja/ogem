package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/state"
)

func setupTestServer(t *testing.T) *ModelProxy {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()

	// Create minimal config
	cfg := &config.Config{
		FileStorageDir: tmpDir,
		RetryInterval:  "1m",
		PingInterval:   "1h",
	}

	// Create state manager
	stateManager, cleanup := state.NewMemoryManager(1000)

	// Create file manager
	fileManager, err := files.NewManager(tmpDir, logger)
	require.NoError(t, err)

	server := &ModelProxy{
		config:       cfg,
		logger:       logger,
		stateManager: stateManager,
		cleanup:      cleanup,
		fileManager:  fileManager,
	}

	return server
}

func TestHandleFilesUpload(t *testing.T) {
	server := setupTestServer(t)

	t.Run("uploads file successfully", func(t *testing.T) {
		// Create multipart form
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)

		part, err := writer.CreateFormFile("file", "test.jsonl")
		require.NoError(t, err)
		_, err = part.Write([]byte("test content"))
		require.NoError(t, err)

		require.NoError(t, writer.WriteField("purpose", "fine-tune"))
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/files", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()

		server.HandleFilesUpload(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response openai.File
		err = json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)
		assert.NotEmpty(t, response.ID)
		assert.Equal(t, "test.jsonl", response.Filename)
		assert.Equal(t, "fine-tune", response.Purpose)
	})

	t.Run("uses default purpose", func(t *testing.T) {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)

		part, err := writer.CreateFormFile("file", "test.txt")
		require.NoError(t, err)
		_, err = part.Write([]byte("test"))
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/files", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()

		server.HandleFilesUpload(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response openai.File
		err = json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, "fine-tune", response.Purpose) // Default
	})

	t.Run("fails on missing file", func(t *testing.T) {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		require.NoError(t, writer.WriteField("purpose", "fine-tune"))
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/files", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()

		server.HandleFilesUpload(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("fails on invalid purpose", func(t *testing.T) {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)

		part, err := writer.CreateFormFile("file", "test.txt")
		require.NoError(t, err)
		_, err = part.Write([]byte("test"))
		require.NoError(t, err)

		require.NoError(t, writer.WriteField("purpose", "invalid-purpose"))
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/files", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()

		server.HandleFilesUpload(w, req)

		assert.NotEqual(t, http.StatusOK, w.Code)
	})

	t.Run("fails on invalid form", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/files", strings.NewReader("not a form"))
		req.Header.Set("Content-Type", "multipart/form-data")
		w := httptest.NewRecorder()

		server.HandleFilesUpload(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

func TestHandleFilesList(t *testing.T) {
	server := setupTestServer(t)

	t.Run("lists uploaded files", func(t *testing.T) {
		// Upload a file first
		content := strings.NewReader("test content")
		_, err := server.uploadFile(context.Background(), "test.txt", content, "fine-tune")
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
		w := httptest.NewRecorder()

		server.HandleFilesList(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response openai.FileList
		err = json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, "list", response.Object)
		assert.Len(t, response.Data, 1)
		assert.False(t, response.HasMore)
	})

	t.Run("returns empty list", func(t *testing.T) {
		freshServer := setupTestServer(t)

		req := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
		w := httptest.NewRecorder()

		freshServer.HandleFilesList(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response openai.FileList
		err := json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)
		assert.Empty(t, response.Data)
	})
}

func TestHandleFilesRetrieve(t *testing.T) {
	server := setupTestServer(t)

	t.Run("retrieves file metadata", func(t *testing.T) {
		// Upload a file first
		content := strings.NewReader("test content")
		uploaded, err := server.uploadFile(context.Background(), "test.txt", content, "assistants")
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/v1/files/"+uploaded.ID, nil)
		w := httptest.NewRecorder()

		server.HandleFilesRetrieve(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response openai.File
		err = json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, uploaded.ID, response.ID)
		assert.Equal(t, "test.txt", response.Filename)
		assert.Equal(t, "assistants", response.Purpose)
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/files/nonexistent", nil)
		w := httptest.NewRecorder()

		server.HandleFilesRetrieve(w, req)

		assert.NotEqual(t, http.StatusOK, w.Code)
	})

	t.Run("fails on missing file ID", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/files/", nil)
		w := httptest.NewRecorder()

		server.HandleFilesRetrieve(w, req)

		assert.NotEqual(t, http.StatusOK, w.Code)
	})
}

func TestHandleFilesDelete(t *testing.T) {
	server := setupTestServer(t)

	t.Run("deletes file successfully", func(t *testing.T) {
		// Upload a file first
		content := strings.NewReader("test content")
		uploaded, err := server.uploadFile(context.Background(), "test.txt", content, "batch")
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodDelete, "/v1/files/"+uploaded.ID, nil)
		w := httptest.NewRecorder()

		server.HandleFilesDelete(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response openai.FileDeleteResponse
		err = json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, uploaded.ID, response.ID)
		assert.True(t, response.Deleted)

		// Verify file is gone
		_, err = server.retrieveFile(context.Background(), uploaded.ID)
		assert.Error(t, err)
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/v1/files/nonexistent", nil)
		w := httptest.NewRecorder()

		server.HandleFilesDelete(w, req)

		assert.NotEqual(t, http.StatusOK, w.Code)
	})

	t.Run("fails on missing file ID", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/v1/files/", nil)
		w := httptest.NewRecorder()

		server.HandleFilesDelete(w, req)

		assert.NotEqual(t, http.StatusOK, w.Code)
	})
}

func TestHandleFilesContent(t *testing.T) {
	server := setupTestServer(t)

	t.Run("downloads file content", func(t *testing.T) {
		expectedContent := "test file content"
		content := strings.NewReader(expectedContent)
		uploaded, err := server.uploadFile(context.Background(), "test.txt", content, "fine-tune")
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/v1/files/"+uploaded.ID+"/content", nil)
		w := httptest.NewRecorder()

		server.HandleFilesContent(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
		assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "attachment", w.Header().Get("Content-Disposition"))
		assert.Equal(t, expectedContent, w.Body.String())
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/files/nonexistent/content", nil)
		w := httptest.NewRecorder()

		server.HandleFilesContent(w, req)

		assert.NotEqual(t, http.StatusOK, w.Code)
	})

	t.Run("fails on missing file ID", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/files//content", nil)
		w := httptest.NewRecorder()

		server.HandleFilesContent(w, req)

		assert.NotEqual(t, http.StatusOK, w.Code)
	})
}

func TestFileManagerMethods(t *testing.T) {
	server := setupTestServer(t)
	ctx := context.Background()

	t.Run("uploadFile", func(t *testing.T) {
		content := strings.NewReader("test content")
		file, err := server.uploadFile(ctx, "test.txt", content, "fine-tune")
		require.NoError(t, err)
		assert.NotEmpty(t, file.ID)
		assert.Equal(t, "test.txt", file.Filename)
	})

	t.Run("listFiles", func(t *testing.T) {
		fileList, err := server.listFiles(ctx)
		require.NoError(t, err)
		assert.NotNil(t, fileList)
		assert.NotEmpty(t, fileList.Data)
	})

	t.Run("retrieveFile", func(t *testing.T) {
		// Get first file from list
		fileList, err := server.listFiles(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, fileList.Data)

		file, err := server.retrieveFile(ctx, fileList.Data[0].ID)
		require.NoError(t, err)
		assert.Equal(t, fileList.Data[0].ID, file.ID)
	})

	t.Run("getFileContent", func(t *testing.T) {
		expectedContent := "content to retrieve"
		content := strings.NewReader(expectedContent)
		uploaded, err := server.uploadFile(ctx, "retrieve.txt", content, "batch")
		require.NoError(t, err)

		retrieved, err := server.getFileContent(ctx, uploaded.ID)
		require.NoError(t, err)
		assert.Equal(t, expectedContent, string(retrieved))
	})

	t.Run("deleteFile", func(t *testing.T) {
		content := strings.NewReader("to delete")
		uploaded, err := server.uploadFile(ctx, "delete.txt", content, "fine-tune")
		require.NoError(t, err)

		response, err := server.deleteFile(ctx, uploaded.ID)
		require.NoError(t, err)
		assert.True(t, response.Deleted)
		assert.Equal(t, uploaded.ID, response.ID)
	})
}

func TestFilesHandlers_CrossTenantIsolation(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()

	vkm := auth.NewMemoryManager()
	keyA, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-a"})
	require.NoError(t, err)
	keyB, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-b"})
	require.NoError(t, err)

	cfg := &config.Config{
		FileStorageDir:    tmpDir,
		RetryInterval:     "1m",
		PingInterval:      "1h",
		OgemApiKey:        "master-api-key",
		EnableVirtualKeys: true,
	}
	stateManager, cleanup := state.NewMemoryManager(1000)
	defer cleanup()
	fileManager, err := files.NewManager(tmpDir, logger)
	require.NoError(t, err)

	authGate := auth.NewGate(auth.GateConfig{
		APIKey:            auth.NewSecret(cfg.OgemApiKey),
		VirtualKeys:       vkm,
		EnableVirtualKeys: true,
	})
	proxy := &ModelProxy{
		config:       cfg,
		logger:       logger,
		stateManager: stateManager,
		cleanup:      cleanup,
		fileManager:  fileManager,
		authManager:  vkm,
		authGate:     authGate,
	}

	// Upload a file as Tenant A
	uploadAs := func(bearer string, filename string, payload string) openai.File {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		part, err := writer.CreateFormFile("file", filename)
		require.NoError(t, err)
		_, err = part.Write([]byte(payload))
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("purpose", "fine-tune"))
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/files", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		authGate.Middleware(proxy.HandleFilesUpload)(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out openai.File
		require.NoError(t, json.NewDecoder(w.Body).Decode(&out))
		return out
	}

	fileA := uploadAs(keyA.Key, "a.jsonl", "tenant-a-secret")
	_ = uploadAs(keyB.Key, "b.jsonl", "tenant-b-secret")

	// Tenant B listing only sees its own file
	listReq := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
	listReq.Header.Set("Authorization", "Bearer "+keyB.Key)
	listW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFilesList)(listW, listReq)
	require.Equal(t, http.StatusOK, listW.Code)
	var listResp openai.FileList
	require.NoError(t, json.NewDecoder(listW.Body).Decode(&listResp))
	require.Len(t, listResp.Data, 1)
	assert.Equal(t, "b.jsonl", listResp.Data[0].Filename)

	// Tenant B cannot retrieve, read content, or delete Tenant A's file
	for _, tc := range []struct {
		method  string
		path    string
		handler http.HandlerFunc
	}{
		{http.MethodGet, "/v1/files/" + fileA.ID, proxy.HandleFilesRetrieve},
		{http.MethodGet, "/v1/files/" + fileA.ID + "/content", proxy.HandleFilesContent},
		{http.MethodDelete, "/v1/files/" + fileA.ID, proxy.HandleFilesDelete},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+keyB.Key)
		w := httptest.NewRecorder()
		authGate.Middleware(tc.handler)(w, req)
		assert.Equal(t, http.StatusNotFound, w.Code, "tenant B must not access %s %s", tc.method, tc.path)
	}

	// Unauthenticated direct handler call when auth is enabled fails closed (403)
	unauthReq := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
	unauthW := httptest.NewRecorder()
	proxy.HandleFilesList(unauthW, unauthReq)
	assert.Equal(t, http.StatusForbidden, unauthW.Code)

	// Master API key can read Tenant A's file
	masterReq := httptest.NewRequest(http.MethodGet, "/v1/files/"+fileA.ID+"/content", nil)
	masterReq.Header.Set("Authorization", "Bearer "+cfg.OgemApiKey)
	masterW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFilesContent)(masterW, masterReq)
	assert.Equal(t, http.StatusOK, masterW.Code)
	assert.Equal(t, "tenant-a-secret", masterW.Body.String())
}

type mockFineTuningEndpoint struct {
	mu          sync.Mutex
	nextID      int
	jobs        map[string]*openai.FineTuningJob
	getCalls    map[string]int
	cancelCalls map[string]int
}

func newMockFineTuningEndpoint() *mockFineTuningEndpoint {
	return &mockFineTuningEndpoint{
		jobs:        make(map[string]*openai.FineTuningJob),
		getCalls:    make(map[string]int),
		cancelCalls: make(map[string]int),
	}
}

func (m *mockFineTuningEndpoint) Provider() string { return "openai" }
func (m *mockFineTuningEndpoint) Region() string   { return "openai" }
func (m *mockFineTuningEndpoint) Ping(ctx context.Context) (time.Duration, error) {
	return time.Millisecond, nil
}
func (m *mockFineTuningEndpoint) Shutdown() error { return nil }
func (m *mockFineTuningEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	return nil, nil
}
func (m *mockFineTuningEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	return nil, nil
}
func (m *mockFineTuningEndpoint) GenerateEmbedding(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, nil
}
func (m *mockFineTuningEndpoint) GenerateImage(ctx context.Context, req *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, nil
}
func (m *mockFineTuningEndpoint) TranscribeAudio(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, nil
}
func (m *mockFineTuningEndpoint) TranslateAudio(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, nil
}
func (m *mockFineTuningEndpoint) GenerateSpeech(ctx context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, nil
}
func (m *mockFineTuningEndpoint) ModerateContent(ctx context.Context, req *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, nil
}

func (m *mockFineTuningEndpoint) CreateFineTuningJob(ctx context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	job := &openai.FineTuningJob{
		ID:           fmt.Sprintf("ftjob-%d", m.nextID),
		Object:       "fine_tuning.job",
		Model:        req.Model,
		TrainingFile: req.TrainingFile,
		Status:       "running",
	}
	m.jobs[job.ID] = job
	copied := *job
	return &copied, nil
}

func (m *mockFineTuningEndpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCalls[jobID]++
	job, ok := m.jobs[jobID]
	if !ok {
		return nil, fmt.Errorf("job not found: %s", jobID)
	}
	copied := *job
	return &copied, nil
}

func (m *mockFineTuningEndpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.jobs))
	for id := range m.jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	data := make([]openai.FineTuningJob, 0, len(ids))
	for _, id := range ids {
		data = append(data, *m.jobs[id])
	}
	return &openai.FineTuningJobList{
		Object: "list",
		Data:   data,
	}, nil
}

func (m *mockFineTuningEndpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelCalls[jobID]++
	job, ok := m.jobs[jobID]
	if !ok {
		return nil, fmt.Errorf("job not found: %s", jobID)
	}
	job.Status = "cancelled"
	copied := *job
	return &copied, nil
}

func TestFineTuningJobs_CrossTenantIsolation(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()

	vkm := auth.NewMemoryManager()
	keyA, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-a"})
	require.NoError(t, err)
	keyB, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-b"})
	require.NoError(t, err)

	cfg := &config.Config{
		FileStorageDir:    tmpDir,
		RetryInterval:     "1m",
		PingInterval:      "1h",
		OgemApiKey:        "master-api-key",
		EnableVirtualKeys: true,
	}
	stateManager, cleanup := state.NewMemoryManager(1000)
	defer cleanup()
	fileManager, err := files.NewManager(tmpDir, logger)
	require.NoError(t, err)

	mockEP := newMockFineTuningEndpoint()
	// Pre-seed an upstream job that was not created by any virtual key.
	mockEP.jobs["ftjob-upstream-orphan"] = &openai.FineTuningJob{
		ID:     "ftjob-upstream-orphan",
		Object: "fine_tuning.job",
		Model:  "gpt-5.4-mini",
		Status: "running",
	}

	authGate := auth.NewGate(auth.GateConfig{
		APIKey:            auth.NewSecret(cfg.OgemApiKey),
		VirtualKeys:       vkm,
		EnableVirtualKeys: true,
	})
	// Intentionally omit jobOwners to verify safe lazy initialization.
	proxy := &ModelProxy{
		endpoints:    []provider.AiEndpoint{mockEP},
		config:       cfg,
		logger:       logger,
		stateManager: stateManager,
		cleanup:      cleanup,
		fileManager:  fileManager,
		authManager:  vkm,
		authGate:     authGate,
	}

	uploadFileAs := func(bearer, filename string) openai.File {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		part, err := writer.CreateFormFile("file", filename)
		require.NoError(t, err)
		_, err = part.Write([]byte(`{"messages":[]}`))
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("purpose", "fine-tune"))
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/files", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		authGate.Middleware(proxy.HandleFilesUpload)(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out openai.File
		require.NoError(t, json.NewDecoder(w.Body).Decode(&out))
		return out
	}

	createJobAs := func(bearer string, payload openai.FineTuningJobRequest) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		authGate.Middleware(proxy.HandleFineTuningJobCreate)(w, req)
		return w
	}

	fileA := uploadFileAs(keyA.Key, "train-a.jsonl")
	fileB := uploadFileAs(keyB.Key, "train-b.jsonl")

	// Tenant A creates jobA
	wCreateA := createJobAs(keyA.Key, openai.FineTuningJobRequest{
		Model:        "gpt-5.4-mini",
		TrainingFile: fileA.ID,
	})
	require.Equal(t, http.StatusOK, wCreateA.Code)
	var jobA openai.FineTuningJob
	require.NoError(t, json.NewDecoder(wCreateA.Body).Decode(&jobA))
	require.NotEmpty(t, jobA.ID)

	// Tenant B creates jobB
	wCreateB := createJobAs(keyB.Key, openai.FineTuningJobRequest{
		Model:        "gpt-5.4-mini",
		TrainingFile: fileB.ID,
	})
	require.Equal(t, http.StatusOK, wCreateB.Code)
	var jobB openai.FineTuningJob
	require.NoError(t, json.NewDecoder(wCreateB.Body).Decode(&jobB))
	require.NotEmpty(t, jobB.ID)

	// Tenant B cannot create a job referencing Tenant A's training or validation file
	wCrossTrain := createJobAs(keyB.Key, openai.FineTuningJobRequest{
		Model:        "gpt-5.4-mini",
		TrainingFile: fileA.ID,
	})
	assert.Equal(t, http.StatusBadRequest, wCrossTrain.Code)

	wCrossVal := createJobAs(keyB.Key, openai.FineTuningJobRequest{
		Model:          "gpt-5.4-mini",
		TrainingFile:   fileB.ID,
		ValidationFile: &fileA.ID,
	})
	assert.Equal(t, http.StatusBadRequest, wCrossVal.Code)

	// Tenant B cannot GET Tenant A's job (404) and upstream must never be queried
	getCrossReq := httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/"+jobA.ID, nil)
	getCrossReq.Header.Set("Authorization", "Bearer "+keyB.Key)
	getCrossW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobGet)(getCrossW, getCrossReq)
	assert.Equal(t, http.StatusNotFound, getCrossW.Code)
	assert.Zero(t, mockEP.getCalls[jobA.ID], "upstream GetFineTuningJob must not be invoked for unauthorized tenant")

	// Tenant B cannot CANCEL Tenant A's job (404) and upstream must never be called
	cancelCrossReq := httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs/"+jobA.ID+"/cancel", nil)
	cancelCrossReq.Header.Set("Authorization", "Bearer "+keyB.Key)
	cancelCrossW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobCancel)(cancelCrossW, cancelCrossReq)
	assert.Equal(t, http.StatusNotFound, cancelCrossW.Code)
	assert.Zero(t, mockEP.cancelCalls[jobA.ID], "upstream CancelFineTuningJob must not be invoked for unauthorized tenant")

	// Tenant B listing only sees jobB (excludes jobA and unowned orphan job)
	listBReq := httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs", nil)
	listBReq.Header.Set("Authorization", "Bearer "+keyB.Key)
	listBW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobList)(listBW, listBReq)
	require.Equal(t, http.StatusOK, listBW.Code)
	var listBResp openai.FineTuningJobList
	require.NoError(t, json.NewDecoder(listBW.Body).Decode(&listBResp))
	require.Len(t, listBResp.Data, 1)
	assert.Equal(t, jobB.ID, listBResp.Data[0].ID)

	// Tenant A listing only sees jobA
	listAReq := httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs", nil)
	listAReq.Header.Set("Authorization", "Bearer "+keyA.Key)
	listAW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobList)(listAW, listAReq)
	require.Equal(t, http.StatusOK, listAW.Code)
	var listAResp openai.FineTuningJobList
	require.NoError(t, json.NewDecoder(listAW.Body).Decode(&listAResp))
	require.Len(t, listAResp.Data, 1)
	assert.Equal(t, jobA.ID, listAResp.Data[0].ID)

	// Tenant A can GET its own job
	getAReq := httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/"+jobA.ID, nil)
	getAReq.Header.Set("Authorization", "Bearer "+keyA.Key)
	getAW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobGet)(getAW, getAReq)
	require.Equal(t, http.StatusOK, getAW.Code)
	var fetchedA openai.FineTuningJob
	require.NoError(t, json.NewDecoder(getAW.Body).Decode(&fetchedA))
	assert.Equal(t, jobA.ID, fetchedA.ID)

	// Master can GET Tenant A's job and LIST all jobs including orphan
	masterGetReq := httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs/"+jobA.ID, nil)
	masterGetReq.Header.Set("Authorization", "Bearer "+cfg.OgemApiKey)
	masterGetW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobGet)(masterGetW, masterGetReq)
	assert.Equal(t, http.StatusOK, masterGetW.Code)

	masterListReq := httptest.NewRequest(http.MethodGet, "/v1/fine_tuning/jobs", nil)
	masterListReq.Header.Set("Authorization", "Bearer "+cfg.OgemApiKey)
	masterListW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobList)(masterListW, masterListReq)
	require.Equal(t, http.StatusOK, masterListW.Code)
	var masterListResp openai.FineTuningJobList
	require.NoError(t, json.NewDecoder(masterListW.Body).Decode(&masterListResp))
	assert.Len(t, masterListResp.Data, 3)

	// Unauthenticated direct handler calls fail closed with 403 when auth is enabled
	for _, tc := range []struct {
		name    string
		method  string
		path    string
		body    string
		handler http.HandlerFunc
	}{
		{"create", http.MethodPost, "/v1/fine_tuning/jobs", `{"model":"gpt-5.4-mini","training_file":"f"}`, proxy.HandleFineTuningJobCreate},
		{"get", http.MethodGet, "/v1/fine_tuning/jobs/" + jobA.ID, "", proxy.HandleFineTuningJobGet},
		{"list", http.MethodGet, "/v1/fine_tuning/jobs", "", proxy.HandleFineTuningJobList},
		{"cancel", http.MethodPost, "/v1/fine_tuning/jobs/" + jobA.ID + "/cancel", "", proxy.HandleFineTuningJobCancel},
	} {
		var rBody *strings.Reader
		if tc.body != "" {
			rBody = strings.NewReader(tc.body)
		} else {
			rBody = strings.NewReader("")
		}
		req := httptest.NewRequest(tc.method, tc.path, rBody)
		w := httptest.NewRecorder()
		tc.handler(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, "unauthenticated %s must fail closed with 403", tc.name)
	}

	// Tenant A can cancel its own job
	cancelAReq := httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs/"+jobA.ID+"/cancel", nil)
	cancelAReq.Header.Set("Authorization", "Bearer "+keyA.Key)
	cancelAW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobCancel)(cancelAW, cancelAReq)
	require.Equal(t, http.StatusOK, cancelAW.Code)
	var canceledA openai.FineTuningJob
	require.NoError(t, json.NewDecoder(cancelAW.Body).Decode(&canceledA))
	assert.Equal(t, "cancelled", canceledA.Status)

	// Master can cancel Tenant B's job
	cancelMasterReq := httptest.NewRequest(http.MethodPost, "/v1/fine_tuning/jobs/"+jobB.ID+"/cancel", nil)
	cancelMasterReq.Header.Set("Authorization", "Bearer "+cfg.OgemApiKey)
	cancelMasterW := httptest.NewRecorder()
	authGate.Middleware(proxy.HandleFineTuningJobCancel)(cancelMasterW, cancelMasterReq)
	require.Equal(t, http.StatusOK, cancelMasterW.Code)
	var canceledB openai.FineTuningJob
	require.NoError(t, json.NewDecoder(cancelMasterW.Body).Decode(&canceledB))
	assert.Equal(t, "cancelled", canceledB.Status)
}

func TestJobOwnerStore_ConcurrentAccess(t *testing.T) {
	proxy := &ModelProxy{}
	scopeA := files.OwnerScope("vk-a")
	scopeB := files.OwnerScope("vk-b")

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			jobID := fmt.Sprintf("ftjob-conc-%d", idx)
			store := proxy.getJobOwners()
			store.Record(jobID, scopeA)
			assert.True(t, store.CanAccess(jobID, scopeA))
			assert.False(t, store.CanAccess(jobID, scopeB))
			assert.True(t, store.CanAccess(jobID, files.AdminScope()))
			assert.False(t, store.CanAccess(jobID, files.Scope{}))
		}(i)
	}
	wg.Wait()
}
