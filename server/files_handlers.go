package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

// File management methods translate verified auth.Identity into a closed files.Scope.

func (s *ModelProxy) fileScope(ctx context.Context) files.Scope {
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleMaster:
		return files.AdminScope()
	case auth.RoleVirtualKey:
		return files.OwnerScope(id.KeyID())
	default:
		// Fail closed whenever authentication is enabled.
		if s.config != nil && (s.config.EnableVirtualKeys || s.config.OgemApiKey != "") {
			return files.Scope{}
		}
		return files.AdminScope()
	}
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
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}
	httpRequest.Body = http.MaxBytesReader(httpResponse, httpRequest.Body, maxInferenceBodyBytes)
	defer httpRequest.Body.Close()

	// Parse multipart form with hard request body cap
	if err := httpRequest.ParseMultipartForm(maxInferenceBodyBytes); err != nil {
		s.logger.Warnw("Failed to parse multipart form", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	if httpRequest.MultipartForm != nil {
		defer httpRequest.MultipartForm.RemoveAll()
	}

	// Get file from form
	file, header, err := httpRequest.FormFile("file")
	if err != nil {
		s.logger.Warnw("Failed to get file from form", "error", err)
		http.Error(httpResponse, "File is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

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
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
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
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleFilesRetrieve handles file metadata retrieval
func (s *ModelProxy) HandleFilesRetrieve(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Extract file ID from URL path
	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 4 {
		http.Error(httpResponse, "File ID required", http.StatusBadRequest)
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
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleFilesDelete handles file deletion
func (s *ModelProxy) HandleFilesDelete(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Extract file ID from URL path
	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 4 {
		http.Error(httpResponse, "File ID required", http.StatusBadRequest)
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
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleFilesContent handles file content retrieval
func (s *ModelProxy) HandleFilesContent(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Extract file ID from URL path
	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 5 {
		http.Error(httpResponse, "File ID required", http.StatusBadRequest)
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
	httpResponse.Write(content)
}

// HandleFineTuningJobCreate handles creating a new fine-tuning job
func (s *ModelProxy) HandleFineTuningJobCreate(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer httpRequest.Body.Close()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxEstimateBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var request openai.FineTuningJobRequest
	if err := json.Unmarshal(bodyBytes, &request); err != nil {
		s.logger.Warnw("Failed to decode request", "error", err)
		http.Error(httpResponse, "Invalid request format", http.StatusBadRequest)
		return
	}

	// Validate training file exists
	if _, err := s.retrieveFile(httpRequest.Context(), request.TrainingFile); err != nil {
		s.logger.Warnw("Training file not found", "file_id", request.TrainingFile, "error", err)
		http.Error(httpResponse, "Training file not found", http.StatusBadRequest)
		return
	}

	// Select endpoint
	endpoint, err := s.selectFineTuningEndpoint(httpRequest.Context(), request.Model)
	if err != nil {
		s.logger.Warnw("Failed to select endpoint for fine-tuning", "model", request.Model, "error", err)
		handleError(httpResponse, err)
		return
	}

	// Create fine-tuning job
	job, err := endpoint.CreateFineTuningJob(httpRequest.Context(), &request)
	if err != nil {
		s.logger.Warnw("Failed to create fine-tuning job", "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleFineTuningJobGet retrieves a fine-tuning job by ID
func (s *ModelProxy) HandleFineTuningJobGet(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Extract job ID from URL path
	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 5 {
		http.Error(httpResponse, "Job ID required", http.StatusBadRequest)
		return
	}
	jobID := pathParts[4]

	// Try all endpoints until we find the job
	job, err := s.getFineTuningJob(httpRequest.Context(), jobID)
	if err != nil {
		s.logger.Warnw("Failed to get fine-tuning job", "job_id", jobID, "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleFineTuningJobList lists fine-tuning jobs
func (s *ModelProxy) HandleFineTuningJobList(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Parse query parameters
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

	// List jobs from first available endpoint
	jobList, err := s.listFineTuningJobs(httpRequest.Context(), after, limit)
	if err != nil {
		s.logger.Warnw("Failed to list fine-tuning jobs", "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, jobList); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleFineTuningJobCancel cancels a fine-tuning job
func (s *ModelProxy) HandleFineTuningJobCancel(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	// Extract job ID from URL path
	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 6 {
		http.Error(httpResponse, "Job ID required", http.StatusBadRequest)
		return
	}
	jobID := pathParts[4]

	// Cancel the job
	job, err := s.cancelFineTuningJob(httpRequest.Context(), jobID)
	if err != nil {
		s.logger.Warnw("Failed to cancel fine-tuning job", "job_id", jobID, "error", err)
		handleError(httpResponse, err)
		return
	}

	if err := writeJSON(httpResponse, job); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

// Helper methods for fine-tuning operations

func (s *ModelProxy) selectFineTuningEndpoint(ctx context.Context, model string) (provider.AiEndpoint, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	// Find endpoint that supports the model
	for _, endpoint := range s.endpoints {
		if endpoint.Provider() == "openai" {
			return endpoint, nil
		}
	}

	return nil, fmt.Errorf("no endpoint supports fine-tuning for model: %s", model)
}

func (s *ModelProxy) getFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	// Try each endpoint until we find the job
	for _, endpoint := range s.endpoints {
		job, err := endpoint.GetFineTuningJob(ctx, jobID)
		if err == nil {
			return job, nil
		}
	}

	return nil, fmt.Errorf("fine-tuning job not found: %s", jobID)
}

func (s *ModelProxy) listFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	// Use first OpenAI endpoint
	for _, endpoint := range s.endpoints {
		if endpoint.Provider() == "openai" {
			return endpoint.ListFineTuningJobs(ctx, after, limit)
		}
	}

	return nil, fmt.Errorf("no OpenAI endpoint available for listing fine-tuning jobs")
}

func (s *ModelProxy) cancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	// Try each endpoint until we can cancel the job
	for _, endpoint := range s.endpoints {
		job, err := endpoint.CancelFineTuningJob(ctx, jobID)
		if err == nil {
			return job, nil
		}
	}

	return nil, fmt.Errorf("failed to cancel fine-tuning job: %s", jobID)
}
