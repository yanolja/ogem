package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
)

type persistedOwnerRecord struct {
	Admin   bool   `json:"admin,omitempty"`
	OwnerID string `json:"owner_id,omitempty"`
}

// jobOwnerStore tracks tenant ownership of fine-tuning jobs and batches using the closed
// files.Scope capability, with optional atomic JSON persistence so tenant isolation survives restarts.
type jobOwnerStore struct {
	mu        sync.RWMutex
	persistMu sync.Mutex
	owners    map[string]files.Scope
	records   map[string]persistedOwnerRecord
	dir       string
	fileName  string
	fullPath  string
}

func newJobOwnerStore(persistPath string) *jobOwnerStore {
	store := &jobOwnerStore{
		owners:  make(map[string]files.Scope),
		records: make(map[string]persistedOwnerRecord),
	}
	cleaned := strings.TrimSpace(persistPath)
	if cleaned != "" {
		cleanPath := filepath.Clean(cleaned)
		dir := filepath.Dir(cleanPath)
		name := filepath.Base(cleanPath)
		if name != "" && name != "." && name != string(filepath.Separator) {
			store.dir = dir
			store.fileName = name
			store.fullPath = cleanPath
			store.loadFromDisk()
		}
	}
	return store
}

func (s *jobOwnerStore) loadFromDisk() {
	if s.dir == "" || s.fileName == "" {
		return
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(s.fileName)
	if err != nil {
		return
	}

	var loaded map[string]persistedOwnerRecord
	if err := json.Unmarshal(data, &loaded); err != nil {
		return
	}

	for id, rec := range loaded {
		if id == "" {
			continue
		}
		if rec.Admin {
			s.owners[id] = files.AdminScope()
			s.records[id] = rec
		} else if rec.OwnerID != "" {
			s.owners[id] = files.OwnerScope(rec.OwnerID)
			s.records[id] = rec
		}
	}
}

func (s *jobOwnerStore) saveToDisk(snapshot map[string]persistedOwnerRecord) {
	if s.fullPath == "" || s.dir == "" {
		return
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}

	tmpFile, err := os.CreateTemp(s.dir, ".ogem-owners-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return
	}
	if err := tmpFile.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpPath, s.fullPath); err != nil {
		return
	}
	cleanupTmp = false
}

// Record binds resourceID to scope in memory (and persists AdminScope when backed by disk).
func (s *jobOwnerStore) Record(resourceID string, scope files.Scope) {
	s.RecordWithOwner(resourceID, scope, "")
}

// RecordWithOwner binds resourceID to scope and atomically persists ownership when configured.
func (s *jobOwnerStore) RecordWithOwner(resourceID string, scope files.Scope, ownerKeyID string) {
	if resourceID == "" || scope == (files.Scope{}) {
		return
	}

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	s.owners[resourceID] = scope
	if scope == files.AdminScope() {
		s.records[resourceID] = persistedOwnerRecord{Admin: true}
	} else if ownerKeyID != "" {
		s.records[resourceID] = persistedOwnerRecord{OwnerID: ownerKeyID}
	}
	var snapshot map[string]persistedOwnerRecord
	if s.fullPath != "" {
		snapshot = make(map[string]persistedOwnerRecord, len(s.records))
		for k, v := range s.records {
			snapshot[k] = v
		}
	}
	s.mu.Unlock()

	if snapshot != nil {
		s.saveToDisk(snapshot)
	}
}

// CanAccess reports whether scope is authorized to access resourceID (strict 2-state output).
func (s *jobOwnerStore) CanAccess(resourceID string, scope files.Scope) bool {
	if scope == (files.Scope{}) {
		return false
	}
	if scope == files.AdminScope() {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	owner, ok := s.owners[resourceID]
	return ok && owner == scope
}

// FilterJobs returns only the fine-tuning jobs accessible under scope.
func (s *jobOwnerStore) FilterJobs(jobs []openai.FineTuningJob, scope files.Scope) []openai.FineTuningJob {
	if scope == (files.Scope{}) {
		return []openai.FineTuningJob{}
	}
	if scope == files.AdminScope() {
		return jobs
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	filtered := make([]openai.FineTuningJob, 0)
	for _, job := range jobs {
		if owner, ok := s.owners[job.ID]; ok && owner == scope {
			filtered = append(filtered, job)
		}
	}
	return filtered
}

// FilterBatches returns only the batch jobs accessible under scope.
func (s *jobOwnerStore) FilterBatches(batches []openai.BatchObject, scope files.Scope) []openai.BatchObject {
	if scope == (files.Scope{}) {
		return []openai.BatchObject{}
	}
	if scope == files.AdminScope() {
		return batches
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	filtered := make([]openai.BatchObject, 0)
	for _, b := range batches {
		if owner, ok := s.owners[b.ID]; ok && owner == scope {
			filtered = append(filtered, b)
		}
	}
	return filtered
}

func (s *ModelProxy) ownerStorePath(filename string) string {
	s.mutex.RLock()
	cfg := s.config
	s.mutex.RUnlock()
	if cfg == nil {
		return ""
	}
	if dir := strings.TrimSpace(cfg.FileStorageDir); dir != "" {
		return filepath.Join(filepath.Clean(dir), filename)
	}
	if keyPath := strings.TrimSpace(cfg.KeyStorePath); keyPath != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(keyPath)), filename)
	}
	return ""
}

func (s *ModelProxy) getJobOwners() *jobOwnerStore {
	s.jobOwnersOnce.Do(func() {
		if s.jobOwners == nil {
			s.jobOwners = newJobOwnerStore(s.ownerStorePath("fine_tuning_owners.json"))
		}
	})
	return s.jobOwners
}

func (s *ModelProxy) getBatchOwners() *jobOwnerStore {
	s.batchOwnersOnce.Do(func() {
		if s.batchOwners == nil {
			s.batchOwners = newJobOwnerStore(s.ownerStorePath("batch_owners.json"))
		}
	})
	return s.batchOwners
}

type persistedFileMappings struct {
	LocalToUpstream map[string]string `json:"local_to_upstream,omitempty"`
	UpstreamToLocal map[string]string `json:"upstream_to_local,omitempty"`
}

// upstreamFileMappingStore maintains durable tenant-isolated mappings between
// caller-scoped local file IDs and provider-assigned upstream file IDs.
type upstreamFileMappingStore struct {
	mu              sync.RWMutex
	persistMu       sync.Mutex
	localToUpstream map[string]string
	upstreamToLocal map[string]string
	dir             string
	fileName        string
	fullPath        string
}

func newUpstreamFileMappingStore(persistPath string) *upstreamFileMappingStore {
	store := &upstreamFileMappingStore{
		localToUpstream: make(map[string]string),
		upstreamToLocal: make(map[string]string),
	}
	cleaned := strings.TrimSpace(persistPath)
	if cleaned != "" {
		cleanPath := filepath.Clean(cleaned)
		dir := filepath.Dir(cleanPath)
		name := filepath.Base(cleanPath)
		if name != "" && name != "." && name != string(filepath.Separator) {
			store.dir = dir
			store.fileName = name
			store.fullPath = cleanPath
			store.loadFromDisk()
		}
	}
	return store
}

func (s *upstreamFileMappingStore) loadFromDisk() {
	if s.dir == "" || s.fileName == "" {
		return
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(s.fileName)
	if err != nil {
		return
	}
	var loaded persistedFileMappings
	if err := json.Unmarshal(data, &loaded); err != nil {
		return
	}
	for k, v := range loaded.LocalToUpstream {
		if k != "" && v != "" {
			s.localToUpstream[k] = v
		}
	}
	for k, v := range loaded.UpstreamToLocal {
		if k != "" && v != "" {
			s.upstreamToLocal[k] = v
		}
	}
}

func (s *upstreamFileMappingStore) saveToDisk(snapshot persistedFileMappings) {
	if s.fullPath == "" || s.dir == "" {
		return
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	tmpFile, err := os.CreateTemp(s.dir, ".ogem-filemap-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return
	}
	if err := tmpFile.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpPath, s.fullPath); err != nil {
		return
	}
	cleanupTmp = false
}

func localMappingKey(providerName, region, localID string) string {
	return providerName + "|" + region + "|" + localID
}

func upstreamMappingKey(ownerKey, providerName, region, upstreamID string) string {
	return ownerKey + "|" + providerName + "|" + region + "|" + upstreamID
}

func fileOwnerMappingKey(scope files.Scope, ownerID string) string {
	if scope == files.AdminScope() {
		return "admin"
	}
	return "owner:" + ownerID
}

func (s *upstreamFileMappingStore) LookupUpstream(providerName, region, localID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.localToUpstream[localMappingKey(providerName, region, localID)]
	return v, ok && v != ""
}

func (s *upstreamFileMappingStore) LookupLocal(ownerKey, providerName, region, upstreamID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.upstreamToLocal[upstreamMappingKey(ownerKey, providerName, region, upstreamID)]
	return v, ok && v != ""
}

func (s *upstreamFileMappingStore) Record(ownerKey, providerName, region, localID, upstreamID string) {
	if localID == "" || upstreamID == "" {
		return
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	s.localToUpstream[localMappingKey(providerName, region, localID)] = upstreamID
	if ownerKey != "" {
		s.upstreamToLocal[upstreamMappingKey(ownerKey, providerName, region, upstreamID)] = localID
	}
	var snapshot *persistedFileMappings
	if s.fullPath != "" {
		l2u := make(map[string]string, len(s.localToUpstream))
		for k, v := range s.localToUpstream {
			l2u[k] = v
		}
		u2l := make(map[string]string, len(s.upstreamToLocal))
		for k, v := range s.upstreamToLocal {
			u2l[k] = v
		}
		snapshot = &persistedFileMappings{
			LocalToUpstream: l2u,
			UpstreamToLocal: u2l,
		}
	}
	s.mu.Unlock()

	if snapshot != nil {
		s.saveToDisk(*snapshot)
	}
}

func (s *ModelProxy) getUpstreamFileMappings() *upstreamFileMappingStore {
	s.upstreamFilesOnce.Do(func() {
		if s.upstreamFiles == nil {
			s.upstreamFiles = newUpstreamFileMappingStore(s.ownerStorePath("upstream_file_mappings.json"))
		}
	})
	return s.upstreamFiles
}

// stageLocalFileToUpstream verifies caller ownership of localFileID, uploads its bytes
// to ep when ep implements provider.FileStagingEndpoint (reusing any cached mapping),
// and returns the upstream file ID to send to the provider.
func (s *ModelProxy) stageLocalFileToUpstream(
	ctx context.Context,
	scope files.Scope,
	ownerID string,
	ep provider.AiEndpoint,
	localFileID string,
	purpose string,
) (string, error) {
	if s.fileManager == nil || ep == nil {
		return localFileID, nil
	}
	stager, ok := unwrapEndpoint(ep).(provider.FileStagingEndpoint)
	if !ok {
		return localFileID, nil
	}

	meta, err := s.retrieveFile(ctx, localFileID)
	if err != nil {
		return "", err
	}

	ownerKey := fileOwnerMappingKey(scope, ownerID)
	mappings := s.getUpstreamFileMappings()
	if existing, found := mappings.LookupUpstream(ep.Provider(), ep.Region(), localFileID); found {
		mappings.Record(ownerKey, ep.Provider(), ep.Region(), localFileID, existing)
		return existing, nil
	}

	content, err := s.getFileContent(ctx, localFileID)
	if err != nil {
		return "", err
	}

	filename := meta.Filename
	if strings.TrimSpace(filename) == "" {
		filename = localFileID + ".jsonl"
	}
	upstreamID, err := stager.UploadUpstreamFile(ctx, filename, purpose, content)
	if err != nil {
		return "", fmt.Errorf("failed to stage local file to upstream: %w", err)
	}

	mappings.Record(ownerKey, ep.Provider(), ep.Region(), localFileID, upstreamID)
	return upstreamID, nil
}

// stageUpstreamFileToLocal maps an upstream file ID into the caller's tenant-scoped
// local file namespace (downloading and storing result files on demand). When ep
// supports FileStagingEndpoint, raw upstream IDs are NEVER leaked unmapped.
func (s *ModelProxy) stageUpstreamFileToLocal(
	ctx context.Context,
	scope files.Scope,
	ownerID string,
	ep provider.AiEndpoint,
	upstreamFileID string,
	purpose string,
	fallbackFilename string,
) (string, bool) {
	trimmed := strings.TrimSpace(upstreamFileID)
	if trimmed == "" {
		return "", false
	}
	if ep == nil {
		return trimmed, true
	}

	ownerKey := fileOwnerMappingKey(scope, ownerID)
	mappings := s.getUpstreamFileMappings()
	if localID, ok := mappings.LookupLocal(ownerKey, ep.Provider(), ep.Region(), trimmed); ok {
		return localID, true
	}

	stager, hasStager := unwrapEndpoint(ep).(provider.FileStagingEndpoint)
	if !hasStager {
		return trimmed, true
	}
	if s.fileManager == nil {
		return "", false
	}

	content, err := stager.DownloadUpstreamFileContent(ctx, trimmed)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Failed to stage upstream result file locally",
				"provider", ep.Provider(),
				"region", ep.Region(),
				"error", err,
			)
		}
		return "", false
	}

	uploaded, err := s.fileManager.Upload(ctx, scope, fallbackFilename, bytes.NewReader(content), purpose)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Failed to store staged upstream file locally", "error", err)
		}
		return "", false
	}
	mappings.Record(ownerKey, ep.Provider(), ep.Region(), uploaded.ID, trimmed)
	return uploaded.ID, true
}

func (s *ModelProxy) rewriteBatchObjectFiles(
	ctx context.Context,
	scope files.Scope,
	ownerID string,
	ep provider.AiEndpoint,
	batch *openai.BatchObject,
) *openai.BatchObject {
	if batch == nil {
		return nil
	}
	cp := *batch
	ownerKey := fileOwnerMappingKey(scope, ownerID)
	mappings := s.getUpstreamFileMappings()
	_, hasStager := unwrapEndpoint(ep).(provider.FileStagingEndpoint)

	if cp.InputFileID != "" && ep != nil {
		if localID, ok := mappings.LookupLocal(ownerKey, ep.Provider(), ep.Region(), cp.InputFileID); ok {
			cp.InputFileID = localID
		}
	}
	if cp.OutputFileID != nil && strings.TrimSpace(*cp.OutputFileID) != "" {
		if localID, ok := s.stageUpstreamFileToLocal(ctx, scope, ownerID, ep, *cp.OutputFileID, "batch", "batch-output.jsonl"); ok {
			v := localID
			cp.OutputFileID = &v
		} else if hasStager {
			cp.OutputFileID = nil
		}
	}
	if cp.ErrorFileID != nil && strings.TrimSpace(*cp.ErrorFileID) != "" {
		if localID, ok := s.stageUpstreamFileToLocal(ctx, scope, ownerID, ep, *cp.ErrorFileID, "batch", "batch-error.jsonl"); ok {
			v := localID
			cp.ErrorFileID = &v
		} else if hasStager {
			cp.ErrorFileID = nil
		}
	}
	return &cp
}

func (s *ModelProxy) rewriteFineTuningJobFiles(
	ctx context.Context,
	scope files.Scope,
	ownerID string,
	ep provider.AiEndpoint,
	job *openai.FineTuningJob,
) *openai.FineTuningJob {
	if job == nil {
		return nil
	}
	cp := *job
	ownerKey := fileOwnerMappingKey(scope, ownerID)
	mappings := s.getUpstreamFileMappings()

	if cp.TrainingFile != "" && ep != nil {
		if localID, ok := mappings.LookupLocal(ownerKey, ep.Provider(), ep.Region(), cp.TrainingFile); ok {
			cp.TrainingFile = localID
		}
	}
	if cp.ValidationFile != nil && strings.TrimSpace(*cp.ValidationFile) != "" && ep != nil {
		if localID, ok := mappings.LookupLocal(ownerKey, ep.Provider(), ep.Region(), *cp.ValidationFile); ok {
			v := localID
			cp.ValidationFile = &v
		}
	}
	if len(cp.ResultFiles) > 0 {
		mapped := make([]string, 0, len(cp.ResultFiles))
		for i, rawID := range cp.ResultFiles {
			if localID, ok := s.stageUpstreamFileToLocal(ctx, scope, ownerID, ep, rawID, "fine-tune", fmt.Sprintf("fine-tune-result-%d.csv", i)); ok {
				mapped = append(mapped, localID)
			}
		}
		cp.ResultFiles = mapped
	}
	return &cp
}

// File management methods translate verified auth.Identity into a closed files.Scope.

func (s *ModelProxy) fileScopeAndOwner(ctx context.Context) (files.Scope, string) {
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleMaster:
		return files.AdminScope(), ""
	case auth.RoleVirtualKey:
		return files.OwnerScope(id.KeyID()), id.KeyID()
	default:
		s.mutex.RLock()
		cfg := s.config
		s.mutex.RUnlock()
		// Fail closed whenever authentication is enabled.
		if cfg != nil && (cfg.EnableVirtualKeys || cfg.OgemApiKey != "") {
			return files.Scope{}, ""
		}
		return files.AdminScope(), ""
	}
}

func (s *ModelProxy) fileScope(ctx context.Context) files.Scope {
	scope, _ := s.fileScopeAndOwner(ctx)
	return scope
}

func (s *ModelProxy) uploadFile(ctx context.Context, filename string, content io.Reader, purpose string) (*openai.File, error) {
	return s.fileManager.Upload(ctx, s.fileScope(ctx), filename, content, purpose)
}

func (s *ModelProxy) listFiles(ctx context.Context) (*openai.FileList, error) {
	return s.fileManager.List(ctx, s.fileScope(ctx))
}

func (s *ModelProxy) retrieveFile(ctx context.Context, fileID string) (*openai.File, error) {
	return s.fileManager.Retrieve(ctx, s.fileScope(ctx), fileID)
}

func (s *ModelProxy) deleteFile(ctx context.Context, fileID string) (*openai.FileDeleteResponse, error) {
	return s.fileManager.Delete(ctx, s.fileScope(ctx), fileID)
}

func (s *ModelProxy) getFileContent(ctx context.Context, fileID string) ([]byte, error) {
	return s.fileManager.GetContent(ctx, s.fileScope(ctx), fileID)
}

// HandleFilesUpload handles file upload requests
func (s *ModelProxy) HandleFilesUpload(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request body")
		return
	}
	defer func() { _ = httpRequest.Body.Close() }()

	if err := parseBoundedMultipartForm(httpResponse, httpRequest, maxInferenceBodyBytes); err != nil {
		s.logger.Warnw("Failed to parse multipart form", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if httpRequest.MultipartForm != nil {
		defer func() { _ = httpRequest.MultipartForm.RemoveAll() }()
	}

	// Get file from form
	file, header, err := httpRequest.FormFile("file")
	if err != nil {
		s.logger.Warnw("Failed to get file from form", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_file", "File is required")
		return
	}
	defer func() { _ = file.Close() }()

	// Get purpose from form
	purpose := httpRequest.FormValue("purpose")
	if purpose == "" {
		purpose = "fine-tune" // Default purpose
	}

	// Upload file
	fileMetadata, err := s.uploadFile(httpRequest.Context(), header.Filename, file, purpose)
	if err != nil {
		s.logger.Warnw("Failed to upload file", "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, fileMetadata); err != nil {
		s.logger.Errorw("Failed to encode file upload response", "error", err)
	}
}

// HandleFilesList handles file listing requests with OpenAI query filtering & pagination
// (?purpose=, ?limit=, ?order=, ?after=).
func (s *ModelProxy) HandleFilesList(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	q := httpRequest.URL.Query()
	opts := files.ListOptions{
		Purpose: strings.TrimSpace(q.Get("purpose")),
		After:   strings.TrimSpace(q.Get("after")),
		Order:   strings.TrimSpace(q.Get("order")),
	}
	if opts.Order != "" && !strings.EqualFold(opts.Order, "asc") && !strings.EqualFold(opts.Order, "desc") {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_order", "Parameter 'order' must be 'asc' or 'desc'")
		return
	}
	if limitParam := strings.TrimSpace(q.Get("limit")); limitParam != "" {
		parsed, err := strconv.Atoi(limitParam)
		if err != nil || parsed <= 0 {
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_limit", "Parameter 'limit' must be a positive integer")
			return
		}
		opts.Limit = parsed
	}

	fileList, err := s.fileManager.ListWithOptions(httpRequest.Context(), s.fileScope(httpRequest.Context()), opts)
	if err != nil {
		s.logger.Warnw("Failed to list files", "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, fileList); err != nil {
		s.logger.Errorw("Failed to encode file list response", "error", err)
	}
}

func extractExactFileID(path, expectedAction string) (fileID string, status int, code string, msg string) {
	rest := strings.TrimPrefix(path, "/v1/files/")
	if expectedAction == "" {
		if rest == "" {
			return "", http.StatusBadRequest, "missing_file_id", "File ID required"
		}
		if strings.Contains(rest, "/") {
			return "", http.StatusNotFound, "not_found", "Not found"
		}
		return rest, 0, "", ""
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != expectedAction {
		return "", http.StatusNotFound, "not_found", "Not found"
	}
	if parts[0] == "" {
		return "", http.StatusBadRequest, "missing_file_id", "File ID required"
	}
	return parts[0], 0, "", ""
}

// HandleFilesRetrieve handles file metadata retrieval
func (s *ModelProxy) HandleFilesRetrieve(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	fileID, status, code, msg := extractExactFileID(httpRequest.URL.Path, "")
	if status != 0 {
		errType := "invalid_request_error"
		if status == http.StatusNotFound {
			errType = "not_found_error"
		}
		protocol.WriteOpenAIError(httpResponse, status, errType, code, msg)
		return
	}

	file, err := s.retrieveFile(httpRequest.Context(), fileID)
	if err != nil {
		s.logger.Warnw("Failed to retrieve file", "file_id", fileID, "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, file); err != nil {
		s.logger.Errorw("Failed to encode file retrieve response", "error", err)
	}
}

// HandleFilesDelete handles file deletion
func (s *ModelProxy) HandleFilesDelete(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	fileID, status, code, msg := extractExactFileID(httpRequest.URL.Path, "")
	if status != 0 {
		errType := "invalid_request_error"
		if status == http.StatusNotFound {
			errType = "not_found_error"
		}
		protocol.WriteOpenAIError(httpResponse, status, errType, code, msg)
		return
	}

	deleteResp, err := s.deleteFile(httpRequest.Context(), fileID)
	if err != nil {
		s.logger.Warnw("Failed to delete file", "file_id", fileID, "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, deleteResp); err != nil {
		s.logger.Errorw("Failed to encode file delete response", "error", err)
	}
}

// HandleFilesContent handles file content retrieval
func (s *ModelProxy) HandleFilesContent(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	fileID, status, code, msg := extractExactFileID(httpRequest.URL.Path, "content")
	if status != 0 {
		errType := "invalid_request_error"
		if status == http.StatusNotFound {
			errType = "not_found_error"
		}
		protocol.WriteOpenAIError(httpResponse, status, errType, code, msg)
		return
	}

	content, err := s.getFileContent(httpRequest.Context(), fileID)
	if err != nil {
		s.logger.Warnw("Failed to get file content", "file_id", fileID, "error", err)
		handleError(httpResponse, err)
		return
	}

	httpResponse.Header().Set("Content-Type", "application/octet-stream")
	httpResponse.Header().Set("X-Content-Type-Options", "nosniff")
	httpResponse.Header().Set("Content-Disposition", "attachment")
	// #nosec G705 -- binary attachment download with application/octet-stream and nosniff
	if _, err := httpResponse.Write(content); err != nil {
		s.logger.Warnw("Failed to write file content", "file_id", fileID, "error", err)
	}
}

// HandleFineTuningJobCreate handles creating a new fine-tuning job
func (s *ModelProxy) HandleFineTuningJobCreate(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxEstimateBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read fine-tuning job request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	var request openai.FineTuningJobRequest
	if err := json.Unmarshal(bodyBytes, &request); err != nil {
		s.logger.Warnw("Failed to decode fine-tuning job request", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request format")
		return
	}

	// Validate training file exists within caller's scope
	if _, err := s.retrieveFile(httpRequest.Context(), request.TrainingFile); err != nil {
		s.logger.Warnw("Training file not found", "file_id", request.TrainingFile, "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "file_not_found", "Training file not found")
		return
	}

	// Validate optional validation file exists within caller's scope
	if request.ValidationFile != nil && *request.ValidationFile != "" {
		if _, err := s.retrieveFile(httpRequest.Context(), *request.ValidationFile); err != nil {
			s.logger.Warnw("Validation file not found", "file_id", *request.ValidationFile, "error", err)
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "file_not_found", "Validation file not found")
			return
		}
	}

	endpoint, err := s.selectFineTuningEndpoint(httpRequest.Context(), request.Model)
	if err != nil {
		s.logger.Warnw("Failed to select endpoint for fine-tuning", "model", request.Model, "error", err)
		handleError(httpResponse, err)
		return
	}

	upstreamReq := request
	stagedTrainID, err := s.stageLocalFileToUpstream(httpRequest.Context(), scope, ownerID, endpoint, request.TrainingFile, "fine-tune")
	if err != nil {
		s.logger.Warnw("Failed to stage training file to upstream", "error", err)
		handleError(httpResponse, err)
		return
	}
	upstreamReq.TrainingFile = stagedTrainID
	if request.ValidationFile != nil && *request.ValidationFile != "" {
		stagedValID, valErr := s.stageLocalFileToUpstream(httpRequest.Context(), scope, ownerID, endpoint, *request.ValidationFile, "fine-tune")
		if valErr != nil {
			s.logger.Warnw("Failed to stage validation file to upstream", "error", valErr)
			handleError(httpResponse, valErr)
			return
		}
		upstreamReq.ValidationFile = &stagedValID
	}

	job, err := endpoint.CreateFineTuningJob(httpRequest.Context(), &upstreamReq)
	if err != nil {
		s.logger.Warnw("Failed to create fine-tuning job", "error", err)
		handleError(httpResponse, err)
		return
	}

	if job != nil {
		s.getJobOwners().RecordWithOwner(job.ID, scope, ownerID)
		job = s.rewriteFineTuningJobFiles(httpRequest.Context(), scope, ownerID, endpoint, job)
	}

	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode fine-tuning job response", "error", err)
	}
}

func extractExactFineTuningJobID(path, expectedAction string) (jobID string, status int, code string, msg string) {
	rest := strings.TrimPrefix(path, "/v1/fine_tuning/jobs/")
	if expectedAction == "" {
		if rest == "" {
			return "", http.StatusBadRequest, "missing_job_id", "Job ID required"
		}
		if strings.Contains(rest, "/") {
			return "", http.StatusNotFound, "not_found", "Not found"
		}
		return rest, 0, "", ""
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != expectedAction {
		return "", http.StatusNotFound, "not_found", "Not found"
	}
	if parts[0] == "" {
		return "", http.StatusBadRequest, "missing_job_id", "Job ID required"
	}
	return parts[0], 0, "", ""
}

// HandleFineTuningJobGet retrieves a fine-tuning job by ID
func (s *ModelProxy) HandleFineTuningJobGet(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	jobID, status, code, msg := extractExactFineTuningJobID(httpRequest.URL.Path, "")
	if status != 0 {
		errType := "invalid_request_error"
		if status == http.StatusNotFound {
			errType = "not_found_error"
		}
		protocol.WriteOpenAIError(httpResponse, status, errType, code, msg)
		return
	}

	if !s.getJobOwners().CanAccess(jobID, scope) {
		handleError(httpResponse, files.ErrNotFound)
		return
	}

	job, ep, err := s.getFineTuningJob(httpRequest.Context(), jobID)
	if err != nil {
		s.logger.Warnw("Failed to get fine-tuning job", "job_id", jobID, "error", err)
		handleError(httpResponse, err)
		return
	}

	job = s.rewriteFineTuningJobFiles(httpRequest.Context(), scope, ownerID, ep, job)
	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode fine-tuning job response", "error", err)
	}
}

// HandleFineTuningJobList lists fine-tuning jobs
func (s *ModelProxy) HandleFineTuningJobList(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	query := httpRequest.URL.Query()
	var after *string
	var limit *int32

	if afterParam := query.Get("after"); afterParam != "" {
		after = &afterParam
	}

	if limitParam := query.Get("limit"); limitParam != "" {
		var limitInt int32
		if _, err := fmt.Sscanf(limitParam, "%d", &limitInt); err == nil {
			limit = &limitInt
		}
	}

	jobList, ep, err := s.listFineTuningJobs(httpRequest.Context(), after, limit)
	if err != nil {
		s.logger.Warnw("Failed to list fine-tuning jobs", "error", err)
		handleError(httpResponse, err)
		return
	}

	filteredList := *jobList
	filteredJobs := s.getJobOwners().FilterJobs(jobList.Data, scope)
	rewritten := make([]openai.FineTuningJob, len(filteredJobs))
	for i := range filteredJobs {
		if j := s.rewriteFineTuningJobFiles(httpRequest.Context(), scope, ownerID, ep, &filteredJobs[i]); j != nil {
			rewritten[i] = *j
		}
	}
	filteredList.Data = rewritten

	if err := writeJSON(httpResponse, &filteredList); err != nil {
		s.logger.Errorw("Failed to encode fine-tuning job list response", "error", err)
	}
}

// HandleFineTuningJobCancel cancels a fine-tuning job
func (s *ModelProxy) HandleFineTuningJobCancel(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	jobID, status, code, msg := extractExactFineTuningJobID(httpRequest.URL.Path, "cancel")
	if status != 0 {
		errType := "invalid_request_error"
		if status == http.StatusNotFound {
			errType = "not_found_error"
		}
		protocol.WriteOpenAIError(httpResponse, status, errType, code, msg)
		return
	}

	if !s.getJobOwners().CanAccess(jobID, scope) {
		handleError(httpResponse, files.ErrNotFound)
		return
	}

	job, ep, err := s.cancelFineTuningJob(httpRequest.Context(), jobID)
	if err != nil {
		s.logger.Warnw("Failed to cancel fine-tuning job", "job_id", jobID, "error", err)
		handleError(httpResponse, err)
		return
	}

	job = s.rewriteFineTuningJobFiles(httpRequest.Context(), scope, ownerID, ep, job)
	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode fine-tuning job cancel response", "error", err)
	}
}

type fineTuningExtHandle struct {
	ep  provider.AiEndpoint
	ext provider.FineTuningExtendedEndpoint
}

func (s *ModelProxy) selectFineTuningExtendedEndpoints() []fineTuningExtHandle {
	endpoints := s.snapshotEndpoints()
	out := make([]fineTuningExtHandle, 0, len(endpoints))
	for _, ep := range endpoints {
		if ext, ok := unwrapEndpoint(ep).(provider.FineTuningExtendedEndpoint); ok {
			out = append(out, fineTuningExtHandle{ep: ep, ext: ext})
		}
	}
	return out
}

func parseFineTuningPagination(r *http.Request) (*string, *int32) {
	query := r.URL.Query()
	var after *string
	var limit *int32
	if afterParam := strings.TrimSpace(query.Get("after")); afterParam != "" {
		after = &afterParam
	}
	if limitParam := strings.TrimSpace(query.Get("limit")); limitParam != "" {
		var limitInt int32
		if _, err := fmt.Sscanf(limitParam, "%d", &limitInt); err == nil && limitInt > 0 {
			limit = &limitInt
		}
	}
	return after, limit
}

func (s *ModelProxy) executeFineTuningExtendedOp(
	w http.ResponseWriter,
	r *http.Request,
	method string,
	action string,
	invoke func(h fineTuningExtHandle, jobID string, scope files.Scope, ownerID string) (any, error),
) {
	if r.Method != method {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	scope, ownerID := s.fileScopeAndOwner(r.Context())
	if scope == (files.Scope{}) {
		handleError(w, files.ErrAccessDenied)
		return
	}
	jobID, status, code, msg := extractExactFineTuningJobID(r.URL.Path, action)
	if status != 0 {
		errType := "invalid_request_error"
		if status == http.StatusNotFound {
			errType = "not_found_error"
		}
		protocol.WriteOpenAIError(w, status, errType, code, msg)
		return
	}
	if !s.getJobOwners().CanAccess(jobID, scope) {
		handleError(w, files.ErrNotFound)
		return
	}
	handles := s.selectFineTuningExtendedEndpoints()
	if len(handles) == 0 {
		handleError(w, UnavailableError{fmt.Errorf("no endpoint supports fine-tuning job %s", action)})
		return
	}
	var lastErr error
	for _, h := range handles {
		payload, err := invoke(h, jobID, scope, ownerID)
		if err == nil {
			if writeErr := writeJSON(w, payload); writeErr != nil {
				s.logger.Errorw("Failed to encode fine-tuning job response", "action", action, "error", writeErr)
			}
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			handleError(w, RequestTimeoutError{err})
			return
		}
		lastErr = err
	}
	handleError(w, mapUpstreamStatusError(lastErr, NotFoundError{fmt.Errorf("fine-tuning job %s failed: %s", action, jobID)}))
}

// HandleFineTuningJobEvents implements GET /v1/fine_tuning/jobs/{id}/events.
func (s *ModelProxy) HandleFineTuningJobEvents(w http.ResponseWriter, r *http.Request) {
	after, limit := parseFineTuningPagination(r)
	s.executeFineTuningExtendedOp(w, r, http.MethodGet, "events", func(h fineTuningExtHandle, jobID string, _ files.Scope, _ string) (any, error) {
		return h.ext.ListFineTuningJobEvents(r.Context(), jobID, after, limit)
	})
}

// HandleFineTuningJobCheckpoints implements GET /v1/fine_tuning/jobs/{id}/checkpoints.
func (s *ModelProxy) HandleFineTuningJobCheckpoints(w http.ResponseWriter, r *http.Request) {
	after, limit := parseFineTuningPagination(r)
	s.executeFineTuningExtendedOp(w, r, http.MethodGet, "checkpoints", func(h fineTuningExtHandle, jobID string, _ files.Scope, _ string) (any, error) {
		return h.ext.ListFineTuningJobCheckpoints(r.Context(), jobID, after, limit)
	})
}

// HandleFineTuningJobPause implements POST /v1/fine_tuning/jobs/{id}/pause.
func (s *ModelProxy) HandleFineTuningJobPause(w http.ResponseWriter, r *http.Request) {
	s.executeFineTuningExtendedOp(w, r, http.MethodPost, "pause", func(h fineTuningExtHandle, jobID string, scope files.Scope, ownerID string) (any, error) {
		job, err := h.ext.PauseFineTuningJob(r.Context(), jobID)
		if err != nil {
			return nil, err
		}
		return s.rewriteFineTuningJobFiles(r.Context(), scope, ownerID, h.ep, job), nil
	})
}

// HandleFineTuningJobResume implements POST /v1/fine_tuning/jobs/{id}/resume.
func (s *ModelProxy) HandleFineTuningJobResume(w http.ResponseWriter, r *http.Request) {
	s.executeFineTuningExtendedOp(w, r, http.MethodPost, "resume", func(h fineTuningExtHandle, jobID string, scope files.Scope, ownerID string) (any, error) {
		job, err := h.ext.ResumeFineTuningJob(r.Context(), jobID)
		if err != nil {
			return nil, err
		}
		return s.rewriteFineTuningJobFiles(r.Context(), scope, ownerID, h.ep, job), nil
	})
}

// Helper methods for fine-tuning operations — always snapshot endpoints BEFORE making remote HTTP calls.

func (s *ModelProxy) selectFineTuningEndpoint(_ context.Context, model string) (provider.AiEndpoint, error) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		if endpoint.Provider() == "openai" || endpoint.Provider() == "azure" {
			return endpoint, nil
		}
	}
	return nil, UnavailableError{fmt.Errorf("no endpoint supports fine-tuning for model: %s", model)}
}

func (s *ModelProxy) getFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, provider.AiEndpoint, error) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		job, err := endpoint.GetFineTuningJob(ctx, jobID)
		if err == nil {
			return job, endpoint, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, RequestTimeoutError{err}
		}
	}
	return nil, nil, NotFoundError{fmt.Errorf("fine-tuning job not found: %s", jobID)}
}

func (s *ModelProxy) listFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, provider.AiEndpoint, error) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		if endpoint.Provider() == "openai" || endpoint.Provider() == "azure" {
			list, err := endpoint.ListFineTuningJobs(ctx, after, limit)
			return list, endpoint, err
		}
	}
	return nil, nil, UnavailableError{fmt.Errorf("no endpoint available for listing fine-tuning jobs")}
}

func (s *ModelProxy) cancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, provider.AiEndpoint, error) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		job, err := endpoint.CancelFineTuningJob(ctx, jobID)
		if err == nil {
			return job, endpoint, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, RequestTimeoutError{err}
		}
	}
	return nil, nil, NotFoundError{fmt.Errorf("failed to cancel fine-tuning job: %s", jobID)}
}
