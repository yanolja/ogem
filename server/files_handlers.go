package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	httpRequest.Body = http.MaxBytesReader(httpResponse, httpRequest.Body, maxInferenceBodyBytes)
	defer func() { _ = httpRequest.Body.Close() }()

	// Parse multipart form with hard request body cap
	// #nosec G120 -- request body bounded by http.MaxBytesReader above
	if err := httpRequest.ParseMultipartForm(maxInferenceBodyBytes); err != nil {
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

// HandleFilesList handles file listing requests
func (s *ModelProxy) HandleFilesList(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	fileList, err := s.listFiles(httpRequest.Context())
	if err != nil {
		s.logger.Warnw("Failed to list files", "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, fileList); err != nil {
		s.logger.Errorw("Failed to encode file list response", "error", err)
	}
}

// HandleFilesRetrieve handles file metadata retrieval
func (s *ModelProxy) HandleFilesRetrieve(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 4 || pathParts[3] == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_file_id", "File ID required")
		return
	}
	fileID := pathParts[3]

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
	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 4 || pathParts[3] == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_file_id", "File ID required")
		return
	}
	fileID := pathParts[3]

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
	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 5 || pathParts[3] == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_file_id", "File ID required")
		return
	}
	fileID := pathParts[3]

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
		s.logger.Warnw("Failed to decode fine-tuning job request", "error", err)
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

	job, err := endpoint.CreateFineTuningJob(httpRequest.Context(), &request)
	if err != nil {
		s.logger.Warnw("Failed to create fine-tuning job", "error", err)
		handleError(httpResponse, err)
		return
	}

	if job != nil {
		s.getJobOwners().RecordWithOwner(job.ID, scope, ownerID)
	}

	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode fine-tuning job response", "error", err)
	}
}

// HandleFineTuningJobGet retrieves a fine-tuning job by ID
func (s *ModelProxy) HandleFineTuningJobGet(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope := s.fileScope(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 5 || pathParts[4] == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_job_id", "Job ID required")
		return
	}
	jobID := pathParts[4]

	if !s.getJobOwners().CanAccess(jobID, scope) {
		handleError(httpResponse, files.ErrNotFound)
		return
	}

	job, err := s.getFineTuningJob(httpRequest.Context(), jobID)
	if err != nil {
		s.logger.Warnw("Failed to get fine-tuning job", "job_id", jobID, "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode fine-tuning job response", "error", err)
	}
}

// HandleFineTuningJobList lists fine-tuning jobs
func (s *ModelProxy) HandleFineTuningJobList(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope := s.fileScope(httpRequest.Context())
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

	jobList, err := s.listFineTuningJobs(httpRequest.Context(), after, limit)
	if err != nil {
		s.logger.Warnw("Failed to list fine-tuning jobs", "error", err)
		handleError(httpResponse, err)
		return
	}

	filteredList := *jobList
	filteredList.Data = s.getJobOwners().FilterJobs(jobList.Data, scope)

	if err := writeJSON(httpResponse, &filteredList); err != nil {
		s.logger.Errorw("Failed to encode fine-tuning job list response", "error", err)
	}
}

// HandleFineTuningJobCancel cancels a fine-tuning job
func (s *ModelProxy) HandleFineTuningJobCancel(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope := s.fileScope(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 6 || pathParts[4] == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_job_id", "Job ID required")
		return
	}
	jobID := pathParts[4]

	if !s.getJobOwners().CanAccess(jobID, scope) {
		handleError(httpResponse, files.ErrNotFound)
		return
	}

	job, err := s.cancelFineTuningJob(httpRequest.Context(), jobID)
	if err != nil {
		s.logger.Warnw("Failed to cancel fine-tuning job", "job_id", jobID, "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode fine-tuning job cancel response", "error", err)
	}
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

func (s *ModelProxy) getFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		job, err := endpoint.GetFineTuningJob(ctx, jobID)
		if err == nil {
			return job, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, RequestTimeoutError{err}
		}
	}
	return nil, NotFoundError{fmt.Errorf("fine-tuning job not found: %s", jobID)}
}

func (s *ModelProxy) listFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		if endpoint.Provider() == "openai" || endpoint.Provider() == "azure" {
			return endpoint.ListFineTuningJobs(ctx, after, limit)
		}
	}
	return nil, UnavailableError{fmt.Errorf("no endpoint available for listing fine-tuning jobs")}
}

func (s *ModelProxy) cancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	endpoints := s.snapshotEndpoints()
	for _, endpoint := range endpoints {
		job, err := endpoint.CancelFineTuningJob(ctx, jobID)
		if err == nil {
			return job, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, RequestTimeoutError{err}
		}
	}
	return nil, NotFoundError{fmt.Errorf("failed to cancel fine-tuning job: %s", jobID)}
}
