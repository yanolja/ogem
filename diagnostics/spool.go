package diagnostics

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxEntries is the default maximum number of wire captures retained.
	DefaultMaxEntries = 500
	// DefaultMaxBodyBytes is the default per-body cap (256 KiB).
	DefaultMaxBodyBytes = 256 << 10
	// DefaultMaxDiskBytes is the default total disk budget (100 MiB).
	DefaultMaxDiskBytes int64 = 100 << 20
	// DefaultRetention is the default TTL before wire captures are purged.
	DefaultRetention = 24 * time.Hour

	spoolDirPerm  os.FileMode = 0o700
	spoolFilePerm os.FileMode = 0o600
)

var (
	// ErrRecordNotFound indicates the requested wire capture does not exist or has expired.
	ErrRecordNotFound = errors.New("wire capture record not found")
	// ErrInvalidSpoolConfig indicates SpoolConfig is invalid (e.g. missing Dir when Enabled).
	ErrInvalidSpoolConfig = errors.New("invalid diagnostics spool configuration")
)

// SpoolConfig configures RequestSpool persistence, retention, and capture mode.
type SpoolConfig struct {
	// Enabled turns wire-body capture on. When false, RequestSpool acts as a
	// safe no-op without touching disk.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Dir is the directory where individual 0600 JSON wire records are stored.
	Dir string `yaml:"dir,omitempty" json:"dir,omitempty"`
	// MaxEntries bounds the maximum number of retained wire captures (default 500).
	MaxEntries int `yaml:"max_entries,omitempty" json:"max_entries,omitempty"`
	// MaxBodyBytes bounds each captured request or response body (default 256 KiB).
	MaxBodyBytes int `yaml:"max_body_bytes,omitempty" json:"max_body_bytes,omitempty"`
	// MaxDiskBytes bounds total bytes consumed by spooled JSON files (default 100 MiB).
	MaxDiskBytes int64 `yaml:"max_disk_bytes,omitempty" json:"max_disk_bytes,omitempty"`
	// Retention bounds how long captures remain readable before TTL expiry (default 24h).
	Retention time.Duration `yaml:"retention,omitempty" json:"retention,omitempty"`
	// CaptureAll records successful responses as well when true. Default false
	// (error-only capture: StatusCode >= 400 or non-empty Error).
	CaptureAll bool `yaml:"capture_all,omitempty" json:"capture_all,omitempty"`
}

// WireRecord represents a sanitized full wire capture stored on disk.
type WireRecord struct {
	RequestID       string      `json:"request_id"`
	Timestamp       time.Time   `json:"timestamp"`
	Method          string      `json:"method"`
	Path            string      `json:"path"`
	Provider        string      `json:"provider,omitempty"`
	Model           string      `json:"model,omitempty"`
	StatusCode      int         `json:"status_code"`
	LatencyMs       int64       `json:"latency_ms"`
	RequestHeaders  http.Header `json:"request_headers,omitempty"`
	RequestBody     string      `json:"request_body,omitempty"`
	ResponseHeaders http.Header `json:"response_headers,omitempty"`
	ResponseBody    string      `json:"response_body,omitempty"`
	Error           string      `json:"error,omitempty"`
	Truncated       bool        `json:"truncated,omitempty"`
}

// WireSummary is a lightweight metadata projection returned by List without
// loading wire bodies into memory.
type WireSummary struct {
	RequestID  string    `json:"request_id"`
	Timestamp  time.Time `json:"timestamp"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Provider   string    `json:"provider,omitempty"`
	Model      string    `json:"model,omitempty"`
	StatusCode int       `json:"status_code"`
	LatencyMs  int64     `json:"latency_ms"`
	Error      string    `json:"error,omitempty"`
	SizeBytes  int64     `json:"size_bytes"`
}

// SpoolStats reports current RequestSpool occupancy and limits.
type SpoolStats struct {
	Enabled      bool  `json:"enabled"`
	Entries      int   `json:"entries"`
	DiskBytes    int64 `json:"disk_bytes"`
	MaxEntries   int   `json:"max_entries"`
	MaxDiskBytes int64 `json:"max_disk_bytes"`
	CaptureAll   bool  `json:"capture_all"`
}

type spoolIndexEntry struct {
	summary  WireSummary
	filename string
	seq      uint64
}

// RequestSpool is a thread-safe, deferred, error-only wire-body spool backed by
// atomic 0600 JSON files on disk and a bounded in-memory LRU index.
type RequestSpool struct {
	cfg     SpoolConfig
	dir     string
	nowFunc func() time.Time

	mu             sync.Mutex
	lru            *list.List
	byID           map[string]*list.Element
	totalDiskBytes int64
	seq            uint64
}

// NewRequestSpool initializes a RequestSpool. When cfg.Enabled is true, cfg.Dir
// is created with 0700 permissions and any existing non-expired wire captures on
// disk are indexed.
func NewRequestSpool(cfg SpoolConfig) (*RequestSpool, error) {
	norm := cfg
	if norm.MaxEntries <= 0 {
		norm.MaxEntries = DefaultMaxEntries
	}
	if norm.MaxBodyBytes <= 0 {
		norm.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if norm.MaxDiskBytes <= 0 {
		norm.MaxDiskBytes = DefaultMaxDiskBytes
	}
	if norm.Retention <= 0 {
		norm.Retention = DefaultRetention
	}

	s := &RequestSpool{
		cfg:     norm,
		nowFunc: func() time.Time { return time.Now().UTC() },
		lru:     list.New(),
		byID:    make(map[string]*list.Element),
	}

	if !norm.Enabled {
		return s, nil
	}

	cleanDir := filepath.Clean(strings.TrimSpace(norm.Dir))
	if cleanDir == "" || cleanDir == "." {
		return nil, fmt.Errorf("%w: dir is required when spool is enabled", ErrInvalidSpoolConfig)
	}
	absDir, err := filepath.Abs(cleanDir)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve dir: %w", ErrInvalidSpoolConfig, err)
	}
	if err := os.MkdirAll(absDir, spoolDirPerm); err != nil {
		return nil, fmt.Errorf("create diagnostics spool dir: %w", err)
	}
	s.dir = absDir

	if err := s.loadExistingLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

// Enabled reports whether the spool is active.
func (s *RequestSpool) Enabled() bool {
	return s != nil && s.cfg.Enabled
}

// ShouldCapture reports whether a request with the given statusCode and error
// should be recorded by this spool. Callers can check this on the hot path to
// skip buffering bodies on successful 2xx responses when CaptureAll is false.
func (s *RequestSpool) ShouldCapture(statusCode int, err error) bool {
	if s == nil || !s.cfg.Enabled {
		return false
	}
	if s.cfg.CaptureAll {
		return true
	}
	return statusCode >= 400 || err != nil
}

// RecordError sanitizes, redacts, truncates, and atomically persists rec to disk
// with 0600 permissions. When CaptureAll is false, records with StatusCode < 400
// and empty Error are skipped without touching disk.
//
// The caller's WireRecord and its header maps are never mutated.
func (s *RequestSpool) RecordError(rec *WireRecord) error {
	if s == nil || !s.cfg.Enabled || rec == nil {
		return nil
	}
	if !s.cfg.CaptureAll && rec.StatusCode < 400 && strings.TrimSpace(rec.Error) == "" {
		return nil
	}

	sanitized := s.sanitizeRecord(rec)
	data, err := json.Marshal(sanitized)
	if err != nil {
		return fmt.Errorf("marshal wire record: %w", err)
	}

	filename := safeSpoolFilename(sanitized.RequestID)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.pruneExpiredLocked()

	if err := s.writeAtomicLocked(filename, data); err != nil {
		return err
	}

	sizeBytes := int64(len(data))
	if existing, ok := s.byID[sanitized.RequestID]; ok {
		old := existing.Value.(*spoolIndexEntry)
		s.totalDiskBytes -= old.summary.SizeBytes
		if s.totalDiskBytes < 0 {
			s.totalDiskBytes = 0
		}
		s.lru.Remove(existing)
		delete(s.byID, sanitized.RequestID)
	}

	s.seq++
	entry := &spoolIndexEntry{
		summary: WireSummary{
			RequestID:  sanitized.RequestID,
			Timestamp:  sanitized.Timestamp,
			Method:     sanitized.Method,
			Path:       sanitized.Path,
			Provider:   sanitized.Provider,
			Model:      sanitized.Model,
			StatusCode: sanitized.StatusCode,
			LatencyMs:  sanitized.LatencyMs,
			Error:      sanitized.Error,
			SizeBytes:  sizeBytes,
		},
		filename: filename,
		seq:      s.seq,
	}

	elem := s.lru.PushFront(entry)
	s.byID[sanitized.RequestID] = elem
	s.totalDiskBytes += sizeBytes

	s.evictOverQuotaLocked(sanitized.RequestID)
	return nil
}

// Get loads the full sanitized WireRecord for requestID from disk.
// Returns ErrRecordNotFound if not found or expired.
func (s *RequestSpool) Get(requestID string) (*WireRecord, error) {
	if s == nil || !s.cfg.Enabled {
		return nil, ErrRecordNotFound
	}
	id := strings.TrimSpace(requestID)
	if id == "" {
		return nil, ErrRecordNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	elem, ok := s.byID[id]
	if !ok {
		return nil, ErrRecordNotFound
	}
	entry := elem.Value.(*spoolIndexEntry)
	if s.isExpiredLocked(entry.summary.Timestamp) {
		s.removeElementLocked(elem)
		return nil, ErrRecordNotFound
	}

	fullPath, err := s.entryPath(entry.filename)
	if err != nil {
		return nil, ErrRecordNotFound
	}
	// #nosec G304 -- fullPath is verified to stay strictly within s.dir and uses a SHA-256 hex filename.
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.removeElementLocked(elem)
			return nil, ErrRecordNotFound
		}
		return nil, fmt.Errorf("read wire record: %w", err)
	}

	var rec WireRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("decode wire record: %w", err)
	}

	// Touch recency in LRU index.
	s.lru.MoveToFront(elem)
	return &rec, nil
}

// List returns lightweight WireSummary records ordered newest-first.
// When statusFilter > 0, only records matching that exact HTTP status code are
// returned. When limit > 0, at most limit records are returned.
func (s *RequestSpool) List(limit int, statusFilter int) []*WireSummary {
	if s == nil || !s.cfg.Enabled {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.pruneExpiredLocked()

	entries := make([]*spoolIndexEntry, 0, len(s.byID))
	for _, elem := range s.byID {
		entry := elem.Value.(*spoolIndexEntry)
		if statusFilter > 0 && entry.summary.StatusCode != statusFilter {
			continue
		}
		entries = append(entries, entry)
	}

	sort.Slice(entries, func(i, j int) bool {
		ti, tj := entries[i].summary.Timestamp, entries[j].summary.Timestamp
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return entries[i].seq > entries[j].seq
	})

	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}

	out := make([]*WireSummary, len(entries))
	for i, e := range entries {
		cp := e.summary
		out[i] = &cp
	}
	return out
}

// Delete removes the spooled capture for requestID from both index and disk.
func (s *RequestSpool) Delete(requestID string) error {
	if s == nil || !s.cfg.Enabled {
		return ErrRecordNotFound
	}
	id := strings.TrimSpace(requestID)
	if id == "" {
		return ErrRecordNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	elem, ok := s.byID[id]
	if !ok {
		return ErrRecordNotFound
	}
	s.removeElementLocked(elem)
	return nil
}

// Clear removes all spooled wire capture files from disk and empties the index.
func (s *RequestSpool) Clear() error {
	if s == nil || !s.cfg.Enabled {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, elem := range s.byID {
		entry := elem.Value.(*spoolIndexEntry)
		if fullPath, err := s.entryPath(entry.filename); err == nil {
			_ = os.Remove(fullPath)
		}
	}
	s.lru.Init()
	s.byID = make(map[string]*list.Element)
	s.totalDiskBytes = 0

	// Clean any orphaned spool JSON or temporary files left in s.dir.
	dirEntries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, de := range dirEntries {
		if de.IsDir() || de.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := de.Name()
		if strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".spool-") {
			if p, pathErr := s.entryPath(name); pathErr == nil {
				_ = os.Remove(p)
			}
		}
	}
	return nil
}

// Prune removes all TTL-expired wire captures immediately and returns how many
// records were evicted.
func (s *RequestSpool) Prune() int {
	if s == nil || !s.cfg.Enabled {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneExpiredLocked()
}

// Stats returns a point-in-time snapshot of spool usage and limits.
func (s *RequestSpool) Stats() SpoolStats {
	if s == nil {
		return SpoolStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return SpoolStats{
		Enabled:      s.cfg.Enabled,
		Entries:      len(s.byID),
		DiskBytes:    s.totalDiskBytes,
		MaxEntries:   s.cfg.MaxEntries,
		MaxDiskBytes: s.cfg.MaxDiskBytes,
		CaptureAll:   s.cfg.CaptureAll,
	}
}

func (s *RequestSpool) sanitizeRecord(rec *WireRecord) WireRecord {
	reqID := strings.TrimSpace(rec.RequestID)
	if reqID == "" {
		reqID = generateSpoolID()
	}
	ts := rec.Timestamp
	if ts.IsZero() {
		ts = s.nowFunc()
	} else {
		ts = ts.UTC()
	}

	reqBody, reqTrunc := sanitizeAndTruncateBody(rec.RequestBody, s.cfg.MaxBodyBytes)
	respBody, respTrunc := sanitizeAndTruncateBody(rec.ResponseBody, s.cfg.MaxBodyBytes)

	return WireRecord{
		RequestID:       reqID,
		Timestamp:       ts,
		Method:          strings.TrimSpace(rec.Method),
		Path:            ScrubSecrets(strings.TrimSpace(rec.Path)),
		Provider:        strings.TrimSpace(rec.Provider),
		Model:           strings.TrimSpace(rec.Model),
		StatusCode:      rec.StatusCode,
		LatencyMs:       rec.LatencyMs,
		RequestHeaders:  RedactHeaders(rec.RequestHeaders),
		RequestBody:     reqBody,
		ResponseHeaders: RedactHeaders(rec.ResponseHeaders),
		ResponseBody:    respBody,
		Error:           ScrubSecrets(rec.Error),
		Truncated:       rec.Truncated || reqTrunc || respTrunc,
	}
}

func (s *RequestSpool) isExpiredLocked(ts time.Time) bool {
	if s.cfg.Retention <= 0 || ts.IsZero() {
		return false
	}
	return s.nowFunc().Sub(ts) > s.cfg.Retention
}

func (s *RequestSpool) pruneExpiredLocked() int {
	pruned := 0
	for elem := s.lru.Back(); elem != nil; {
		prev := elem.Prev()
		entry := elem.Value.(*spoolIndexEntry)
		if s.isExpiredLocked(entry.summary.Timestamp) {
			s.removeElementLocked(elem)
			pruned++
		}
		elem = prev
	}
	return pruned
}

func (s *RequestSpool) evictOverQuotaLocked(keepID string) {
	for elem := s.lru.Back(); elem != nil; {
		overCount := len(s.byID) > s.cfg.MaxEntries
		overBytes := s.totalDiskBytes > s.cfg.MaxDiskBytes
		if !overCount && !overBytes {
			break
		}
		prev := elem.Prev()
		entry := elem.Value.(*spoolIndexEntry)
		if entry.summary.RequestID == keepID && len(s.byID) == 1 {
			break
		}
		s.removeElementLocked(elem)
		elem = prev
	}
}

func (s *RequestSpool) removeElementLocked(elem *list.Element) {
	entry := elem.Value.(*spoolIndexEntry)
	s.lru.Remove(elem)
	delete(s.byID, entry.summary.RequestID)
	s.totalDiskBytes -= entry.summary.SizeBytes
	if s.totalDiskBytes < 0 {
		s.totalDiskBytes = 0
	}
	if fullPath, err := s.entryPath(entry.filename); err == nil {
		_ = os.Remove(fullPath)
	}
}

func (s *RequestSpool) entryPath(filename string) (string, error) {
	if filename == "" || strings.ContainsAny(filename, `/\`) || filename == "." || filename == ".." {
		return "", errors.New("invalid spool filename")
	}
	joined := filepath.Join(s.dir, filename)
	if filepath.Dir(joined) != s.dir {
		return "", errors.New("spool path escaped base directory")
	}
	return joined, nil
}

func (s *RequestSpool) writeAtomicLocked(filename string, data []byte) error {
	finalPath, err := s.entryPath(filename)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".spool-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp spool file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(spoolFilePerm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp spool file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp spool file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp spool file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp spool file: %w", err)
	}
	if err := os.Rename(tmpName, finalPath); err != nil {
		return fmt.Errorf("atomic rename spool file: %w", err)
	}
	cleanup = false
	return nil
}

func (s *RequestSpool) loadExistingLocked() error {
	dirEntries, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("read spool dir: %w", err)
	}

	type loadedItem struct {
		summary  WireSummary
		filename string
	}
	var items []loadedItem

	for _, de := range dirEntries {
		if de.IsDir() || de.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := de.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		fullPath, pathErr := s.entryPath(name)
		if pathErr != nil {
			continue
		}
		// #nosec G304 -- fullPath is strictly confined to s.dir and non-symlink .json entries.
		raw, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			continue
		}
		var rec WireRecord
		if unmarshalErr := json.Unmarshal(raw, &rec); unmarshalErr != nil || strings.TrimSpace(rec.RequestID) == "" {
			continue
		}
		if s.isExpiredLocked(rec.Timestamp) {
			_ = os.Remove(fullPath)
			continue
		}
		items = append(items, loadedItem{
			summary: WireSummary{
				RequestID:  rec.RequestID,
				Timestamp:  rec.Timestamp.UTC(),
				Method:     rec.Method,
				Path:       rec.Path,
				Provider:   rec.Provider,
				Model:      rec.Model,
				StatusCode: rec.StatusCode,
				LatencyMs:  rec.LatencyMs,
				Error:      rec.Error,
				SizeBytes:  int64(len(raw)),
			},
			filename: name,
		})
	}

	// Insert oldest-first into PushFront so newest sit at the front of the LRU.
	sort.Slice(items, func(i, j int) bool {
		return items[i].summary.Timestamp.Before(items[j].summary.Timestamp)
	})
	for _, it := range items {
		s.seq++
		entry := &spoolIndexEntry{
			summary:  it.summary,
			filename: it.filename,
			seq:      s.seq,
		}
		elem := s.lru.PushFront(entry)
		s.byID[it.summary.RequestID] = elem
		s.totalDiskBytes += it.summary.SizeBytes
	}

	s.evictOverQuotaLocked("")
	return nil
}

func safeSpoolFilename(requestID string) string {
	sum := sha256.Sum256([]byte(requestID))
	return hex.EncodeToString(sum[:]) + ".json"
}

func generateSpoolID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req_%d", time.Now().UnixNano())
	}
	return "req_" + hex.EncodeToString(b[:])
}
