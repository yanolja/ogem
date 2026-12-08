package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/openai"
)

type fileRecord struct {
	file    *openai.File
	ownerID string
}

// Manager handles tenant-scoped file storage and retrieval.
type Manager struct {
	storageDir string
	entries    map[string]*fileRecord
	mutex      sync.RWMutex
	logger     *zap.SugaredLogger
}

// NewManager creates a new file manager.
func NewManager(storageDir string, logger *zap.SugaredLogger) (*Manager, error) {
	if storageDir == "" {
		storageDir = "./data/files"
	}

	if err := os.MkdirAll(storageDir, 0750); err != nil {
		return nil, fmt.Errorf("failed to create storage directory: %w", err)
	}

	return &Manager{
		storageDir: storageDir,
		entries:    make(map[string]*fileRecord),
		logger:     logger,
	}, nil
}

// Upload stores a file owned by scope and returns a copy of its metadata.
func (m *Manager) Upload(ctx context.Context, scope Scope, filename string, content io.Reader, purpose string) (*openai.File, error) {
	if !scope.allowed() {
		return nil, ErrAccessDenied
	}

	if !isValidPurpose(purpose) {
		return nil, fmt.Errorf("%w: %s. Must be one of: fine-tune, assistants, batch", ErrInvalidPurpose, purpose)
	}

	fileID := fmt.Sprintf("file-%s", uuid.New().String())

	root, err := os.OpenRoot(m.storageDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open storage root: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			m.logger.Warnw("Failed to close storage root", "file_id", fileID, "error", closeErr)
		}
	}()

	file, err := root.OpenFile(fileID, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to create file: %w", err)
	}

	bytesWritten, copyErr := io.Copy(file, content)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		if removeErr := root.Remove(fileID); removeErr != nil {
			m.logger.Warnw("Failed to remove partial file", "file_id", fileID, "error", removeErr)
		}
		if copyErr != nil {
			return nil, fmt.Errorf("failed to write file: %w", copyErr)
		}
		return nil, fmt.Errorf("failed to close file: %w", closeErr)
	}

	metadata := &openai.File{
		ID:        fileID,
		Object:    "file",
		Bytes:     bytesWritten,
		CreatedAt: time.Now().Unix(),
		Filename:  filepath.Base(filename),
		Purpose:   purpose,
		Status:    "uploaded",
	}

	m.mutex.Lock()
	m.entries[fileID] = &fileRecord{
		file:    metadata,
		ownerID: scope.ownerForUpload(),
	}
	m.mutex.Unlock()

	m.logger.Infow("File uploaded", "file_id", fileID, "filename", metadata.Filename, "size", bytesWritten)

	copied := *metadata
	return &copied, nil
}

// List returns all files visible to scope.
func (m *Manager) List(ctx context.Context, scope Scope) (*openai.FileList, error) {
	if !scope.allowed() {
		return nil, ErrAccessDenied
	}

	m.mutex.RLock()
	defer m.mutex.RUnlock()

	files := make([]openai.File, 0)
	for _, rec := range m.entries {
		if scope.canAccess(rec.ownerID) {
			files = append(files, *rec.file)
		}
	}

	return &openai.FileList{
		Object:  "list",
		Data:    files,
		HasMore: false,
	}, nil
}

// Retrieve returns metadata for fileID if accessible under scope.
func (m *Manager) Retrieve(ctx context.Context, scope Scope, fileID string) (*openai.File, error) {
	if !scope.allowed() {
		return nil, ErrAccessDenied
	}

	m.mutex.RLock()
	defer m.mutex.RUnlock()

	rec, exists := m.entries[fileID]
	if !exists || !scope.canAccess(rec.ownerID) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, fileID)
	}

	copied := *rec.file
	return &copied, nil
}

// Delete removes fileID if accessible under scope.
func (m *Manager) Delete(ctx context.Context, scope Scope, fileID string) (*openai.FileDeleteResponse, error) {
	if !scope.allowed() {
		return nil, ErrAccessDenied
	}

	m.mutex.Lock()
	defer m.mutex.Unlock()

	rec, exists := m.entries[fileID]
	if !exists || !scope.canAccess(rec.ownerID) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, fileID)
	}

	root, err := os.OpenRoot(m.storageDir)
	if err != nil {
		m.logger.Warnw("Failed to open storage root for deletion", "file_id", fileID, "error", err)
	} else {
		defer func() {
			if closeErr := root.Close(); closeErr != nil {
				m.logger.Warnw("Failed to close storage root", "file_id", fileID, "error", closeErr)
			}
		}()
		if err := root.Remove(fileID); err != nil {
			m.logger.Warnw("Failed to delete file from storage", "file_id", fileID, "error", err)
		}
	}

	delete(m.entries, fileID)
	m.logger.Infow("File deleted", "file_id", fileID)

	return &openai.FileDeleteResponse{
		ID:      fileID,
		Object:  "file",
		Deleted: true,
	}, nil
}

// GetContent returns the bytes of fileID if accessible under scope.
func (m *Manager) GetContent(ctx context.Context, scope Scope, fileID string) ([]byte, error) {
	if !scope.allowed() {
		return nil, ErrAccessDenied
	}

	m.mutex.RLock()
	defer m.mutex.RUnlock()

	rec, exists := m.entries[fileID]
	if !exists || !scope.canAccess(rec.ownerID) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, fileID)
	}

	root, err := os.OpenRoot(m.storageDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open storage root: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			m.logger.Warnw("Failed to close storage root", "file_id", fileID, "error", closeErr)
		}
	}()

	content, err := root.ReadFile(fileID)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	return content, nil
}

// ComputeChecksum computes the SHA-256 checksum of fileID if accessible under scope.
func (m *Manager) ComputeChecksum(ctx context.Context, scope Scope, fileID string) (string, error) {
	content, err := m.GetContent(ctx, scope, fileID)
	if err != nil {
		return "", err
	}

	hash := sha256.Sum256(content)
	return hex.EncodeToString(hash[:]), nil
}

func isValidPurpose(purpose string) bool {
	validPurposes := map[string]bool{
		"fine-tune":  true,
		"assistants": true,
		"batch":      true,
	}
	return validPurposes[purpose]
}
