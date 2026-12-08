package protocol

import (
	"container/list"
	"crypto/subtle"
	"strings"
	"sync"
	"time"

	"github.com/yanolja/ogem/openai"
)

const (
	// DefaultResponseStoreCapacity is the maximum number of entries retained in
	// each bounded ring/FIFO partition (responses and generations independently).
	DefaultResponseStoreCapacity = 10_000

	// DefaultResponseStoreTTL is the default retention lifetime for stored
	// responses and generation attribution records.
	DefaultResponseStoreTTL = 24 * time.Hour
)

// StoredResponse retains an OpenAI Responses API payload alongside the
// reconstructed turn history needed for previous_response_id continuation.
type StoredResponse struct {
	Response  *ResponsesResponse `json:"response"`
	Messages  []openai.Message   `json:"messages,omitempty"`
	OwnerID   string             `json:"owner_id,omitempty"`
	CreatedAt time.Time          `json:"created_at"`
}

// GenerationRecord retains per-request provider attribution, token breakdown,
// latency, and USD cost metadata for OpenRouter GET /v1/generation?id=... lookups.
type GenerationRecord struct {
	ID               string    `json:"id"`
	OwnerID          string    `json:"owner_id,omitempty"`
	Provider         string    `json:"provider"`
	Region           string    `json:"region"`
	Model            string    `json:"model"`
	PromptTokens     int32     `json:"prompt_tokens"`
	CompletionTokens int32     `json:"completion_tokens"`
	CachedTokens     int32     `json:"cached_tokens,omitempty"`
	ReasoningTokens  int32     `json:"reasoning_tokens,omitempty"`
	TotalCostUSD     float64   `json:"total_cost_usd"`
	LatencyMs        int64     `json:"latency_ms"`
	OverheadUs       int64     `json:"overhead_us"`
	CacheStatus      string    `json:"cache_status,omitempty"`
	Hedged           bool      `json:"hedged,omitempty"`
	Streamed         bool      `json:"streamed,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

type storedResponseEntry struct {
	id   string
	rec  StoredResponse
	elem *list.Element
}

type generationEntry struct {
	id   string
	rec  GenerationRecord
	elem *list.Element
}

// ResponseStore is a bounded, tenant-isolated, thread-safe in-memory store for
// stateful OpenAI Responses API records and OpenRouter generation attribution.
// Zero value is fail-safe and lazily initializes with default capacity and TTL.
type ResponseStore struct {
	mu          sync.RWMutex
	maxEntries  int
	ttl         time.Duration
	nowFn       func() time.Time
	responses   map[string]*storedResponseEntry
	respOrder   *list.List
	generations map[string]*generationEntry
	genOrder    *list.List
}

// NewResponseStore constructs a bounded ResponseStore with FIFO eviction and
// TTL expiration. Non-positive maxEntries or ttl fall back to safe defaults.
func NewResponseStore(maxEntries int, ttl time.Duration) *ResponseStore {
	if maxEntries <= 0 {
		maxEntries = DefaultResponseStoreCapacity
	}
	if ttl <= 0 {
		ttl = DefaultResponseStoreTTL
	}
	return &ResponseStore{
		maxEntries:  maxEntries,
		ttl:         ttl,
		nowFn:       time.Now,
		responses:   make(map[string]*storedResponseEntry),
		respOrder:   list.New(),
		generations: make(map[string]*generationEntry),
		genOrder:    list.New(),
	}
}

func (s *ResponseStore) ensureInitializedLocked() {
	if s.maxEntries <= 0 {
		s.maxEntries = DefaultResponseStoreCapacity
	}
	if s.ttl <= 0 {
		s.ttl = DefaultResponseStoreTTL
	}
	if s.nowFn == nil {
		s.nowFn = time.Now
	}
	if s.responses == nil {
		s.responses = make(map[string]*storedResponseEntry)
	}
	if s.respOrder == nil {
		s.respOrder = list.New()
	}
	if s.generations == nil {
		s.generations = make(map[string]*generationEntry)
	}
	if s.genOrder == nil {
		s.genOrder = list.New()
	}
}

func (s *ResponseStore) nowLocked() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *ResponseStore) effectiveTTLLocked() time.Duration {
	if s.ttl > 0 {
		return s.ttl
	}
	return DefaultResponseStoreTTL
}

func (s *ResponseStore) isExpiredLocked(createdAt, now time.Time) bool {
	return now.Sub(createdAt) >= s.effectiveTTLLocked()
}

// ownerAuthorized enforces fail-closed tenant isolation: non-master callers may
// only access records explicitly owned by their non-empty callerOwnerID.
func ownerAuthorized(recordOwnerID, callerOwnerID string, isMaster bool) bool {
	if isMaster {
		return true
	}
	if callerOwnerID == "" || recordOwnerID == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(recordOwnerID), []byte(callerOwnerID)) == 1
}

// SaveResponse stores a deep copy of rec under rec.Response.ID, evicting
// expired or oldest FIFO entries when capacity is reached.
func (s *ResponseStore) SaveResponse(rec StoredResponse) {
	if s == nil || rec.Response == nil {
		return
	}
	id := strings.TrimSpace(rec.Response.ID)
	if id == "" {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureInitializedLocked()

	now := s.nowLocked()
	s.evictExpiredResponsesLocked(now)

	stored := cloneStoredResponse(rec)
	stored.Response.ID = id
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}

	if existing, ok := s.responses[id]; ok {
		s.respOrder.Remove(existing.elem)
		delete(s.responses, id)
	}

	for len(s.responses) >= s.maxEntries {
		front := s.respOrder.Front()
		if front == nil {
			break
		}
		oldestID, _ := front.Value.(string)
		s.respOrder.Remove(front)
		delete(s.responses, oldestID)
	}

	elem := s.respOrder.PushBack(id)
	s.responses[id] = &storedResponseEntry{
		id:   id,
		rec:  stored,
		elem: elem,
	}
}

func (s *ResponseStore) evictExpiredResponsesLocked(now time.Time) {
	for front := s.respOrder.Front(); front != nil; {
		next := front.Next()
		id, _ := front.Value.(string)
		entry, ok := s.responses[id]
		if !ok {
			s.respOrder.Remove(front)
			front = next
			continue
		}
		if !s.isExpiredLocked(entry.rec.CreatedAt, now) {
			break
		}
		s.respOrder.Remove(front)
		delete(s.responses, id)
		front = next
	}
}

// GetResponse returns a deep copy of the stored response if it exists, has not
// expired, and passes strict tenant authorization.
func (s *ResponseStore) GetResponse(id, callerOwnerID string, isMaster bool) (*StoredResponse, bool) {
	if s == nil {
		return nil, false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(s.responses) == 0 {
		return nil, false
	}
	entry, ok := s.responses[id]
	if !ok {
		return nil, false
	}
	if s.isExpiredLocked(entry.rec.CreatedAt, s.nowLocked()) {
		return nil, false
	}
	if !ownerAuthorized(entry.rec.OwnerID, callerOwnerID, isMaster) {
		return nil, false
	}

	cp := cloneStoredResponse(entry.rec)
	return &cp, true
}

// DeleteResponse removes the response identified by id only when it exists, has
// not expired, and passes strict tenant authorization.
func (s *ResponseStore) DeleteResponse(id, callerOwnerID string, isMaster bool) bool {
	if s == nil {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.responses) == 0 {
		return false
	}
	entry, ok := s.responses[id]
	if !ok {
		return false
	}
	if s.isExpiredLocked(entry.rec.CreatedAt, s.nowLocked()) {
		s.respOrder.Remove(entry.elem)
		delete(s.responses, id)
		return false
	}
	if !ownerAuthorized(entry.rec.OwnerID, callerOwnerID, isMaster) {
		return false
	}

	s.respOrder.Remove(entry.elem)
	delete(s.responses, id)
	return true
}

// SaveGeneration stores rec under rec.ID, evicting expired or oldest FIFO
// entries when capacity is reached.
func (s *ResponseStore) SaveGeneration(rec GenerationRecord) {
	if s == nil {
		return
	}
	id := strings.TrimSpace(rec.ID)
	if id == "" {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureInitializedLocked()

	now := s.nowLocked()
	s.evictExpiredGenerationsLocked(now)

	stored := rec
	stored.ID = id
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}

	if existing, ok := s.generations[id]; ok {
		s.genOrder.Remove(existing.elem)
		delete(s.generations, id)
	}

	for len(s.generations) >= s.maxEntries {
		front := s.genOrder.Front()
		if front == nil {
			break
		}
		oldestID, _ := front.Value.(string)
		s.genOrder.Remove(front)
		delete(s.generations, oldestID)
	}

	elem := s.genOrder.PushBack(id)
	s.generations[id] = &generationEntry{
		id:   id,
		rec:  stored,
		elem: elem,
	}
}

func (s *ResponseStore) evictExpiredGenerationsLocked(now time.Time) {
	for front := s.genOrder.Front(); front != nil; {
		next := front.Next()
		id, _ := front.Value.(string)
		entry, ok := s.generations[id]
		if !ok {
			s.genOrder.Remove(front)
			front = next
			continue
		}
		if !s.isExpiredLocked(entry.rec.CreatedAt, now) {
			break
		}
		s.genOrder.Remove(front)
		delete(s.generations, id)
		front = next
	}
}

// GetGeneration returns a copy of the stored generation attribution record if
// it exists, has not expired, and passes strict tenant authorization.
func (s *ResponseStore) GetGeneration(id, callerOwnerID string, isMaster bool) (*GenerationRecord, bool) {
	if s == nil {
		return nil, false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(s.generations) == 0 {
		return nil, false
	}
	entry, ok := s.generations[id]
	if !ok {
		return nil, false
	}
	if s.isExpiredLocked(entry.rec.CreatedAt, s.nowLocked()) {
		return nil, false
	}
	if !ownerAuthorized(entry.rec.OwnerID, callerOwnerID, isMaster) {
		return nil, false
	}

	cp := entry.rec
	return &cp, true
}

func cloneStoredResponse(src StoredResponse) StoredResponse {
	return StoredResponse{
		Response:  cloneResponsesResponse(src.Response),
		Messages:  cloneMessages(src.Messages),
		OwnerID:   src.OwnerID,
		CreatedAt: src.CreatedAt,
	}
}

func cloneResponsesResponse(src *ResponsesResponse) *ResponsesResponse {
	if src == nil {
		return nil
	}
	cp := &ResponsesResponse{
		ID:         src.ID,
		Object:     src.Object,
		CreatedAt:  src.CreatedAt,
		Status:     src.Status,
		Model:      src.Model,
		OutputText: src.OutputText,
	}
	if src.Output != nil {
		cp.Output = make([]ResponseOutputItem, len(src.Output))
		for i, item := range src.Output {
			ic := ResponseOutputItem{
				Type:      item.Type,
				ID:        item.ID,
				Status:    item.Status,
				Role:      item.Role,
				CallID:    item.CallID,
				Name:      item.Name,
				Arguments: item.Arguments,
			}
			if item.Content != nil {
				ic.Content = cloneOutputContents(item.Content)
			}
			if item.Summary != nil {
				ic.Summary = cloneOutputContents(item.Summary)
			}
			cp.Output[i] = ic
		}
	}
	if src.Usage != nil {
		u := &ResponseUsage{
			InputTokens:  src.Usage.InputTokens,
			OutputTokens: src.Usage.OutputTokens,
			TotalTokens:  src.Usage.TotalTokens,
		}
		if src.Usage.InputTokensDetails != nil {
			d := *src.Usage.InputTokensDetails
			u.InputTokensDetails = &d
		}
		if src.Usage.OutputTokensDetails != nil {
			d := *src.Usage.OutputTokensDetails
			u.OutputTokensDetails = &d
		}
		cp.Usage = u
	}
	if src.Metadata != nil {
		cp.Metadata = make(map[string]string, len(src.Metadata))
		for k, v := range src.Metadata {
			cp.Metadata[k] = v
		}
	}
	return cp
}

func cloneOutputContents(src []ResponseOutputContent) []ResponseOutputContent {
	cp := make([]ResponseOutputContent, len(src))
	for i, c := range src {
		cc := ResponseOutputContent{
			Type: c.Type,
			Text: c.Text,
		}
		if c.Annotations != nil {
			cc.Annotations = make([]any, len(c.Annotations))
			copy(cc.Annotations, c.Annotations)
		}
		cp[i] = cc
	}
	return cp
}
