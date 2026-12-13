package enterpriseapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/store"
)

func testOAuthTokenSource(val string) oauth2.TokenSource {
	return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: val})
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(store.Config{Driver: "sqlite", DSN: ":memory:"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func headerTenantExtractor(r *http.Request) TenantInfo {
	return TenantInfo{
		TenantID: r.Header.Get("X-Tenant-ID"),
		OrgID:    r.Header.Get("X-Org-ID"),
		UserID:   r.Header.Get("X-User-ID"),
	}
}

func makeChatResponse(model, content string, inTok, outTok int32) *openai.ChatCompletionResponse {
	txt := content
	return &openai.ChatCompletionResponse{
		Id:     "chatcmpl-test",
		Object: "chat.completion",
		Model:  model,
		Choices: []openai.Choice{
			{
				Index:        0,
				FinishReason: "stop",
				Message: openai.Message{
					Role:    "assistant",
					Content: &openai.MessageContent{String: &txt},
				},
			},
		},
		Usage: openai.Usage{
			PromptTokens:     inTok,
			CompletionTokens: outTok,
			TotalTokens:      inTok + outTok,
		},
	}
}

func TestVectorStoresAndRAG(t *testing.T) {
	st := openTestStore(t)

	var (
		mu          sync.Mutex
		spendEvents []SpendEvent
		lastChatReq *openai.ChatCompletionRequest
	)

	handler, err := NewVectorRAGHandler(VectorRAGConfig{
		Store: st,
		FileReader: func(fileID string) (string, []byte, error) {
			if fileID == "file-refund" {
				return "refund_policy.md", []byte("Enterprise refunds are processed within 14 business days for annual subscriptions."), nil
			}
			return "", nil, assert.AnError
		},
		Chat: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			mu.Lock()
			lastChatReq = req
			mu.Unlock()
			return makeChatResponse(req.Model, "Refunds take 14 business days [1].", 120, 18), nil
		},
		SpendHook: func(_ context.Context, ev SpendEvent) {
			mu.Lock()
			spendEvents = append(spendEvents, ev)
			mu.Unlock()
		},
		TenantExtractor: headerTenantExtractor,
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	doJSON := func(method, path, tenant string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, mErr := json.Marshal(body)
			require.NoError(t, mErr)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if tenant != "" {
			req.Header.Set("X-Tenant-ID", tenant)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Create vector store (uses deterministic hash fallback when no embedding model configured).
	rec := doJSON(http.MethodPost, "/v1/vector_stores", "tenant-a", map[string]any{
		"name":     "support-kb",
		"metadata": map[string]string{"env": "prod"},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var vsResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &vsResp))
	require.NotEmpty(t, vsResp.ID)

	// Tenant isolation: tenant-b cannot view tenant-a's vector store.
	recOther := doJSON(http.MethodGet, "/v1/vector_stores/"+vsResp.ID, "tenant-b", nil)
	assert.Equal(t, http.StatusNotFound, recOther.Code)

	// Update vector store
	recUpd := doJSON(http.MethodPost, "/v1/vector_stores/"+vsResp.ID, "tenant-a", map[string]any{"name": "support-kb-v2"})
	require.Equal(t, http.StatusOK, recUpd.Code)
	assert.Contains(t, recUpd.Body.String(), "support-kb-v2")

	// 2. Attach file via FileReader
	recFile1 := doJSON(http.MethodPost, "/v1/vector_stores/"+vsResp.ID+"/files", "tenant-a", map[string]any{
		"file_id":    "file-refund",
		"attributes": map[string]string{"category": "billing"},
	})
	require.Equal(t, http.StatusOK, recFile1.Code)

	// 3. Attach inline content with custom chunking
	recFile2 := doJSON(http.MethodPost, "/v1/vector_stores/"+vsResp.ID+"/files", "tenant-a", map[string]any{
		"filename":              "kubernetes.md",
		"content":               "Kubernetes pods are deployed across multi-region clusters with automated failover and horizontal autoscaling.",
		"attributes":            map[string]string{"category": "infra"},
		"max_chunk_size_tokens": 8,
		"chunk_overlap_tokens":  2,
	})
	require.Equal(t, http.StatusOK, recFile2.Code)
	var f2Resp struct {
		ID         string `json:"id"`
		ChunkCount int    `json:"chunk_count"`
	}
	require.NoError(t, json.Unmarshal(recFile2.Body.Bytes(), &f2Resp))
	assert.GreaterOrEqual(t, f2Resp.ChunkCount, 2)

	// 4. Search with metadata filter
	recSearch := doJSON(http.MethodPost, "/v1/vector_stores/"+vsResp.ID+"/search", "tenant-a", map[string]any{
		"query":           "refund policy business days",
		"max_num_results": 3,
		"filters":         map[string]string{"category": "billing"},
		"score_threshold": 0.1,
	})
	require.Equal(t, http.StatusOK, recSearch.Code)
	var searchResp struct {
		Object string `json:"object"`
		Data   []struct {
			FileID   string  `json:"file_id"`
			Filename string  `json:"filename"`
			Score    float64 `json:"score"`
			Content  []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recSearch.Body.Bytes(), &searchResp))
	assert.Equal(t, "vector_store.search_results.page", searchResp.Object)
	require.Len(t, searchResp.Data, 1)
	assert.Equal(t, "file-refund", searchResp.Data[0].FileID)
	assert.Greater(t, searchResp.Data[0].Score, 0.1)

	// Structured OpenAI filter search
	recStructSearch := doJSON(http.MethodPost, "/v1/vector_stores/"+vsResp.ID+"/search", "tenant-a", map[string]any{
		"query": "kubernetes clusters failover",
		"filters": map[string]any{
			"type":  "eq",
			"key":   "category",
			"value": "infra",
		},
	})
	require.Equal(t, http.StatusOK, recStructSearch.Code)
	assert.Contains(t, recStructSearch.Body.String(), "Kubernetes")

	// 5. End-to-end RAG ingest + query
	recIngest := doJSON(http.MethodPost, "/v1/rag/ingest", "tenant-a", map[string]any{
		"vector_store_name": "rag-auto",
		"documents": []map[string]any{
			{
				"filename": "sla.md",
				"content":  "The uptime SLA guarantee for enterprise plans is 99.99 percent monthly availability.",
			},
		},
	})
	require.Equal(t, http.StatusOK, recIngest.Code)
	var ingestResp struct {
		VectorStoreID  string `json:"vector_store_id"`
		FilesIngested  int    `json:"files_ingested"`
		ChunksIngested int    `json:"chunks_ingested"`
	}
	require.NoError(t, json.Unmarshal(recIngest.Body.Bytes(), &ingestResp))
	assert.Equal(t, 1, ingestResp.FilesIngested)
	assert.GreaterOrEqual(t, ingestResp.ChunksIngested, 1)

	recQuery := doJSON(http.MethodPost, "/v1/rag/query", "tenant-a", map[string]any{
		"vector_store_ids": []string{vsResp.ID, ingestResp.VectorStoreID},
		"query":            "How many business days do refunds take?",
		"model":            "gpt-4o-mini",
		"top_k":            2,
	})
	require.Equal(t, http.StatusOK, recQuery.Code)
	var ragResp struct {
		Answer    string           `json:"answer"`
		Citations []map[string]any `json:"citations"`
	}
	require.NoError(t, json.Unmarshal(recQuery.Body.Bytes(), &ragResp))
	assert.Contains(t, ragResp.Answer, "14 business days")
	assert.NotEmpty(t, ragResp.Citations)

	mu.Lock()
	require.NotNil(t, lastChatReq)
	require.Len(t, lastChatReq.Messages, 2)
	assert.Contains(t, *lastChatReq.Messages[1].Content.String, "14 business days")
	assert.NotEmpty(t, spendEvents)
	mu.Unlock()

	// 6. List + Delete file & Delete vector store
	recFiles := doJSON(http.MethodGet, "/v1/vector_stores/"+vsResp.ID+"/files", "tenant-a", nil)
	require.Equal(t, http.StatusOK, recFiles.Code)

	recDelFile := doJSON(http.MethodDelete, "/v1/vector_stores/"+vsResp.ID+"/files/"+f2Resp.ID, "tenant-a", nil)
	require.Equal(t, http.StatusOK, recDelFile.Code)

	recDelVS := doJSON(http.MethodDelete, "/v1/vector_stores/"+vsResp.ID, "tenant-a", nil)
	require.Equal(t, http.StatusOK, recDelVS.Code)
}

func TestVideosProvidersAndTenantIsolation(t *testing.T) {
	st := openTestStore(t)

	videoBytes := []byte("FAKE-MP4-BINARY-PAYLOAD")

	// Mock video download CDN server
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(videoBytes)
	}))
	defer cdnSrv.Close()

	// Mock OpenAI Sora
	openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer sk-openai-test", r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/videos":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sora_job_1", "status": "in_progress", "progress": 25})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/sora_job_1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sora_job_1", "status": "completed", "progress": 100})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/sora_job_1/content":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(videoBytes)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/videos/sora_job_1":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer openaiSrv.Close()

	// Mock Vertex Veo
	vertexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer veo-oauth-val", r.Header.Get("Authorization"))
		switch {
		case strings.HasSuffix(r.URL.Path, ":predictLongRunning"):
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "projects/p1/locations/us-central1/operations/op-99"})
		case strings.HasSuffix(r.URL.Path, ":fetchPredictOperation"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"done": true,
				"response": map[string]any{
					"videos": []map[string]any{
						{
							"mimeType":           "video/mp4",
							"bytesBase64Encoded": base64.StdEncoding.EncodeToString(videoBytes),
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer vertexSrv.Close()

	// Mock Runway
	var runwayPath string
	runwaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer rw-key", r.Header.Get("Authorization"))
		assert.Equal(t, "2024-11-06", r.Header.Get("X-Runway-Version"))
		switch r.URL.Path {
		case "/v1/image_to_video", "/v1/text_to_video":
			runwayPath = r.URL.Path
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "rw_task_1", "status": "PENDING"})
		case "/v1/tasks/rw_task_1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "rw_task_1", "status": "SUCCEEDED", "progress": 1.0, "output": []string{cdnSrv.URL + "/rw.mp4"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer runwaySrv.Close()

	// Mock fal queue
	var falSrv *httptest.Server
	falSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Key fal-secret", r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/fal-ai/kling-video":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request_id":   "fal_req_1",
				"status":       "IN_QUEUE",
				"status_url":   falSrv.URL + "/requests/fal_req_1/status",
				"response_url": falSrv.URL + "/requests/fal_req_1",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/requests/fal_req_1/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "COMPLETED"})
		case r.Method == http.MethodGet && r.URL.Path == "/requests/fal_req_1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"video": map[string]any{"url": cdnSrv.URL + "/fal.mp4", "content_type": "video/mp4"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer falSrv.Close()

	var (
		mu          sync.Mutex
		spendEvents []SpendEvent
	)
	handler, err := NewVideosHandler(VideosConfig{
		Store: st,
		OpenAI: VideoProviderConfig{
			BaseURL: openaiSrv.URL,
			APIKey:  "sk-openai-test",
		},
		Vertex: VertexVideoConfig{
			Project:     "p1",
			Location:    "us-central1",
			BaseURL:     vertexSrv.URL,
			TokenSource: testOAuthTokenSource("veo-oauth-val"),
		},
		Runway: VideoProviderConfig{
			BaseURL: runwaySrv.URL,
			APIKey:  "rw-key",
		},
		Fal: VideoProviderConfig{
			BaseURL: falSrv.URL,
			APIKey:  "fal-secret",
		},
		AllowPrivateNetworks: true,
		SpendHook: func(_ context.Context, ev SpendEvent) {
			mu.Lock()
			spendEvents = append(spendEvents, ev)
			mu.Unlock()
		},
		TenantExtractor: headerTenantExtractor,
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	doReq := func(method, path, tenant string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if tenant != "" {
			req.Header.Set("X-Tenant-ID", tenant)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. OpenAI Sora create -> poll -> content -> tenant isolation -> delete
	recSora := doReq(http.MethodPost, "/v1/videos", "tenant-a", map[string]any{
		"model":   "sora-2",
		"prompt":  "Ocean waves at sunset",
		"seconds": 5,
		"size":    "1280x720",
	})
	require.Equal(t, http.StatusOK, recSora.Code)
	var soraJob map[string]any
	require.NoError(t, json.Unmarshal(recSora.Body.Bytes(), &soraJob))
	soraID := soraJob["id"].(string)
	assert.Equal(t, "openai", soraJob["provider"])

	// Tenant B MUST NOT access Tenant A's job!
	assert.Equal(t, http.StatusNotFound, doReq(http.MethodGet, "/v1/videos/"+soraID, "tenant-b", nil).Code)
	assert.Equal(t, http.StatusNotFound, doReq(http.MethodGet, "/v1/videos/"+soraID+"/content", "tenant-b", nil).Code)
	assert.Equal(t, http.StatusNotFound, doReq(http.MethodDelete, "/v1/videos/"+soraID, "tenant-b", nil).Code)

	// Tenant A polls -> completed, then downloads content
	recPoll := doReq(http.MethodGet, "/v1/videos/"+soraID, "tenant-a", nil)
	require.Equal(t, http.StatusOK, recPoll.Code)
	assert.Contains(t, recPoll.Body.String(), `"status":"completed"`)

	recContent := doReq(http.MethodGet, "/v1/videos/"+soraID+"/content", "tenant-a", nil)
	require.Equal(t, http.StatusOK, recContent.Code)
	assert.Equal(t, videoBytes, recContent.Body.Bytes())

	// 2. Vertex Veo via /v1/videos/generations alias -> poll -> base64 inline content
	recVeo := doReq(http.MethodPost, "/v1/videos/generations", "tenant-a", map[string]any{
		"model":   "veo-3.0-generate-preview",
		"prompt":  "Mountain timelapse",
		"seconds": 8,
	})
	require.Equal(t, http.StatusOK, recVeo.Code)
	var veoJob map[string]any
	require.NoError(t, json.Unmarshal(recVeo.Body.Bytes(), &veoJob))
	veoID := veoJob["id"].(string)

	recVeoPoll := doReq(http.MethodGet, "/v1/videos/"+veoID, "tenant-a", nil)
	require.Equal(t, http.StatusOK, recVeoPoll.Code)
	assert.Contains(t, recVeoPoll.Body.String(), `"status":"completed"`)

	recVeoContent := doReq(http.MethodGet, "/v1/videos/"+veoID+"/content", "tenant-a", nil)
	require.Equal(t, http.StatusOK, recVeoContent.Code)
	assert.Equal(t, videoBytes, recVeoContent.Body.Bytes())

	// 3. Runway image_to_video -> poll
	recRW := doReq(http.MethodPost, "/v1/videos", "tenant-a", map[string]any{
		"model":           "gen4_turbo",
		"prompt":          "Animate this portrait",
		"input_reference": cdnSrv.URL + "/frame.png",
	})
	require.Equal(t, http.StatusOK, recRW.Code)
	assert.Equal(t, "/v1/image_to_video", runwayPath)
	var rwJob map[string]any
	require.NoError(t, json.Unmarshal(recRW.Body.Bytes(), &rwJob))
	recRWPoll := doReq(http.MethodGet, "/v1/videos/"+rwJob["id"].(string), "tenant-a", nil)
	require.Equal(t, http.StatusOK, recRWPoll.Code)
	assert.Contains(t, recRWPoll.Body.String(), `"status":"completed"`)

	// 4. fal queue -> poll -> content
	recFal := doReq(http.MethodPost, "/v1/videos", "tenant-b", map[string]any{
		"provider": "fal",
		"model":    "fal-ai/kling-video",
		"prompt":   "Cyberpunk city drone flight",
	})
	require.Equal(t, http.StatusOK, recFal.Code)
	var falJob map[string]any
	require.NoError(t, json.Unmarshal(recFal.Body.Bytes(), &falJob))
	falID := falJob["id"].(string)

	recFalPoll := doReq(http.MethodGet, "/v1/videos/"+falID, "tenant-b", nil)
	require.Equal(t, http.StatusOK, recFalPoll.Code)
	assert.Contains(t, recFalPoll.Body.String(), `"status":"completed"`)

	recFalContent := doReq(http.MethodGet, "/v1/videos/"+falID+"/content", "tenant-b", nil)
	require.Equal(t, http.StatusOK, recFalContent.Code)
	assert.Equal(t, videoBytes, recFalContent.Body.Bytes())

	// List isolation: tenant-b sees only 1 job; tenant-a sees 3 jobs.
	recListB := doReq(http.MethodGet, "/v1/videos", "tenant-b", nil)
	require.Equal(t, http.StatusOK, recListB.Code)
	var listB struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recListB.Body.Bytes(), &listB))
	assert.Len(t, listB.Data, 1)

	// Delete Sora job
	recDel := doReq(http.MethodDelete, "/v1/videos/"+soraID, "tenant-a", nil)
	require.Equal(t, http.StatusOK, recDel.Code)

	mu.Lock()
	assert.Len(t, spendEvents, 4)
	mu.Unlock()
}

func TestOCRMistralAndVisionFallback(t *testing.T) {
	mistralSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/ocr", r.URL.Path)
		assert.Equal(t, "Bearer mistral-test-key", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(OCRResponse{
			Model: "mistral-ocr-latest",
			Pages: []OCRPage{
				{Index: 0, Markdown: "# Invoice #42\nTotal: $199.00"},
			},
			UsageInfo: OCRUsageInfo{PagesProcessed: 1, DocSizeBytes: 2048},
		})
	}))
	defer mistralSrv.Close()

	var (
		mu          sync.Mutex
		gotVision   bool
		spendEvents []SpendEvent
	)
	handler, err := NewOCRHandler(OCRConfig{
		MistralBaseURL:       mistralSrv.URL,
		MistralAPIKey:        "mistral-test-key",
		AllowPrivateNetworks: true,
		Chat: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			mu.Lock()
			if len(req.Messages) == 1 && req.Messages[0].Content != nil && len(req.Messages[0].Content.Parts) == 2 {
				if req.Messages[0].Content.Parts[1].Type == "image_url" && req.Messages[0].Content.Parts[1].ImageURL != nil {
					gotVision = strings.HasPrefix(req.Messages[0].Content.Parts[1].ImageURL.URL, "data:image/png;base64,")
				}
			}
			mu.Unlock()
			return makeChatResponse(req.Model, "## Extracted Receipt\nAmount: $42.50", 300, 40), nil
		},
		SpendHook: func(_ context.Context, ev SpendEvent) {
			mu.Lock()
			spendEvents = append(spendEvents, ev)
			mu.Unlock()
		},
	})
	require.NoError(t, err)

	// 1. Native Mistral OCR route
	body1 := `{"model":"mistral-ocr-latest","document":{"type":"document_url","document_url":"https://example.com/invoice.pdf"}}`
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/ocr", strings.NewReader(body1)))
	require.Equal(t, http.StatusOK, rec1.Code)
	var ocr1 OCRResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &ocr1))
	require.Len(t, ocr1.Pages, 1)
	assert.Contains(t, ocr1.Pages[0].Markdown, "Invoice #42")

	// 2. Universal Vision-LLM fallback with base64 image
	body2 := `{"model":"gpt-4o","document":{"type":"base64","base64":"iVBORw0KGgo=","mime_type":"image/png"}}`
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/ocr", strings.NewReader(body2)))
	require.Equal(t, http.StatusOK, rec2.Code)
	var ocr2 OCRResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &ocr2))
	require.Len(t, ocr2.Pages, 1)
	assert.Contains(t, ocr2.Pages[0].Markdown, "Extracted Receipt")

	mu.Lock()
	assert.True(t, gotVision)
	assert.Len(t, spendEvents, 2)
	mu.Unlock()

	// 3. SSRF block when AllowPrivateNetworks is false
	strictHandler, err := NewOCRHandler(OCRConfig{
		AllowPrivateNetworks: false,
		Chat: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			return makeChatResponse(req.Model, "should not run", 1, 1), nil
		},
	})
	require.NoError(t, err)
	recSSRF := httptest.NewRecorder()
	strictHandler.ServeHTTP(recSSRF, httptest.NewRequest(http.MethodPost, "/v1/ocr",
		strings.NewReader(`{"model":"gpt-4o","document":{"type":"document_url","document_url":"http://169.254.169.254/latest/meta-data"}}`)))
	assert.Equal(t, http.StatusBadRequest, recSSRF.Code)
}

func TestSearchAllProvidersAndDomainFilter(t *testing.T) {
	pplxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer pplx-key", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "Go Release Notes", "url": "https://go.dev/doc/go1.26", "snippet": "Go 1.26 release", "date": "2026-02-01", "score": 0.98},
				{"title": "Spam Blog", "url": "https://spam.example.com/go", "snippet": "spam", "date": "2026-02-02", "score": 0.50},
			},
		})
	}))
	defer pplxSrv.Close()

	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "Tavily Hit", "url": "https://docs.example.org/rag", "content": "RAG architecture guide", "score": 0.91, "published_date": "2026-01-10"},
			},
		})
	}))
	defer tavilySrv.Close()

	exaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "exa-key", r.Header.Get("x-api-key"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "Exa Paper", "url": "https://arxiv.org/abs/2601.00001", "text": "Neural retrieval", "score": 0.89, "publishedDate": "2026-01-05"},
			},
		})
	}))
	defer exaSrv.Close()

	braveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "brave-token", r.Header.Get("X-Subscription-Token"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"web": map[string]any{
				"results": []map[string]any{
					{"title": "Brave Result", "url": "https://pkg.go.dev/net/http", "description": "HTTP package docs", "page_age": "2026-03-01"},
				},
			},
		})
	}))
	defer braveSrv.Close()

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "gem-key", r.Header.Get("x-goog-api-key"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{"parts": []map[string]string{{"text": "Grounded answer"}}},
					"groundingMetadata": map[string]any{
						"groundingChunks": []map[string]any{
							{"web": map[string]string{"uri": "https://cloud.google.com/vertex-ai", "title": "Vertex AI Docs"}},
						},
						"groundingSupports": []map[string]any{
							{
								"segment":               map[string]string{"text": "Vertex AI provides managed generative models."},
								"groundingChunkIndices": []int{0},
								"confidenceScores":      []float64{0.94},
							},
						},
					},
				},
			},
		})
	}))
	defer geminiSrv.Close()

	var (
		mu          sync.Mutex
		spendEvents []SpendEvent
	)
	handler, err := NewSearchHandler(SearchConfig{
		Perplexity:           SearchBackendConfig{BaseURL: pplxSrv.URL, APIKey: "pplx-key"},
		Tavily:               SearchBackendConfig{BaseURL: tavilySrv.URL, APIKey: "tvly-key"},
		Exa:                  SearchBackendConfig{BaseURL: exaSrv.URL, APIKey: "exa-key"},
		Brave:                SearchBackendConfig{BaseURL: braveSrv.URL, APIKey: "brave-token"},
		Gemini:               SearchBackendConfig{BaseURL: geminiSrv.URL, APIKey: "gem-key"},
		AllowPrivateNetworks: true,
		SpendHook: func(_ context.Context, ev SpendEvent) {
			mu.Lock()
			spendEvents = append(spendEvents, ev)
			mu.Unlock()
		},
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		provider string
		filter   []string
		wantURL  string
	}{
		{"perplexity", []string{"go.dev", "-spam.example.com"}, "https://go.dev/doc/go1.26"},
		{"tavily", nil, "https://docs.example.org/rag"},
		{"exa", nil, "https://arxiv.org/abs/2601.00001"},
		{"brave", nil, "https://pkg.go.dev/net/http"},
		{"gemini", nil, "https://cloud.google.com/vertex-ai"},
	} {
		payload, _ := json.Marshal(map[string]any{
			"query":                "test query",
			"provider":             tc.provider,
			"max_results":          5,
			"search_domain_filter": tc.filter,
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/search", bytes.NewReader(payload)))
		require.Equal(t, http.StatusOK, rec.Code, "provider=%s body=%s", tc.provider, rec.Body.String())

		var sr SearchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sr))
		assert.Equal(t, "list", sr.Object)
		assert.Equal(t, tc.provider, sr.Provider)
		require.Len(t, sr.Results, 1)
		assert.Equal(t, tc.wantURL, sr.Results[0].URL)
		assert.NotEmpty(t, sr.Results[0].Snippet)
	}

	mu.Lock()
	assert.Len(t, spendEvents, 5)
	mu.Unlock()
}

func TestPromptsVersioningRenderingAndResolve(t *testing.T) {
	st := openTestStore(t)

	handler, err := NewPromptsHandler(PromptsConfig{
		Store:           st,
		TenantExtractor: headerTenantExtractor,
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	doReq := func(method, path, tenant string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if tenant != "" {
			req.Header.Set("X-Tenant-ID", tenant)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Create v1
	recCreate := doReq(http.MethodPost, "/v1/prompts", "tenant-a", map[string]any{
		"name":          "customer-greeting",
		"system_prompt": "You represent {{company}}.",
		"template":      "Hello {{name}}, welcome to {{company}}!",
		"model":         "gpt-4o-mini",
		"tags":          []string{"prod"},
	})
	require.Equal(t, http.StatusOK, recCreate.Code)
	var created struct {
		ID            string `json:"id"`
		LatestVersion int    `json:"latest_version"`
	}
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &created))
	assert.Equal(t, 1, created.LatestVersion)

	// 2. PUT creates immutable v2
	recV2 := doReq(http.MethodPut, "/v1/prompts/"+created.ID, "tenant-a", map[string]any{
		"system_prompt":  "You are a senior advisor at {{company}}.",
		"template":       "Good day {{name}} ({{tier}}), how can {{company}} help?",
		"model":          "gpt-4o",
		"commit_message": "add tier variable",
	})
	require.Equal(t, http.StatusOK, recV2.Code)
	assert.Contains(t, recV2.Body.String(), `"latest_version":2`)

	// 3. List versions
	recVers := doReq(http.MethodGet, "/v1/prompts/"+created.ID+"/versions", "tenant-a", nil)
	require.Equal(t, http.StatusOK, recVers.Code)
	var versResp struct {
		Data []store.PromptVersionRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recVers.Body.Bytes(), &versResp))
	assert.Len(t, versResp.Data, 2)

	// 4. Render strict rejects missing {{tier}}
	recMissing := doReq(http.MethodPost, "/v1/prompts/"+created.ID+"/render", "tenant-a", map[string]any{
		"variables": map[string]string{"name": "Alice", "company": "Acme"},
	})
	require.Equal(t, http.StatusBadRequest, recMissing.Code)
	assert.Contains(t, recMissing.Body.String(), "tier")

	// 5. Render with defaults succeeds
	recDefault := doReq(http.MethodPost, "/v1/prompts/"+created.ID+"/render", "tenant-a", map[string]any{
		"variables": map[string]string{"name": "Alice", "company": "Acme"},
		"defaults":  map[string]string{"tier": "enterprise"},
	})
	require.Equal(t, http.StatusOK, recDefault.Code)
	var rendered ResolvedPrompt
	require.NoError(t, json.Unmarshal(recDefault.Body.Bytes(), &rendered))
	assert.Equal(t, "Good day Alice (enterprise), how can Acme help?", rendered.Rendered)
	assert.Equal(t, "You are a senior advisor at Acme.", rendered.SystemPrompt)
	assert.Empty(t, rendered.MissingVariables)

	// 6. Exported ResolvePrompt resolves immutable version 1 directly for server/ integration
	resolvedV1, err := ResolvePrompt(context.Background(), st, created.ID, 1, map[string]string{"name": "Bob", "company": "Acme"})
	require.NoError(t, err)
	assert.Equal(t, 1, resolvedV1.Version)
	assert.Equal(t, "Hello Bob, welcome to Acme!", resolvedV1.Rendered)
	assert.Equal(t, "gpt-4o-mini", resolvedV1.Model)

	// 7. Exported RenderPromptTemplate helper
	outStr, missing := RenderPromptTemplate("Hi {{ a }} and {{b}} and {{a}}", map[string]string{"a": "1"})
	assert.Equal(t, "Hi 1 and {{b}} and 1", outStr)
	assert.Equal(t, []string{"b"}, missing)

	// 8. Delete prompt
	recDel := doReq(http.MethodDelete, "/v1/prompts/"+created.ID, "tenant-a", nil)
	require.Equal(t, http.StatusOK, recDel.Code)
}

func TestEvalsAllGradersAndLLMJudge(t *testing.T) {
	st := openTestStore(t)

	handler, err := NewEvalsHandler(EvalsConfig{
		Store:             st,
		DefaultModel:      "gpt-4o-mini",
		DefaultJudgeModel: "gpt-4o",
		Chat: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			// Judge call uses judge model
			if req.Model == "gpt-4o" {
				userPrompt := ""
				if len(req.Messages) > 1 && req.Messages[1].Content != nil && req.Messages[1].Content.String != nil {
					userPrompt = *req.Messages[1].Content.String
				}
				if strings.Contains(userPrompt, "WRONG_CITY") {
					return makeChatResponse("gpt-4o", "```json\n{\"passed\": false, \"score\": 0.1, \"reason\": \"incorrect capital\"}\n```", 50, 20), nil
				}
				return makeChatResponse("gpt-4o", `{"passed": true, "score": 0.95, "reason": "accurate answer"}`, 50, 20), nil
			}

			// Candidate model responses
			input := *req.Messages[len(req.Messages)-1].Content.String
			switch input {
			case "item-pass":
				return makeChatResponse(req.Model, `{"city": "Paris", "meta": {"code": "FR-75"}}`, 20, 15), nil
			case "item-fail":
				return makeChatResponse(req.Model, `{"city": "WRONG_CITY"}`, 20, 10), nil
			default:
				return makeChatResponse(req.Model, "Paris", 10, 5), nil
			}
		},
		TenantExtractor: headerTenantExtractor,
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	doReq := func(method, path, tenant string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if tenant != "" {
			req.Header.Set("X-Tenant-ID", tenant)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Create Eval covering contains, regex, json_valid, json_keys (nested), and llm_judge
	recCreate := doReq(http.MethodPost, "/v1/evals", "tenant-a", map[string]any{
		"name": "capital-json-eval",
		"testing_criteria": []EvalCriterion{
			{Name: "has-paris", Type: "contains", Expected: "Paris"},
			{Name: "code-regex", Type: "regex", Pattern: `FR-\d{2}`},
			{Name: "valid-json", Type: "json_valid"},
			{Name: "req-keys", Type: "json_keys", RequiredKeys: []string{"city", "meta.code"}},
			{Name: "judge", Type: "llm_judge", Model: "gpt-4o", PassThreshold: 0.8},
		},
	})
	require.Equal(t, http.StatusOK, recCreate.Code)
	var evalResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &evalResp))
	require.NotEmpty(t, evalResp.ID)

	// 2. Run eval on 2 items (1 passes all 5 graders, 1 fails)
	recRun := doReq(http.MethodPost, "/v1/evals/"+evalResp.ID+"/runs", "tenant-a", map[string]any{
		"name":  "run-1",
		"model": "gpt-4o-mini",
		"items": []EvalDatasetItem{
			{ID: "i1", Input: "item-pass", Expected: "Paris"},
			{ID: "i2", Input: "item-fail", Expected: "Paris"},
		},
	})
	require.Equal(t, http.StatusOK, recRun.Code)
	var runResp struct {
		ID           string           `json:"id"`
		Status       string           `json:"status"`
		ResultCounts EvalResultCounts `json:"result_counts"`
		Results      []EvalItemResult `json:"results"`
	}
	require.NoError(t, json.Unmarshal(recRun.Body.Bytes(), &runResp))
	assert.Equal(t, "completed", runResp.Status)
	assert.Equal(t, EvalResultCounts{Total: 2, Passed: 1, Failed: 1, Errored: 0}, runResp.ResultCounts)
	require.Len(t, runResp.Results, 2)
	assert.True(t, runResp.Results[0].Passed)
	assert.False(t, runResp.Results[1].Passed)
	require.Len(t, runResp.Results[0].Grades, 5)
	assert.Equal(t, "accurate answer", runResp.Results[0].Grades[4].Reason)
	assert.InDelta(t, 0.95, runResp.Results[0].Grades[4].Score, 1e-6)

	// 3. Test exact_match grader separately
	recExact := doReq(http.MethodPost, "/v1/evals/"+evalResp.ID+"/runs", "tenant-a", map[string]any{
		"name":             "exact-run",
		"model":            "gpt-4o-mini",
		"testing_criteria": []EvalCriterion{{Type: "exact_match", CaseSensitive: true}},
		"items":            []EvalDatasetItem{{Input: "capital?", Expected: "Paris"}},
	})
	require.Equal(t, http.StatusOK, recExact.Code)
	assert.Contains(t, recExact.Body.String(), `"passed":1`)

	// 4. Get run & List runs & Delete eval
	recGetRun := doReq(http.MethodGet, "/v1/evals/"+evalResp.ID+"/runs/"+runResp.ID, "tenant-a", nil)
	require.Equal(t, http.StatusOK, recGetRun.Code)

	recListRuns := doReq(http.MethodGet, "/v1/evals/"+evalResp.ID+"/runs", "tenant-a", nil)
	require.Equal(t, http.StatusOK, recListRuns.Code)

	recDel := doReq(http.MethodDelete, "/v1/evals/"+evalResp.ID, "tenant-a", nil)
	require.Equal(t, http.StatusOK, recDel.Code)
}
