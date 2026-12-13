package enterpriseapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/store"
)

const (
	defaultVectorChunkSizeTokens = 800
	defaultVectorChunkOverlap    = 400
	defaultFallbackEmbedDims     = 256
	defaultVectorSearchMax       = 10
	maxVectorSearchResults       = 50
	defaultRAGTopK               = 5
	defaultRAGChatModel          = "gpt-4o-mini"
)

// VectorRAGConfig configures the OpenAI-compatible Vector Stores and RAG handler.
type VectorRAGConfig struct {
	Store                     *store.Store
	Embed                     EmbedFunc
	Chat                      ChatFunc
	FileReader                FileReader
	DefaultEmbeddingModel     string
	DefaultChatModel          string
	DefaultChunkSizeTokens    int
	DefaultChunkOverlapTokens int
	SpendHook                 SpendHook
	TenantExtractor           TenantExtractor
	Logger                    *zap.Logger
}

// VectorRAGHandler serves /v1/vector_stores/* and /v1/rag/* endpoints backed by *store.Store.
type VectorRAGHandler struct {
	store                 *store.Store
	embed                 EmbedFunc
	chat                  ChatFunc
	fileReader            FileReader
	defaultEmbeddingModel string
	defaultChatModel      string
	defaultChunkSize      int
	defaultChunkOverlap   int
	spendHook             SpendHook
	tenantExtractor       TenantExtractor
	logger                *zap.Logger
}

// NewVectorRAGHandler constructs a VectorRAGHandler.
func NewVectorRAGHandler(cfg VectorRAGConfig) (*VectorRAGHandler, error) {
	if cfg.Store == nil {
		return nil, errors.New("enterpriseapi: store is required for VectorRAGHandler")
	}
	chunkSize := cfg.DefaultChunkSizeTokens
	if chunkSize <= 0 {
		chunkSize = defaultVectorChunkSizeTokens
	}
	chunkOverlap := cfg.DefaultChunkOverlapTokens
	if chunkOverlap < 0 {
		chunkOverlap = 0
	}
	if chunkOverlap >= chunkSize {
		chunkOverlap = chunkSize / 2
	}
	chatModel := strings.TrimSpace(cfg.DefaultChatModel)
	if chatModel == "" {
		chatModel = defaultRAGChatModel
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	return &VectorRAGHandler{
		store:                 cfg.Store,
		embed:                 cfg.Embed,
		chat:                  cfg.Chat,
		fileReader:            cfg.FileReader,
		defaultEmbeddingModel: strings.TrimSpace(cfg.DefaultEmbeddingModel),
		defaultChatModel:      chatModel,
		defaultChunkSize:      chunkSize,
		defaultChunkOverlap:   chunkOverlap,
		spendHook:             cfg.SpendHook,
		tenantExtractor:       cfg.TenantExtractor,
		logger:                logger,
	}, nil
}

// RegisterRoutes mounts Vector Store and RAG routes on mux.
func (h *VectorRAGHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/v1/vector_stores", h)
	mux.Handle("/v1/vector_stores/", h)
	mux.Handle("/v1/rag/", h)
}

// ServeHTTP dispatches /v1/vector_stores* and /v1/rag/* requests.
func (h *VectorRAGHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimRight(r.URL.Path, "/")

	switch path {
	case "/v1/vector_stores":
		switch r.Method {
		case http.MethodPost:
			h.handleCreateVectorStore(w, r)
		case http.MethodGet:
			h.handleListVectorStores(w, r)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		}
		return
	case "/v1/rag/ingest":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handleRAGIngest(w, r)
		return
	case "/v1/rag/query":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handleRAGQuery(w, r)
		return
	}

	if strings.HasPrefix(path, "/v1/vector_stores/") {
		rel := strings.TrimPrefix(path, "/v1/vector_stores/")
		parts := strings.Split(rel, "/")
		switch len(parts) {
		case 1:
			id := parts[0]
			switch r.Method {
			case http.MethodGet:
				h.handleGetVectorStore(w, r, id)
			case http.MethodPost:
				h.handleUpdateVectorStore(w, r, id)
			case http.MethodDelete:
				h.handleDeleteVectorStore(w, r, id)
			default:
				writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			}
			return
		case 2:
			id, sub := parts[0], parts[1]
			switch sub {
			case "files":
				switch r.Method {
				case http.MethodPost:
					h.handleAddVectorStoreFile(w, r, id)
				case http.MethodGet:
					h.handleListVectorStoreFiles(w, r, id)
				default:
					writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
				}
				return
			case "search":
				if r.Method != http.MethodPost {
					writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
					return
				}
				h.handleSearchVectorStore(w, r, id)
				return
			}
		case 3:
			id, sub, fileID := parts[0], parts[1], parts[2]
			if sub == "files" && r.Method == http.MethodDelete {
				h.handleDeleteVectorStoreFile(w, r, id, fileID)
				return
			}
		}
	}

	writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Endpoint not found")
}

// --- OpenAI-compatible wire structs ---

type vectorStoreResponse struct {
	ID             string            `json:"id"`
	Object         string            `json:"object"`
	Name           string            `json:"name"`
	Status         string            `json:"status"`
	EmbeddingModel string            `json:"embedding_model,omitempty"`
	Dimensions     int               `json:"dimensions,omitempty"`
	UsageBytes     int64             `json:"usage_bytes"`
	FileCounts     vectorFileCounts  `json:"file_counts"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	ExpiresAt      *int64            `json:"expires_at,omitempty"`
	CreatedAt      int64             `json:"created_at"`
}

type vectorFileCounts struct {
	InProgress int `json:"in_progress"`
	Completed  int `json:"completed"`
	Failed     int `json:"failed"`
	Cancelled  int `json:"cancelled"`
	Total      int `json:"total"`
}

type vectorStoreFileResponse struct {
	ID            string            `json:"id"`
	Object        string            `json:"object"`
	VectorStoreID string            `json:"vector_store_id"`
	FileID        string            `json:"file_id,omitempty"`
	Filename      string            `json:"filename,omitempty"`
	Status        string            `json:"status"`
	ChunkCount    int               `json:"chunk_count"`
	UsageBytes    int64             `json:"usage_bytes"`
	LastError     string            `json:"last_error,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`
	CreatedAt     int64             `json:"created_at"`
}

type chunkingStrategyRequest struct {
	Type   string `json:"type"`
	Static *struct {
		MaxChunkSizeTokens int `json:"max_chunk_size_tokens"`
		ChunkOverlapTokens int `json:"chunk_overlap_tokens"`
	} `json:"static,omitempty"`
}

type expiresAfterRequest struct {
	Anchor string `json:"anchor"`
	Days   int    `json:"days"`
}

func toVectorStoreResponse(rec *store.VectorStoreRecord) vectorStoreResponse {
	resp := vectorStoreResponse{
		ID:             rec.ID,
		Object:         "vector_store",
		Name:           rec.Name,
		Status:         rec.Status,
		EmbeddingModel: rec.EmbeddingModel,
		Dimensions:     rec.Dimensions,
		UsageBytes:     rec.UsageBytes,
		FileCounts: vectorFileCounts{
			Completed: rec.FileCount,
			Total:     rec.FileCount,
		},
		Metadata:  rec.Metadata,
		CreatedAt: rec.CreatedAt.Unix(),
	}
	if rec.ExpiresAt != nil {
		ts := rec.ExpiresAt.Unix()
		resp.ExpiresAt = &ts
	}
	return resp
}

func toVectorStoreFileResponse(rec *store.VectorStoreFileRecord) vectorStoreFileResponse {
	return vectorStoreFileResponse{
		ID:            rec.ID,
		Object:        "vector_store.file",
		VectorStoreID: rec.VectorStoreID,
		FileID:        rec.FileID,
		Filename:      rec.Filename,
		Status:        rec.Status,
		ChunkCount:    rec.ChunkCount,
		UsageBytes:    rec.UsageBytes,
		LastError:     rec.LastError,
		Attributes:    rec.Attributes,
		CreatedAt:     rec.CreatedAt.Unix(),
	}
}

func (h *VectorRAGHandler) getOwnedVectorStore(ctx context.Context, id string, caller TenantInfo) (*store.VectorStoreRecord, int, error) {
	rec, err := h.store.GetVectorStore(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusNotFound, errors.New("vector store not found")
		}
		return nil, http.StatusInternalServerError, err
	}
	if !tenantCanAccess(rec.TenantID, rec.OrgID, caller) {
		return nil, http.StatusNotFound, errors.New("vector store not found")
	}
	return rec, http.StatusOK, nil
}

func (h *VectorRAGHandler) handleCreateVectorStore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name           string               `json:"name"`
		EmbeddingModel string               `json:"embedding_model"`
		Metadata       map[string]string    `json:"metadata"`
		ExpiresAfter   *expiresAfterRequest `json:"expires_after"`
		FileIDs        []string             `json:"file_ids"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}

	caller := extractTenant(h.tenantExtractor, r)
	embedModel := strings.TrimSpace(req.EmbeddingModel)
	if embedModel == "" {
		embedModel = h.defaultEmbeddingModel
	}

	rec := &store.VectorStoreRecord{
		Name:           strings.TrimSpace(req.Name),
		TenantID:       caller.TenantID,
		OrgID:          caller.OrgID,
		TeamID:         caller.TeamID,
		EmbeddingModel: embedModel,
		Status:         "completed",
		Metadata:       req.Metadata,
	}
	if req.ExpiresAfter != nil && req.ExpiresAfter.Days > 0 {
		exp := time.Now().UTC().Add(time.Duration(req.ExpiresAfter.Days) * 24 * time.Hour)
		rec.ExpiresAt = &exp
	}

	if err := h.store.CreateVectorStore(r.Context(), rec); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to create vector store")
		return
	}

	// Optional initial file_ids ingestion if FileReader is configured.
	for _, fid := range req.FileIDs {
		fid = strings.TrimSpace(fid)
		if fid == "" || h.fileReader == nil {
			continue
		}
		if _, ingestErr := h.ingestFile(r.Context(), rec, caller, vectorFileIngestInput{FileID: fid}); ingestErr != nil {
			h.logger.Warn("failed to ingest initial vector store file", zap.String("file_id", fid), zap.Error(ingestErr))
		}
	}

	if refreshed, err := h.store.GetVectorStore(r.Context(), rec.ID); err == nil {
		rec = refreshed
	}
	writeJSON(w, http.StatusOK, toVectorStoreResponse(rec))
}

func (h *VectorRAGHandler) handleListVectorStores(w http.ResponseWriter, r *http.Request) {
	caller := extractTenant(h.tenantExtractor, r)
	limit := parseLimitQuery(r, 50, 200)
	recs, err := h.store.ListVectorStores(r.Context(), caller.TenantID, limit)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to list vector stores")
		return
	}
	data := make([]vectorStoreResponse, 0, len(recs))
	for _, rec := range recs {
		if !tenantCanAccess(rec.TenantID, rec.OrgID, caller) {
			continue
		}
		data = append(data, toVectorStoreResponse(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":   "list",
		"data":     data,
		"has_more": false,
	})
}

func (h *VectorRAGHandler) handleGetVectorStore(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	rec, status, err := h.getOwnedVectorStore(r.Context(), id, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toVectorStoreResponse(rec))
}

func (h *VectorRAGHandler) handleUpdateVectorStore(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	rec, status, err := h.getOwnedVectorStore(r.Context(), id, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	var req struct {
		Name           *string              `json:"name"`
		EmbeddingModel *string              `json:"embedding_model"`
		Metadata       map[string]string    `json:"metadata"`
		ExpiresAfter   *expiresAfterRequest `json:"expires_after"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}
	if req.Name != nil {
		rec.Name = strings.TrimSpace(*req.Name)
	}
	if req.EmbeddingModel != nil {
		rec.EmbeddingModel = strings.TrimSpace(*req.EmbeddingModel)
	}
	if req.Metadata != nil {
		rec.Metadata = req.Metadata
	}
	if req.ExpiresAfter != nil && req.ExpiresAfter.Days > 0 {
		exp := time.Now().UTC().Add(time.Duration(req.ExpiresAfter.Days) * 24 * time.Hour)
		rec.ExpiresAt = &exp
	}

	if err := h.store.UpdateVectorStore(r.Context(), rec); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to update vector store")
		return
	}
	writeJSON(w, http.StatusOK, toVectorStoreResponse(rec))
}

func (h *VectorRAGHandler) handleDeleteVectorStore(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedVectorStore(r.Context(), id, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	if err := h.store.DeleteVectorStore(r.Context(), id); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to delete vector store")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"object":  "vector_store.deleted",
		"deleted": true,
	})
}

type vectorFileIngestInput struct {
	FileID             string                   `json:"file_id"`
	Filename           string                   `json:"filename"`
	Content            string                   `json:"content"`
	Chunks             []string                 `json:"chunks"`
	Attributes         map[string]string        `json:"attributes"`
	EmbeddingModel     string                   `json:"embedding_model"`
	MaxChunkSizeTokens int                      `json:"max_chunk_size_tokens"`
	ChunkOverlapTokens int                      `json:"chunk_overlap_tokens"`
	ChunkingStrategy   *chunkingStrategyRequest `json:"chunking_strategy"`
}

func (h *VectorRAGHandler) handleAddVectorStoreFile(w http.ResponseWriter, r *http.Request, vectorStoreID string) {
	caller := extractTenant(h.tenantExtractor, r)
	vs, status, err := h.getOwnedVectorStore(r.Context(), vectorStoreID, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	var req vectorFileIngestInput
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}

	fileRec, err := h.ingestFile(r.Context(), vs, caller, req)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "ingest_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toVectorStoreFileResponse(fileRec))
}

func (h *VectorRAGHandler) ingestFile(
	ctx context.Context,
	vs *store.VectorStoreRecord,
	caller TenantInfo,
	req vectorFileIngestInput,
) (*store.VectorStoreFileRecord, error) {
	maxChunkSize := h.defaultChunkSize
	chunkOverlap := h.defaultChunkOverlap
	if req.MaxChunkSizeTokens > 0 {
		maxChunkSize = req.MaxChunkSizeTokens
	}
	if req.ChunkOverlapTokens > 0 {
		chunkOverlap = req.ChunkOverlapTokens
	}
	if req.ChunkingStrategy != nil && req.ChunkingStrategy.Static != nil {
		if req.ChunkingStrategy.Static.MaxChunkSizeTokens > 0 {
			maxChunkSize = req.ChunkingStrategy.Static.MaxChunkSizeTokens
		}
		if req.ChunkingStrategy.Static.ChunkOverlapTokens >= 0 {
			chunkOverlap = req.ChunkingStrategy.Static.ChunkOverlapTokens
		}
	}
	if chunkOverlap >= maxChunkSize {
		chunkOverlap = max(0, maxChunkSize/2)
	}

	filename := strings.TrimSpace(req.Filename)
	fileID := strings.TrimSpace(req.FileID)
	rawContent := req.Content
	var chunkTexts []string

	switch {
	case len(req.Chunks) > 0:
		for _, ch := range req.Chunks {
			if trimmed := strings.TrimSpace(ch); trimmed != "" {
				chunkTexts = append(chunkTexts, trimmed)
			}
		}
	case strings.TrimSpace(rawContent) != "":
		chunkTexts = splitTextIntoChunks(rawContent, maxChunkSize, chunkOverlap)
	case fileID != "":
		if h.fileReader == nil {
			return nil, errors.New("file_id provided but no file reader is configured; provide inline content or chunks")
		}
		readName, data, err := h.fileReader(fileID)
		if err != nil {
			return nil, fmt.Errorf("read file %q: %w", fileID, err)
		}
		if filename == "" {
			filename = readName
		}
		rawContent = string(data)
		chunkTexts = splitTextIntoChunks(rawContent, maxChunkSize, chunkOverlap)
	default:
		return nil, errors.New("one of content, chunks, or file_id is required")
	}

	if len(chunkTexts) == 0 {
		return nil, errors.New("document produced zero non-empty chunks")
	}

	embedModel := strings.TrimSpace(req.EmbeddingModel)
	if embedModel == "" {
		embedModel = strings.TrimSpace(vs.EmbeddingModel)
	}
	if embedModel == "" {
		embedModel = h.defaultEmbeddingModel
	}

	vectors, usedEmbedModel, err := h.computeEmbeddings(ctx, embedModel, vs.Dimensions, chunkTexts, caller)
	if err != nil {
		return nil, err
	}

	vsfID := generateRandomID("vsf")
	if fileID == "" {
		fileID = vsfID
	}

	var usageBytes int64
	if rawContent != "" {
		usageBytes = int64(len(rawContent))
	} else {
		for _, ch := range chunkTexts {
			usageBytes += int64(len(ch))
		}
	}

	fileRec := &store.VectorStoreFileRecord{
		ID:            vsfID,
		VectorStoreID: vs.ID,
		FileID:        fileID,
		Filename:      filename,
		Status:        "completed",
		ChunkCount:    len(chunkTexts),
		UsageBytes:    usageBytes,
		Attributes:    req.Attributes,
	}

	chunkRecs := make([]*store.VectorChunkRecord, len(chunkTexts))
	for i, text := range chunkTexts {
		chunkAttrs := make(map[string]string, len(req.Attributes)+1)
		for k, v := range req.Attributes {
			chunkAttrs[k] = v
		}
		if filename != "" {
			if _, exists := chunkAttrs["filename"]; !exists {
				chunkAttrs["filename"] = filename
			}
		}
		chunkRecs[i] = &store.VectorChunkRecord{
			VectorStoreID: vs.ID,
			FileID:        fileID,
			ChunkIndex:    i,
			Content:       text,
			Embedding:     vectors[i],
			Attributes:    chunkAttrs,
		}
	}

	if err := h.store.AddVectorStoreFileAndChunks(ctx, fileRec, chunkRecs); err != nil {
		return nil, fmt.Errorf("persist vector store file: %w", err)
	}

	// Persist learned vector dimensions / model on the vector store header if unset.
	needsUpdate := false
	if vs.Dimensions == 0 && len(vectors) > 0 && len(vectors[0]) > 0 {
		vs.Dimensions = len(vectors[0])
		needsUpdate = true
	}
	if vs.EmbeddingModel == "" && usedEmbedModel != "" {
		vs.EmbeddingModel = usedEmbedModel
		needsUpdate = true
	}
	if needsUpdate {
		if latest, err := h.store.GetVectorStore(ctx, vs.ID); err == nil {
			latest.Dimensions = vs.Dimensions
			latest.EmbeddingModel = vs.EmbeddingModel
			_ = h.store.UpdateVectorStore(ctx, latest)
		}
	}

	return fileRec, nil
}

func (h *VectorRAGHandler) computeEmbeddings(
	ctx context.Context,
	embedModel string,
	expectedDims int,
	texts []string,
	caller TenantInfo,
) ([][]float64, string, error) {
	if h.embed != nil && embedModel != "" {
		vecs, err := h.embed(ctx, embedModel, texts)
		if err != nil {
			return nil, "", fmt.Errorf("compute embeddings via %q: %w", embedModel, err)
		}
		if len(vecs) != len(texts) {
			return nil, "", fmt.Errorf("embedding provider returned %d vectors for %d inputs", len(vecs), len(texts))
		}
		totalTokens := 0
		for _, t := range texts {
			totalTokens += estimateTextTokens(t)
		}
		costUSD := cost.RoundUSD(cost.CalculateCost(embedModel, totalTokens, 0))
		emitSpend(ctx, h.spendHook, SpendEvent{
			Provider:    "vector_store",
			Model:       embedModel,
			Operation:   "embedding",
			InputTokens: totalTokens,
			CostUSD:     costUSD,
			Tenant:      caller,
		})
		return vecs, embedModel, nil
	}

	dims := expectedDims
	if dims <= 0 || dims > 4096 {
		dims = defaultFallbackEmbedDims
	}
	vecs := make([][]float64, len(texts))
	for i, text := range texts {
		vecs[i] = deterministicHashEmbedding(text, dims)
	}
	return vecs, "local-hash-v1", nil
}

func (h *VectorRAGHandler) handleListVectorStoreFiles(w http.ResponseWriter, r *http.Request, vectorStoreID string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedVectorStore(r.Context(), vectorStoreID, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	files, err := h.store.ListVectorStoreFiles(r.Context(), vectorStoreID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to list vector store files")
		return
	}
	data := make([]vectorStoreFileResponse, 0, len(files))
	for _, f := range files {
		data = append(data, toVectorStoreFileResponse(f))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":   "list",
		"data":     data,
		"has_more": false,
	})
}

func (h *VectorRAGHandler) handleDeleteVectorStoreFile(w http.ResponseWriter, r *http.Request, vectorStoreID, fileID string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedVectorStore(r.Context(), vectorStoreID, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	// Resolve underlying file_id so DeleteVectorStoreFile clears matching vector_chunks too.
	targetID := fileID
	if files, err := h.store.ListVectorStoreFiles(r.Context(), vectorStoreID); err == nil {
		for _, f := range files {
			if f.ID == fileID && f.FileID != "" {
				targetID = f.FileID
				break
			}
		}
	}

	if err := h.store.DeleteVectorStoreFile(r.Context(), vectorStoreID, targetID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Vector store file not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to delete vector store file")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      fileID,
		"object":  "vector_store.file.deleted",
		"deleted": true,
	})
}

type vectorSearchRequest struct {
	Query          string          `json:"query"`
	MaxNumResults  int             `json:"max_num_results"`
	Filters        json.RawMessage `json:"filters"`
	ScoreThreshold float64         `json:"score_threshold"`
	RankingOptions *struct {
		Ranker         string  `json:"ranker"`
		ScoreThreshold float64 `json:"score_threshold"`
	} `json:"ranking_options"`
}

type vectorSearchHit struct {
	VectorStoreID string
	FileID        string
	Filename      string
	ChunkID       string
	ChunkIndex    int
	Score         float64
	Content       string
	Attributes    map[string]string
}

func (h *VectorRAGHandler) handleSearchVectorStore(w http.ResponseWriter, r *http.Request, vectorStoreID string) {
	caller := extractTenant(h.tenantExtractor, r)
	vs, status, err := h.getOwnedVectorStore(r.Context(), vectorStoreID, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	var req vectorSearchRequest
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_query", "query is required")
		return
	}

	maxResults := req.MaxNumResults
	if maxResults <= 0 {
		maxResults = defaultVectorSearchMax
	}
	if maxResults > maxVectorSearchResults {
		maxResults = maxVectorSearchResults
	}
	threshold := req.ScoreThreshold
	if req.RankingOptions != nil && req.RankingOptions.ScoreThreshold > threshold {
		threshold = req.RankingOptions.ScoreThreshold
	}

	hits, err := h.searchStores(r.Context(), []*store.VectorStoreRecord{vs}, query, maxResults, threshold, req.Filters, caller)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "search_failed", err.Error())
		return
	}

	data := make([]map[string]any, 0, len(hits))
	for _, hit := range hits {
		data = append(data, map[string]any{
			"file_id":    hit.FileID,
			"filename":   hit.Filename,
			"chunk_id":   hit.ChunkID,
			"score":      hit.Score,
			"attributes": hit.Attributes,
			"content": []map[string]string{
				{
					"type": "text",
					"text": hit.Content,
				},
			},
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"object":       "vector_store.search_results.page",
		"search_query": query,
		"data":         data,
		"has_more":     false,
	})
}

func (h *VectorRAGHandler) searchStores(
	ctx context.Context,
	stores []*store.VectorStoreRecord,
	query string,
	maxResults int,
	scoreThreshold float64,
	rawFilters json.RawMessage,
	caller TenantInfo,
) ([]vectorSearchHit, error) {
	filterFn, err := compileAttributeFilter(rawFilters)
	if err != nil {
		return nil, err
	}

	var allHits []vectorSearchHit
	queryVecCache := make(map[string][]float64)

	for _, vs := range stores {
		chunks, err := h.store.ListVectorChunks(ctx, vs.ID)
		if err != nil {
			return nil, fmt.Errorf("load vector chunks: %w", err)
		}
		if len(chunks) == 0 {
			continue
		}

		// Determine filename lookup per file_id.
		fileNames := make(map[string]string)
		if files, fErr := h.store.ListVectorStoreFiles(ctx, vs.ID); fErr == nil {
			for _, f := range files {
				if f.Filename != "" {
					fileNames[f.FileID] = f.Filename
					fileNames[f.ID] = f.Filename
				}
			}
		}

		embedModel := strings.TrimSpace(vs.EmbeddingModel)
		if embedModel == "local-hash-v1" {
			embedModel = ""
		}
		if embedModel == "" {
			embedModel = h.defaultEmbeddingModel
		}
		dims := vs.Dimensions
		if dims <= 0 && len(chunks[0].Embedding) > 0 {
			dims = len(chunks[0].Embedding)
		}

		cacheKey := fmt.Sprintf("%s|%d", embedModel, dims)
		queryVec, ok := queryVecCache[cacheKey]
		if !ok {
			vecs, _, embErr := h.computeEmbeddings(ctx, embedModel, dims, []string{query}, caller)
			if embErr != nil {
				return nil, embErr
			}
			queryVec = vecs[0]
			queryVecCache[cacheKey] = queryVec
		}

		for _, ch := range chunks {
			if filterFn != nil && !filterFn(ch.Attributes) {
				continue
			}
			score := cosineSimilarity(queryVec, ch.Embedding)
			if score < scoreThreshold {
				continue
			}
			fname := fileNames[ch.FileID]
			if fname == "" && ch.Attributes != nil {
				fname = ch.Attributes["filename"]
			}
			allHits = append(allHits, vectorSearchHit{
				VectorStoreID: vs.ID,
				FileID:        ch.FileID,
				Filename:      fname,
				ChunkID:       ch.ID,
				ChunkIndex:    ch.ChunkIndex,
				Score:         score,
				Content:       ch.Content,
				Attributes:    ch.Attributes,
			})
		}
	}

	sort.Slice(allHits, func(i, j int) bool {
		if allHits[i].Score == allHits[j].Score {
			return allHits[i].ChunkID < allHits[j].ChunkID
		}
		return allHits[i].Score > allHits[j].Score
	})
	if len(allHits) > maxResults {
		allHits = allHits[:maxResults]
	}
	return allHits, nil
}

// --- End-to-End RAG Endpoints ---

func (h *VectorRAGHandler) handleRAGIngest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VectorStoreID      string                  `json:"vector_store_id"`
		VectorStoreName    string                  `json:"vector_store_name"`
		EmbeddingModel     string                  `json:"embedding_model"`
		Metadata           map[string]string       `json:"metadata"`
		Documents          []vectorFileIngestInput `json:"documents"`
		Content            string                  `json:"content"`
		Filename           string                  `json:"filename"`
		FileID             string                  `json:"file_id"`
		Attributes         map[string]string       `json:"attributes"`
		MaxChunkSizeTokens int                     `json:"max_chunk_size_tokens"`
		ChunkOverlapTokens int                     `json:"chunk_overlap_tokens"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}

	docs := req.Documents
	if len(docs) == 0 && (strings.TrimSpace(req.Content) != "" || strings.TrimSpace(req.FileID) != "") {
		docs = []vectorFileIngestInput{{
			FileID:             req.FileID,
			Filename:           req.Filename,
			Content:            req.Content,
			Attributes:         req.Attributes,
			EmbeddingModel:     req.EmbeddingModel,
			MaxChunkSizeTokens: req.MaxChunkSizeTokens,
			ChunkOverlapTokens: req.ChunkOverlapTokens,
		}}
	}
	if len(docs) == 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_documents", "documents or content is required")
		return
	}

	caller := extractTenant(h.tenantExtractor, r)
	var vs *store.VectorStoreRecord
	if vsID := strings.TrimSpace(req.VectorStoreID); vsID != "" {
		var status int
		var err error
		vs, status, err = h.getOwnedVectorStore(r.Context(), vsID, caller)
		if err != nil {
			writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
			return
		}
	} else {
		name := strings.TrimSpace(req.VectorStoreName)
		if name == "" {
			name = "rag-store"
		}
		embedModel := strings.TrimSpace(req.EmbeddingModel)
		if embedModel == "" {
			embedModel = h.defaultEmbeddingModel
		}
		vs = &store.VectorStoreRecord{
			Name:           name,
			TenantID:       caller.TenantID,
			OrgID:          caller.OrgID,
			TeamID:         caller.TeamID,
			EmbeddingModel: embedModel,
			Status:         "completed",
			Metadata:       req.Metadata,
		}
		if err := h.store.CreateVectorStore(r.Context(), vs); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to create vector store for RAG ingest")
			return
		}
	}

	ingested := make([]vectorStoreFileResponse, 0, len(docs))
	totalChunks := 0
	for _, doc := range docs {
		if doc.MaxChunkSizeTokens == 0 && req.MaxChunkSizeTokens > 0 {
			doc.MaxChunkSizeTokens = req.MaxChunkSizeTokens
		}
		if doc.ChunkOverlapTokens == 0 && req.ChunkOverlapTokens > 0 {
			doc.ChunkOverlapTokens = req.ChunkOverlapTokens
		}
		if doc.EmbeddingModel == "" && req.EmbeddingModel != "" {
			doc.EmbeddingModel = req.EmbeddingModel
		}
		fileRec, err := h.ingestFile(r.Context(), vs, caller, doc)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "ingest_failed", err.Error())
			return
		}
		ingested = append(ingested, toVectorStoreFileResponse(fileRec))
		totalChunks += fileRec.ChunkCount
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"vector_store_id": vs.ID,
		"files_ingested":  len(ingested),
		"chunks_ingested": totalChunks,
		"files":           ingested,
	})
}

func (h *VectorRAGHandler) handleRAGQuery(w http.ResponseWriter, r *http.Request) {
	if h.chat == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "server_error", "chat_not_configured", "Chat completion handler is not configured for RAG queries")
		return
	}

	var req struct {
		VectorStoreID  string          `json:"vector_store_id"`
		VectorStoreIDs []string        `json:"vector_store_ids"`
		Query          string          `json:"query"`
		Model          string          `json:"model"`
		SystemPrompt   string          `json:"system_prompt"`
		TopK           int             `json:"top_k"`
		MaxNumResults  int             `json:"max_num_results"`
		ScoreThreshold float64         `json:"score_threshold"`
		Filters        json.RawMessage `json:"filters"`
		Temperature    *float32        `json:"temperature,omitempty"`
		MaxTokens      *int32          `json:"max_tokens,omitempty"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}

	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_query", "query is required")
		return
	}

	ids := make([]string, 0, 1+len(req.VectorStoreIDs))
	if id := strings.TrimSpace(req.VectorStoreID); id != "" {
		ids = append(ids, id)
	}
	for _, id := range req.VectorStoreIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			ids = append(ids, trimmed)
		}
	}
	if len(ids) == 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_vector_store", "vector_store_id or vector_store_ids is required")
		return
	}

	caller := extractTenant(h.tenantExtractor, r)
	stores := make([]*store.VectorStoreRecord, 0, len(ids))
	for _, id := range ids {
		vs, status, err := h.getOwnedVectorStore(r.Context(), id, caller)
		if err != nil {
			writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
			return
		}
		stores = append(stores, vs)
	}

	topK := req.TopK
	if topK <= 0 {
		topK = req.MaxNumResults
	}
	if topK <= 0 {
		topK = defaultRAGTopK
	}
	if topK > maxVectorSearchResults {
		topK = maxVectorSearchResults
	}

	hits, err := h.searchStores(r.Context(), stores, query, topK, req.ScoreThreshold, req.Filters, caller)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "search_failed", err.Error())
		return
	}

	var contextBuilder strings.Builder
	citations := make([]map[string]any, 0, len(hits))
	for i, hit := range hits {
		idx := i + 1
		sourceLabel := hit.Filename
		if sourceLabel == "" {
			sourceLabel = hit.FileID
		}
		fmt.Fprintf(&contextBuilder, "[%d] (source: %s)\n%s\n\n", idx, sourceLabel, hit.Content)
		citations = append(citations, map[string]any{
			"index":           idx,
			"vector_store_id": hit.VectorStoreID,
			"file_id":         hit.FileID,
			"filename":        hit.Filename,
			"chunk_id":        hit.ChunkID,
			"score":           hit.Score,
			"content":         hit.Content,
			"attributes":      hit.Attributes,
		})
	}

	systemPrompt := strings.TrimSpace(req.SystemPrompt)
	if systemPrompt == "" {
		systemPrompt = "Answer the user's question using ONLY the provided context passages. Cite supporting passages inline using [1], [2], etc. If the context does not contain the answer, state that clearly."
	}

	userPrompt := fmt.Sprintf("Context:\n%sQuestion: %s", contextBuilder.String(), query)
	if len(hits) == 0 {
		userPrompt = fmt.Sprintf("No matching context passages were retrieved.\n\nQuestion: %s", query)
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = h.defaultChatModel
	}

	chatReq := &openai.ChatCompletionRequest{
		Model:       model,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Messages: []openai.Message{
			newTextMessage("system", systemPrompt),
			newTextMessage("user", userPrompt),
		},
	}

	chatResp, err := h.chat(r.Context(), chatReq)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "server_error", "chat_failed", fmt.Sprintf("RAG completion failed: %v", err))
		return
	}

	answer := extractChatMessageText(chatResp)
	usedModel := chatResp.Model
	if usedModel == "" {
		usedModel = model
	}

	costUSD := cost.RoundUSD(cost.CalculateChatCost(usedModel, chatResp.Usage))
	emitSpend(r.Context(), h.spendHook, SpendEvent{
		Provider:     "rag",
		Model:        usedModel,
		Operation:    "rag_query",
		InputTokens:  int(chatResp.Usage.PromptTokens),
		OutputTokens: int(chatResp.Usage.CompletionTokens),
		CostUSD:      costUSD,
		Tenant:       caller,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"answer":    answer,
		"model":     usedModel,
		"query":     query,
		"citations": citations,
		"sources":   citations,
		"usage":     chatResp.Usage,
	})
}

// --- Text chunking, embeddings, cosine similarity, and metadata filters ---

func splitTextIntoChunks(text string, maxChunkTokens, overlapTokens int) []string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if maxChunkTokens <= 0 {
		maxChunkTokens = defaultVectorChunkSizeTokens
	}
	if overlapTokens < 0 {
		overlapTokens = 0
	}
	if overlapTokens >= maxChunkTokens {
		overlapTokens = maxChunkTokens / 2
	}

	words := strings.Fields(trimmed)
	if len(words) <= maxChunkTokens {
		return []string{strings.Join(words, " ")}
	}

	step := maxChunkTokens - overlapTokens
	if step < 1 {
		step = 1
	}

	var chunks []string
	for start := 0; start < len(words); start += step {
		end := start + maxChunkTokens
		if end > len(words) {
			end = len(words)
		}
		chunks = append(chunks, strings.Join(words[start:end], " "))
		if end == len(words) {
			break
		}
	}
	return chunks
}

func estimateTextTokens(text string) int {
	n := len(strings.Fields(text))
	if n == 0 && len(text) > 0 {
		return 1
	}
	// Approximate 1.3 tokens per whitespace word.
	return max(1, (n*4+2)/3)
}

func deterministicHashEmbedding(text string, dims int) []float64 {
	if dims <= 0 {
		dims = defaultFallbackEmbedDims
	}
	vec := make([]float64, dims)
	tokens := tokenizeForHash(text)
	if len(tokens) == 0 {
		return vec
	}

	addFeature := func(feat string, weight float64) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(feat))
		sum := h.Sum64()
		// #nosec G115 -- dims is bounded positive int and modulo result is strictly in [0, dims-1]
		idx := int(sum % uint64(dims))
		sign := 1.0
		if (sum>>63)&1 == 1 {
			sign = -1.0
		}
		vec[idx] += sign * weight
	}

	for _, tok := range tokens {
		addFeature("w:"+tok, 2.0)
		// Add character trigrams for partial/morphological matching.
		runes := []rune(tok)
		if len(runes) >= 3 {
			for i := 0; i <= len(runes)-3; i++ {
				addFeature("g:"+string(runes[i:i+3]), 0.5)
			}
		}
	}

	var normSq float64
	for _, v := range vec {
		normSq += v * v
	}
	if normSq > 0 {
		inv := 1.0 / math.Sqrt(normSq)
		for i := range vec {
			vec[i] *= inv
		}
	}
	return vec
}

func tokenizeForHash(text string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func cosineSimilarity(a, b []float64) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

type attributeFilterFunc func(attrs map[string]string) bool

func compileAttributeFilter(raw json.RawMessage) (attributeFilterFunc, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return nil, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("invalid filters JSON: %w", err)
	}
	if len(obj) == 0 {
		return nil, nil
	}

	// OpenAI structured filter object: {"type": "eq"|"ne"|"in"|"and"|"or", ...}
	if rawType, hasType := obj["type"]; hasType {
		var filterType string
		if err := json.Unmarshal(rawType, &filterType); err == nil {
			switch strings.ToLower(strings.TrimSpace(filterType)) {
			case "eq", "ne":
				var comp struct {
					Type  string `json:"type"`
					Key   string `json:"key"`
					Value any    `json:"value"`
				}
				if err := json.Unmarshal(raw, &comp); err != nil {
					return nil, fmt.Errorf("invalid comparison filter: %w", err)
				}
				want := fmt.Sprint(comp.Value)
				isEq := strings.EqualFold(comp.Type, "eq")
				return func(attrs map[string]string) bool {
					got, ok := attrs[comp.Key]
					if isEq {
						return ok && got == want
					}
					return !ok || got != want
				}, nil
			case "in":
				var comp struct {
					Key   string `json:"key"`
					Value []any  `json:"value"`
				}
				if err := json.Unmarshal(raw, &comp); err != nil {
					return nil, fmt.Errorf("invalid 'in' filter: %w", err)
				}
				allowed := make(map[string]struct{}, len(comp.Value))
				for _, v := range comp.Value {
					allowed[fmt.Sprint(v)] = struct{}{}
				}
				return func(attrs map[string]string) bool {
					got, ok := attrs[comp.Key]
					if !ok {
						return false
					}
					_, match := allowed[got]
					return match
				}, nil
			case "and", "or":
				var compound struct {
					Type    string            `json:"type"`
					Filters []json.RawMessage `json:"filters"`
				}
				if err := json.Unmarshal(raw, &compound); err != nil {
					return nil, fmt.Errorf("invalid compound filter: %w", err)
				}
				subs := make([]attributeFilterFunc, 0, len(compound.Filters))
				for _, subRaw := range compound.Filters {
					fn, err := compileAttributeFilter(subRaw)
					if err != nil {
						return nil, err
					}
					if fn != nil {
						subs = append(subs, fn)
					}
				}
				isAnd := strings.EqualFold(compound.Type, "and")
				return func(attrs map[string]string) bool {
					if len(subs) == 0 {
						return true
					}
					for _, fn := range subs {
						ok := fn(attrs)
						if isAnd && !ok {
							return false
						}
						if !isAnd && ok {
							return true
						}
					}
					return isAnd
				}, nil
			}
		}
	}

	// Simple flat equality map: {"key": "value", ...}
	flat := make(map[string]string, len(obj))
	for k, v := range obj {
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			flat[k] = s
			continue
		}
		var anyVal any
		if err := json.Unmarshal(v, &anyVal); err != nil {
			return nil, fmt.Errorf("invalid filter value for %q: %w", k, err)
		}
		flat[k] = fmt.Sprint(anyVal)
	}
	return func(attrs map[string]string) bool {
		for k, want := range flat {
			if attrs == nil || attrs[k] != want {
				return false
			}
		}
		return true
	}, nil
}
