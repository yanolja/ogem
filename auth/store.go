package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	keyStoreSchemaVersion = 1
	defaultStateKeyName   = "ogem:auth:virtual_keys"
	defaultStateKeyTTL    = 365 * 24 * time.Hour
)

// KeyPersistence is the minimal black-box persistence boundary for virtual key storage.
type KeyPersistence interface {
	Load(ctx context.Context) ([]*VirtualKey, error)
	Save(ctx context.Context, keys []*VirtualKey) error
}

// CacheStore is the minimal KV subset of state.Manager required by StateKeyStore.
// Both *state.MemoryManager and *state.ValkeyManager satisfy this interface.
type CacheStore interface {
	SaveCache(ctx context.Context, key string, value []byte, duration time.Duration) error
	LoadCache(ctx context.Context, key string) ([]byte, error)
}

type persistedKeySnapshot struct {
	Version int           `json:"version"`
	Keys    []*VirtualKey `json:"keys"`
}

func marshalKeySnapshot(keys []*VirtualKey) ([]byte, error) {
	sorted := make([]*VirtualKey, 0, len(keys))
	for _, k := range keys {
		if k != nil {
			sorted = append(sorted, cloneVirtualKey(k))
		}
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].ID < sorted[j].ID
	})

	payload := persistedKeySnapshot{
		Version: keyStoreSchemaVersion,
		Keys:    sorted,
	}
	// #nosec G117 -- virtual key persistence intentionally serializes VirtualKey records
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to marshal virtual keys: %w", err)
	}
	return data, nil
}

func unmarshalKeySnapshot(data []byte) ([]*VirtualKey, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var payload persistedKeySnapshot
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("failed to unmarshal virtual keys: %w", err)
	}
	if payload.Version != 0 && payload.Version != keyStoreSchemaVersion {
		return nil, fmt.Errorf("unsupported virtual key store version: %d", payload.Version)
	}
	result := make([]*VirtualKey, 0, len(payload.Keys))
	for _, k := range payload.Keys {
		if k == nil || k.ID == "" || k.Key == "" {
			continue
		}
		cloned := cloneVirtualKey(k)
		if cloned.UsageStats == nil {
			cloned.UsageStats = &UsageStats{}
		}
		result = append(result, cloned)
	}
	return result, nil
}

// FileKeyStore persists virtual keys atomically to a single JSON file on disk
// using write-temp, chmod 0600, fsync, and atomic rename.
type FileKeyStore struct {
	dir  string
	name string
	path string
}

// NewFileKeyStore creates a single-binary atomic file persistence store at path.
func NewFileKeyStore(path string) (*FileKeyStore, error) {
	if path == "" {
		return nil, fmt.Errorf("key store path must not be empty")
	}
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	name := filepath.Base(cleanPath)
	if name == "." || name == string(filepath.Separator) || name == "" {
		return nil, fmt.Errorf("invalid key store file path: %q", path)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create key store directory: %w", err)
	}
	return &FileKeyStore{
		dir:  dir,
		name: name,
		path: cleanPath,
	}, nil
}

// Load reads persisted virtual keys from disk. A missing file returns an empty slice and nil error.
func (s *FileKeyStore) Load(ctx context.Context) ([]*VirtualKey, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, fmt.Errorf("failed to open key store directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(s.name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read key store file: %w", err)
	}
	return unmarshalKeySnapshot(data)
}

// Save atomically persists keys to disk with 0600 permissions.
func (s *FileKeyStore) Save(ctx context.Context, keys []*VirtualKey) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	data, err := marshalKeySnapshot(keys)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("failed to ensure key store directory: %w", err)
	}

	tmpFile, err := os.CreateTemp(s.dir, ".ogem-keys-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp key store file: %w", err)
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
		return fmt.Errorf("failed to chmod temp key store file: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write temp key store file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to sync temp key store file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temp key store file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("failed to atomically replace key store file: %w", err)
	}
	cleanupTemp = false
	return nil
}

// StateKeyStore persists virtual keys as a snapshot via a shared CacheStore.
// For single-replica persistence or tests it remains supported; for multi-replica
// HA deployments, use ValkeyKeyManager so per-key revocations and usage updates
// never overwrite each other.
type StateKeyStore struct {
	store      CacheStore
	storageKey string
	ttl        time.Duration
}

// NewStateKeyStore constructs a StateKeyStore backed by store.
// Fails closed if store is nil.
func NewStateKeyStore(store CacheStore, storageKey string, ttl time.Duration) (*StateKeyStore, error) {
	if store == nil {
		return nil, fmt.Errorf("cache store must not be nil")
	}
	if storageKey == "" {
		storageKey = defaultStateKeyName
	}
	if ttl <= 0 {
		ttl = defaultStateKeyTTL
	}
	return &StateKeyStore{
		store:      store,
		storageKey: storageKey,
		ttl:        ttl,
	}, nil
}

// Load retrieves persisted virtual keys from the backing CacheStore.
func (s *StateKeyStore) Load(ctx context.Context) ([]*VirtualKey, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := s.store.LoadCache(ctx, s.storageKey)
	if err != nil {
		return nil, fmt.Errorf("failed to load virtual keys from state store: %w", err)
	}
	return unmarshalKeySnapshot(data)
}

// Save writes virtual keys to the backing CacheStore.
func (s *StateKeyStore) Save(ctx context.Context, keys []*VirtualKey) error {
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := marshalKeySnapshot(keys)
	if err != nil {
		return err
	}
	if err := s.store.SaveCache(ctx, s.storageKey, data, s.ttl); err != nil {
		return fmt.Errorf("failed to save virtual keys to state store: %w", err)
	}
	return nil
}
