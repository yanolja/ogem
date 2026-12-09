package files

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/openai"
)

const (
	indexFilename        = ".ogem-files-index.json"
	indexSchemaVersion   = 1
	defaultFileListLimit = 10000
)

// ListOptions configures filtering, ordering, and cursor pagination for Manager.ListWithOptions.
type ListOptions struct {
	Purpose string
	Limit   int
	Order   string
	After   string
}

type fileRecord struct {
	file    *openai.File
	ownerID string
}

type persistedFileRecord struct {
	File    openai.File `json:"file"`
	OwnerID string      `json:"owner_id,omitempty"`
}

type persistedFileIndex struct {
	Version int                            `json:"version"`
	Entries map[string]persistedFileRecord `json:"entries"`
}

// Manager handles tenant-scoped file storage and retrieval with durable metadata persistence.
type Manager struct {
	storageDir string
	entries    map[string]*fileRecord
	mutex      sync.RWMutex
	persistMu  sync.Mutex
	logger     *zap.SugaredLogger
}

// NewManager creates a new file manager and reloads any persisted file metadata index.
func NewManager(storageDir string, logger *zap.SugaredLogger) (*Manager, error) {
	if storageDir == "" {
		storageDir = "./data/files"
	}

	if err := os.MkdirAll(storageDir, 0o750); err != nil {
		return nil, fmt.Errorf("failed to create storage directory: %w", err)
	}

	m := &Manager{
		storageDir: storageDir,
		entries:    make(map[string]*fileRecord),
		logger:     logger,
	}

	if err := m.loadIndex(); err != nil {
		return nil, fmt.Errorf("failed to load file metadata index: %w", err)
	}

	return m, nil
}

func (m *Manager) loadIndex() error {
	root, err := os.OpenRoot(m.storageDir)
	if err != nil {
		return fmt.Errorf("failed to open storage root: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && m.logger != nil {
			m.logger.Warnw("Failed to close storage root", "error", closeErr)
		}
	}()

	data, err := root.ReadFile(indexFilename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to read index file: %w", err)
	}
	if len(data) == 0 {
		return nil
	}

	var idx persistedFileIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return fmt.Errorf("failed to decode index file: %w", err)
	}
	if idx.Version != 0 && idx.Version != indexSchemaVersion {
		return fmt.Errorf("unsupported file index version: %d", idx.Version)
	}

	for id, rec := range idx.Entries {
		if id == "" {
			continue
		}
		fileCopy := rec.File
		if fileCopy.ID == "" {
			fileCopy.ID = id
		}
		m.entries[id] = &fileRecord{
			file:    &fileCopy,
			ownerID: rec.OwnerID,
		}
	}
	return nil
}

func (m *Manager) snapshotIndexLocked() persistedFileIndex {
	entries := make(map[string]persistedFileRecord, len(m.entries))
	for id, rec := range m.entries {
		if rec == nil || rec.file == nil {
			continue
		}
		entries[id] = persistedFileRecord{
			File:    *rec.file,
			OwnerID: rec.ownerID,
		}
	}
	return persistedFileIndex{
		Version: indexSchemaVersion,
		Entries: entries,
	}
}

func (m *Manager) writeIndexAtomic(idx persistedFileIndex) error {
	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal file index: %w", err)
	}

	tmpFile, err := os.CreateTemp(m.storageDir, ".ogem-files-index-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file index: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTemp := true
	defer func() {
		if cleanupTemp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to chmod temp file index: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write temp file index: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to sync temp file index: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temp file index: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(m.storageDir, indexFilename)); err != nil {
		return fmt.Errorf("failed to replace file index: %w", err)
	}
	cleanupTemp = false
	return nil
}

// Upload stores a file owned by scope and returns a copy of its metadata.
func (m *Manager) Upload(ctx context.Context, scope Scope, filename string, content io.Reader, purpose string) (*openai.File, error) {
	if !scope.allowed() {
		return nil, ErrAccessDenied
	}

	if !isValidPurpose(purpose) {
		return nil, fmt.Errorf("%w: %s. Must be one of: fine-tune, assistants, batch, vision, user_data, evals, assistants_output, fine-tune-results", ErrInvalidPurpose, purpose)
	}

	fileID := fmt.Sprintf("file-%s", uuid.New().String())

	root, err := os.OpenRoot(m.storageDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open storage root: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && m.logger != nil {
			m.logger.Warnw("Failed to close storage root", "file_id", fileID, "error", closeErr)
		}
	}()

	file, err := root.OpenFile(fileID, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to create file: %w", err)
	}

	bytesWritten, copyErr := io.Copy(file, content)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		if removeErr := root.Remove(fileID); removeErr != nil && m.logger != nil {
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

	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	m.mutex.Lock()
	m.entries[fileID] = &fileRecord{
		file:    metadata,
		ownerID: scope.ownerForUpload(),
	}
	snapshot := m.snapshotIndexLocked()
	m.mutex.Unlock()

	if err := m.writeIndexAtomic(snapshot); err != nil {
		m.mutex.Lock()
		delete(m.entries, fileID)
		m.mutex.Unlock()
		if removeErr := root.Remove(fileID); removeErr != nil && m.logger != nil {
			m.logger.Warnw("Failed to clean up unindexed file", "file_id", fileID, "error", removeErr)
		}
		return nil, fmt.Errorf("failed to persist file metadata: %w", err)
	}

	if m.logger != nil {
		m.logger.Infow("File uploaded", "file_id", fileID, "filename", metadata.Filename, "size", bytesWritten)
	}

	copied := *metadata
	return &copied, nil
}

// List returns all files visible to scope.
func (m *Manager) List(ctx context.Context, scope Scope) (*openai.FileList, error) {
	return m.ListWithOptions(ctx, scope, ListOptions{})
}

// ListWithOptions returns files visible to scope filtered by purpose, sorted
// deterministically by CreatedAt (desc by default, asc if Order=="asc", with ID
// tie-breaking), and paginated via After cursor and Limit.
func (m *Manager) ListWithOptions(ctx context.Context, scope Scope, opts ListOptions) (*openai.FileList, error) {
	if !scope.allowed() {
		return nil, ErrAccessDenied
	}

	purpose := strings.TrimSpace(opts.Purpose)

	m.mutex.RLock()
	files := make([]openai.File, 0, len(m.entries))
	for _, rec := range m.entries {
		if rec == nil || rec.file == nil {
			continue
		}
		if !scope.canAccess(rec.ownerID) {
			continue
		}
		if purpose != "" && rec.file.Purpose != purpose {
			continue
		}
		files = append(files, *rec.file)
	}
	m.mutex.RUnlock()

	asc := strings.EqualFold(strings.TrimSpace(opts.Order), "asc")
	slices.SortFunc(files, func(a, b openai.File) int {
		if asc {
			if c := cmp.Compare(a.CreatedAt, b.CreatedAt); c != 0 {
				return c
			}
			return strings.Compare(a.ID, b.ID)
		}
		if c := cmp.Compare(b.CreatedAt, a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})

	if after := strings.TrimSpace(opts.After); after != "" {
		foundIdx := -1
		for i, f := range files {
			if f.ID == after {
				foundIdx = i
				break
			}
		}
		if foundIdx >= 0 {
			files = files[foundIdx+1:]
		} else {
			files = files[:0]
		}
	}

	limit := opts.Limit
	if limit <= 0 || limit > defaultFileListLimit {
		limit = defaultFileListLimit
	}
	hasMore := false
	if len(files) > limit {
		files = files[:limit]
		hasMore = true
	}

	if len(files) == 0 {
		files = make([]openai.File, 0)
	}

	var firstID, lastID string
	if len(files) > 0 {
		firstID = files[0].ID
		lastID = files[len(files)-1].ID
	}

	return &openai.FileList{
		Object:  "list",
		Data:    files,
		FirstID: firstID,
		LastID:  lastID,
		HasMore: hasMore,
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

	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	m.mutex.Lock()
	rec, exists := m.entries[fileID]
	if !exists || !scope.canAccess(rec.ownerID) {
		m.mutex.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrNotFound, fileID)
	}
	delete(m.entries, fileID)
	snapshot := m.snapshotIndexLocked()
	m.mutex.Unlock()

	if err := m.writeIndexAtomic(snapshot); err != nil {
		m.mutex.Lock()
		m.entries[fileID] = rec
		m.mutex.Unlock()
		return nil, fmt.Errorf("failed to persist file deletion: %w", err)
	}

	root, err := os.OpenRoot(m.storageDir)
	if err != nil {
		if m.logger != nil {
			m.logger.Warnw("Failed to open storage root for deletion", "file_id", fileID, "error", err)
		}
	} else {
		defer func() {
			if closeErr := root.Close(); closeErr != nil && m.logger != nil {
				m.logger.Warnw("Failed to close storage root", "file_id", fileID, "error", closeErr)
			}
		}()
		if err := root.Remove(fileID); err != nil && m.logger != nil {
			m.logger.Warnw("Failed to delete file from storage", "file_id", fileID, "error", err)
		}
	}

	if m.logger != nil {
		m.logger.Infow("File deleted", "file_id", fileID)
	}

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
	rec, exists := m.entries[fileID]
	allowed := exists && scope.canAccess(rec.ownerID)
	m.mutex.RUnlock()

	if !allowed {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, fileID)
	}

	root, err := os.OpenRoot(m.storageDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open storage root: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && m.logger != nil {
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
	switch purpose {
	case "fine-tune", "assistants", "batch", "vision", "user_data", "evals", "assistants_output", "fine-tune-results":
		return true
	default:
		return false
	}
}
