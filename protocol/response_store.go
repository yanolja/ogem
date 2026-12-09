package protocol

import (
	"container/list"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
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

	// DefaultMaxBytesPerOwner caps memory retained by a single owner/tenant in
	// an in-memory ResponseStore (8 MiB).
	DefaultMaxBytesPerOwner int64 = 8 << 20

	// DefaultMaxTotalBytes caps total memory retained across all owners in an
	// in-memory ResponseStore (64 MiB).
	DefaultMaxTotalBytes int64 = 64 << 20

	// DefaultMaxHistoryDepth bounds the maximum parent_response_id chain depth
	// traversed by GetConversationHistory.
	DefaultMaxHistoryDepth = 128

	defaultStateStoreOpTimeout = 5 * time.Second
	stateStoreRespKeyPrefix    = "ogem:v1:resp:"
	stateStoreGenKeyPrefix     = "ogem:v1:gen:"
	storedEntryBaseOverhead    = 256
)

var (
	// ErrResponseNotFound indicates a stored response or ancestor in its parent
	// chain does not exist, has expired, or is not authorized for the caller.
	ErrResponseNotFound = errors.New("response not found")

	// ErrHistoryCycleDetected indicates a stored response parent chain contains a cycle.
	ErrHistoryCycleDetected = errors.New("response parent chain contains a cycle")

	// ErrHistoryDepthExceeded indicates a stored response parent chain exceeds
	// the configured maximum traversal depth.
	ErrHistoryDepthExceeded = errors.New("response parent chain exceeds maximum depth")
)

// ResponseStorage defines the minimal storage contract for stateful OpenAI
// Responses API records and OpenRouter generation attribution records. Both
// in-memory *ResponseStore and shared KV-backed *StateResponseStore implement it.
type ResponseStorage interface {
	SaveResponse(rec StoredResponse)
	GetResponse(id, callerOwnerID string, isMaster bool) (*StoredResponse, bool)
	DeleteResponse(id, callerOwnerID string, isMaster bool) bool
	GetConversationHistory(id, callerOwnerID string, isMaster bool) ([]openai.Message, error)
	SaveGeneration(rec GenerationRecord)
	GetGeneration(id, callerOwnerID string, isMaster bool) (*GenerationRecord, bool)
}

// KVStore is the minimal key-value persistence interface satisfied by
// *state.ValkeyManager and *state.MemoryManager.
type KVStore interface {
	SaveCache(ctx context.Context, key string, value []byte, duration time.Duration) error
	LoadCache(ctx context.Context, key string) ([]byte, error)
}

// StoredResponse retains an OpenAI Responses API payload alongside either
// per-turn delta storage (ParentResponseID + TurnMessages, O(N) total memory)
// or a legacy full snapshot (Messages), plus optional raw turn input items for
// GET /v1/responses/{id}/input_items.
type StoredResponse struct {
	Response         *ResponsesResponse `json:"response"`
	ParentResponseID string             `json:"parent_response_id,omitempty"`
	TurnMessages     []openai.Message   `json:"turn_messages,omitempty"`
	Messages         []openai.Message   `json:"messages,omitempty"`
	RawInputItems    []json.RawMessage  `json:"raw_input_items,omitempty"`
	OwnerID          string             `json:"owner_id,omitempty"`
	CreatedAt        time.Time          `json:"created_at"`
}

// GenerationRecord retains per-request provider attribution, token breakdown,
// latency, and USD cost metadata for OpenRouter GET /v1/generation?id=... lookups.
type GenerationRecord struct {
	ID                     string    `json:"id"`
	OwnerID                string    `json:"owner_id,omitempty"`
	Provider               string    `json:"provider"`
	Region                 string    `json:"region"`
	Model                  string    `json:"model"`
	PromptTokens           int32     `json:"prompt_tokens"`
	CompletionTokens       int32     `json:"completion_tokens"`
	NativeTokensPrompt     int32     `json:"native_tokens_prompt,omitempty"`
	NativeTokensCompletion int32     `json:"native_tokens_completion,omitempty"`
	CachedTokens           int32     `json:"cached_tokens,omitempty"`
	ReasoningTokens        int32     `json:"reasoning_tokens,omitempty"`
	TotalCostUSD           float64   `json:"total_cost_usd"`
	Usage                  float64   `json:"usage,omitempty"`
	LatencyMs              int64     `json:"latency_ms"`
	OverheadUs             int64     `json:"overhead_us"`
	CacheStatus            string    `json:"cache_status,omitempty"`
	FinishReason           string    `json:"finish_reason,omitempty"`
	HTTPReferer            string    `json:"http_referer,omitempty"`
	AppTitle               string    `json:"app_title,omitempty"`
	Cancelled              bool      `json:"cancelled,omitempty"`
	IsBYOK                 bool      `json:"is_byok,omitempty"`
	Hedged                 bool      `json:"hedged,omitempty"`
	Streamed               bool      `json:"streamed,omitempty"`
	CreatedAt              time.Time `json:"created_at"`
}

// OpenRouterGenerationEnvelope wraps generation metadata in OpenRouter's
// public GET /v1/generation response envelope ({"data": {...}}).
type OpenRouterGenerationEnvelope struct {
	Data OpenRouterGenerationData `json:"data"`
}

// OpenRouterGenerationData maps a GenerationRecord strictly to OpenRouter's
// public wire contract without ever exposing internal tenant ownership.
type OpenRouterGenerationData struct {
	ID                     string  `json:"id"`
	Model                  string  `json:"model"`
	ProviderName           string  `json:"provider_name"`
	TokensPrompt           int32   `json:"tokens_prompt"`
	TokensCompletion       int32   `json:"tokens_completion"`
	NativeTokensPrompt     int32   `json:"native_tokens_prompt,omitempty"`
	NativeTokensCompletion int32   `json:"native_tokens_completion,omitempty"`
	NativeTokensCached     int32   `json:"native_tokens_cached,omitempty"`
	NativeTokensReasoning  int32   `json:"native_tokens_reasoning,omitempty"`
	TotalCost              float64 `json:"total_cost"`
	Usage                  float64 `json:"usage,omitempty"`
	FinishReason           string  `json:"finish_reason,omitempty"`
	HTTPReferer            string  `json:"http_referer,omitempty"`
	AppTitle               string  `json:"app_title,omitempty"`
	Cancelled              bool    `json:"cancelled,omitempty"`
	IsBYOK                 bool    `json:"is_byok,omitempty"`
	Latency                int64   `json:"latency"`
	GenerationTime         int64   `json:"generation_time"`
	Streamed               bool    `json:"streamed"`
	CreatedAt              string  `json:"created_at"`
}

// ToOpenRouterGeneration maps rec into the public OpenRouter generation
// envelope, strictly excluding OwnerID and internal routing metadata.
func ToOpenRouterGeneration(rec *GenerationRecord) OpenRouterGenerationEnvelope {
	if rec == nil {
		return OpenRouterGenerationEnvelope{}
	}
	createdAt := ""
	if !rec.CreatedAt.IsZero() {
		createdAt = rec.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	nativePrompt := rec.NativeTokensPrompt
	if nativePrompt == 0 && rec.PromptTokens > 0 {
		nativePrompt = rec.PromptTokens
	}
	nativeCompletion := rec.NativeTokensCompletion
	if nativeCompletion == 0 && rec.CompletionTokens > 0 {
		nativeCompletion = rec.CompletionTokens
	}
	usageCost := rec.Usage
	if usageCost == 0 && rec.TotalCostUSD > 0 {
		usageCost = rec.TotalCostUSD
	}
	return OpenRouterGenerationEnvelope{
		Data: OpenRouterGenerationData{
			ID:                     rec.ID,
			Model:                  rec.Model,
			ProviderName:           rec.Provider,
			TokensPrompt:           rec.PromptTokens,
			TokensCompletion:       rec.CompletionTokens,
			NativeTokensPrompt:     nativePrompt,
			NativeTokensCompletion: nativeCompletion,
			NativeTokensCached:     rec.CachedTokens,
			NativeTokensReasoning:  rec.ReasoningTokens,
			TotalCost:              rec.TotalCostUSD,
			Usage:                  usageCost,
			FinishReason:           rec.FinishReason,
			HTTPReferer:            rec.HTTPReferer,
			AppTitle:               rec.AppTitle,
			Cancelled:              rec.Cancelled,
			IsBYOK:                 rec.IsBYOK,
			Latency:                rec.LatencyMs,
			GenerationTime:         rec.LatencyMs,
			Streamed:               rec.Streamed,
			CreatedAt:              createdAt,
		},
	}
}

// ResponseStoreConfig configures entry counts, TTL, per-owner and global byte
// memory caps, and maximum parent-chain traversal depth for ResponseStore.
// Non-positive values fall back to safe production defaults.
type ResponseStoreConfig struct {
	MaxEntries       int
	TTL              time.Duration
	MaxBytesPerOwner int64
	MaxTotalBytes    int64
	MaxHistoryDepth  int
}

type storedResponseEntry struct {
	id        string
	rec       StoredResponse
	sizeBytes int64
	elem      *list.Element
	ownerElem *list.Element
}

type generationEntry struct {
	id        string
	rec       GenerationRecord
	sizeBytes int64
	elem      *list.Element
	ownerElem *list.Element
}

// ResponseStore is a bounded, memory-capped, tenant-isolated, thread-safe
// in-memory store for stateful OpenAI Responses API records and OpenRouter
// generation attribution. Zero value is fail-safe and lazily initializes with
// default capacity, byte caps, and TTL.
type ResponseStore struct {
	mu               sync.RWMutex
	maxEntries       int
	ttl              time.Duration
	maxBytesPerOwner int64
	maxTotalBytes    int64
	maxHistoryDepth  int
	nowFn            func() time.Time

	responses      map[string]*storedResponseEntry
	respOrder      *list.List
	ownerRespOrder map[string]*list.List

	generations   map[string]*generationEntry
	genOrder      *list.List
	ownerGenOrder map[string]*list.List

	ownerBytes map[string]int64
	totalBytes int64
}

var (
	_ ResponseStorage = (*ResponseStore)(nil)
	_ ResponseStorage = (*StateResponseStore)(nil)
)

// NewResponseStore constructs a bounded ResponseStore with FIFO eviction,
// default byte caps (8 MiB/owner, 64 MiB global), and TTL expiration.
// Non-positive maxEntries or ttl fall back to safe defaults.
func NewResponseStore(maxEntries int, ttl time.Duration) *ResponseStore {
	return NewResponseStoreWithConfig(ResponseStoreConfig{
		MaxEntries: maxEntries,
		TTL:        ttl,
	})
}

// NewResponseStoreWithConfig constructs a bounded ResponseStore with explicit
// capacity, memory cap, depth limit, and TTL settings.
func NewResponseStoreWithConfig(cfg ResponseStoreConfig) *ResponseStore {
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = DefaultResponseStoreCapacity
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultResponseStoreTTL
	}
	if cfg.MaxBytesPerOwner <= 0 {
		cfg.MaxBytesPerOwner = DefaultMaxBytesPerOwner
	}
	if cfg.MaxTotalBytes <= 0 {
		cfg.MaxTotalBytes = DefaultMaxTotalBytes
	}
	if cfg.MaxHistoryDepth <= 0 {
		cfg.MaxHistoryDepth = DefaultMaxHistoryDepth
	}
	return &ResponseStore{
		maxEntries:       cfg.MaxEntries,
		ttl:              cfg.TTL,
		maxBytesPerOwner: cfg.MaxBytesPerOwner,
		maxTotalBytes:    cfg.MaxTotalBytes,
		maxHistoryDepth:  cfg.MaxHistoryDepth,
		nowFn:            time.Now,
		responses:        make(map[string]*storedResponseEntry),
		respOrder:        list.New(),
		ownerRespOrder:   make(map[string]*list.List),
		generations:      make(map[string]*generationEntry),
		genOrder:         list.New(),
		ownerGenOrder:    make(map[string]*list.List),
		ownerBytes:       make(map[string]int64),
	}
}

func (s *ResponseStore) ensureInitializedLocked() {
	if s.maxEntries <= 0 {
		s.maxEntries = DefaultResponseStoreCapacity
	}
	if s.ttl <= 0 {
		s.ttl = DefaultResponseStoreTTL
	}
	if s.maxBytesPerOwner <= 0 {
		s.maxBytesPerOwner = DefaultMaxBytesPerOwner
	}
	if s.maxTotalBytes <= 0 {
		s.maxTotalBytes = DefaultMaxTotalBytes
	}
	if s.maxHistoryDepth <= 0 {
		s.maxHistoryDepth = DefaultMaxHistoryDepth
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
	if s.ownerRespOrder == nil {
		s.ownerRespOrder = make(map[string]*list.List)
	}
	if s.generations == nil {
		s.generations = make(map[string]*generationEntry)
	}
	if s.genOrder == nil {
		s.genOrder = list.New()
	}
	if s.ownerGenOrder == nil {
		s.ownerGenOrder = make(map[string]*list.List)
	}
	if s.ownerBytes == nil {
		s.ownerBytes = make(map[string]int64)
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

func (s *ResponseStore) effectiveMaxHistoryDepthLocked() int {
	if s.maxHistoryDepth > 0 {
		return s.maxHistoryDepth
	}
	return DefaultMaxHistoryDepth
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

func (s *ResponseStore) deductBytesLocked(owner string, sizeBytes int64) {
	if sizeBytes <= 0 {
		return
	}
	s.totalBytes -= sizeBytes
	if s.totalBytes < 0 {
		s.totalBytes = 0
	}
	remaining := s.ownerBytes[owner] - sizeBytes
	if remaining <= 0 {
		delete(s.ownerBytes, owner)
	} else {
		s.ownerBytes[owner] = remaining
	}
}

func (s *ResponseStore) removeResponseEntryLocked(entry *storedResponseEntry) {
	if entry == nil {
		return
	}
	if entry.elem != nil && s.respOrder != nil {
		s.respOrder.Remove(entry.elem)
	}
	if ownerList, ok := s.ownerRespOrder[entry.rec.OwnerID]; ok && entry.ownerElem != nil {
		ownerList.Remove(entry.ownerElem)
		if ownerList.Len() == 0 {
			delete(s.ownerRespOrder, entry.rec.OwnerID)
		}
	}
	delete(s.responses, entry.id)
	s.deductBytesLocked(entry.rec.OwnerID, entry.sizeBytes)
}

func (s *ResponseStore) removeGenerationEntryLocked(entry *generationEntry) {
	if entry == nil {
		return
	}
	if entry.elem != nil && s.genOrder != nil {
		s.genOrder.Remove(entry.elem)
	}
	if ownerList, ok := s.ownerGenOrder[entry.rec.OwnerID]; ok && entry.ownerElem != nil {
		ownerList.Remove(entry.ownerElem)
		if ownerList.Len() == 0 {
			delete(s.ownerGenOrder, entry.rec.OwnerID)
		}
	}
	delete(s.generations, entry.id)
	s.deductBytesLocked(entry.rec.OwnerID, entry.sizeBytes)
}

func (s *ResponseStore) evictOldestForOwnerLocked(owner string) bool {
	if ownerList, ok := s.ownerRespOrder[owner]; ok {
		if front := ownerList.Front(); front != nil {
			id, _ := front.Value.(string)
			if entry, exists := s.responses[id]; exists {
				s.removeResponseEntryLocked(entry)
				return true
			}
			ownerList.Remove(front)
			return true
		}
	}
	if ownerList, ok := s.ownerGenOrder[owner]; ok {
		if front := ownerList.Front(); front != nil {
			id, _ := front.Value.(string)
			if entry, exists := s.generations[id]; exists {
				s.removeGenerationEntryLocked(entry)
				return true
			}
			ownerList.Remove(front)
			return true
		}
	}
	return false
}

func (s *ResponseStore) evictOldestGlobalLocked(preferResponses bool) bool {
	evictResp := func() bool {
		if front := s.respOrder.Front(); front != nil {
			id, _ := front.Value.(string)
			if entry, ok := s.responses[id]; ok {
				s.removeResponseEntryLocked(entry)
				return true
			}
			s.respOrder.Remove(front)
			return true
		}
		return false
	}
	evictGen := func() bool {
		if front := s.genOrder.Front(); front != nil {
			id, _ := front.Value.(string)
			if entry, ok := s.generations[id]; ok {
				s.removeGenerationEntryLocked(entry)
				return true
			}
			s.genOrder.Remove(front)
			return true
		}
		return false
	}
	if preferResponses {
		return evictResp() || evictGen()
	}
	return evictGen() || evictResp()
}

// SaveResponse stores a deep copy of rec under rec.Response.ID, evicting
// expired or oldest FIFO entries when entry count, per-owner byte cap, or
// global byte cap is reached. Records larger than MaxBytesPerOwner or
// MaxTotalBytes are rejected fail-safely so a single payload cannot OOM or
// wipe other tenants' entries.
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
	s.evictExpiredGenerationsLocked(now)

	stored := cloneStoredResponse(rec)
	stored.Response.ID = id
	stored.ParentResponseID = strings.TrimSpace(stored.ParentResponseID)
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}

	sizeBytes := estimateStoredResponseBytes(stored)
	if sizeBytes > s.maxBytesPerOwner || sizeBytes > s.maxTotalBytes {
		return
	}

	if existing, ok := s.responses[id]; ok {
		s.removeResponseEntryLocked(existing)
	}

	for s.ownerBytes[stored.OwnerID]+sizeBytes > s.maxBytesPerOwner {
		if !s.evictOldestForOwnerLocked(stored.OwnerID) {
			break
		}
	}

	for len(s.responses) >= s.maxEntries {
		front := s.respOrder.Front()
		if front == nil {
			break
		}
		oldestID, _ := front.Value.(string)
		if entry, ok := s.responses[oldestID]; ok {
			s.removeResponseEntryLocked(entry)
		} else {
			s.respOrder.Remove(front)
		}
	}

	for s.totalBytes+sizeBytes > s.maxTotalBytes {
		if !s.evictOldestGlobalLocked(true) {
			break
		}
	}

	elem := s.respOrder.PushBack(id)
	ownerList, ok := s.ownerRespOrder[stored.OwnerID]
	if !ok {
		ownerList = list.New()
		s.ownerRespOrder[stored.OwnerID] = ownerList
	}
	ownerElem := ownerList.PushBack(id)

	s.responses[id] = &storedResponseEntry{
		id:        id,
		rec:       stored,
		sizeBytes: sizeBytes,
		elem:      elem,
		ownerElem: ownerElem,
	}
	s.ownerBytes[stored.OwnerID] += sizeBytes
	s.totalBytes += sizeBytes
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
		s.removeResponseEntryLocked(entry)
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

// GetConversationHistory reconstructs the chronological message history for id
// by walking its ParentResponseID delta chain (or returning a legacy snapshot
// when Messages was persisted directly). It enforces strict tenant
// authorization on every hop, cycle protection, and a bounded traversal depth.
func (s *ResponseStore) GetConversationHistory(id, callerOwnerID string, isMaster bool) ([]openai.Message, error) {
	if s == nil {
		return nil, ErrResponseNotFound
	}
	curID := strings.TrimSpace(id)
	if curID == "" {
		return nil, ErrResponseNotFound
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(s.responses) == 0 {
		return nil, ErrResponseNotFound
	}

	now := s.nowLocked()
	maxDepth := s.effectiveMaxHistoryDepthLocked()
	return walkHistoryChain(curID, maxDepth, func(respID string) (*StoredResponse, bool) {
		entry, ok := s.responses[respID]
		if !ok {
			return nil, false
		}
		if s.isExpiredLocked(entry.rec.CreatedAt, now) {
			return nil, false
		}
		if !ownerAuthorized(entry.rec.OwnerID, callerOwnerID, isMaster) {
			return nil, false
		}
		return &entry.rec, true
	})
}

func walkHistoryChain(startID string, maxDepth int, lookup func(id string) (*StoredResponse, bool)) ([]openai.Message, error) {
	if maxDepth <= 0 {
		maxDepth = DefaultMaxHistoryDepth
	}
	visited := make(map[string]struct{}, 8)
	var reversedTurns [][]openai.Message

	curID := strings.TrimSpace(startID)
	depth := 0
	for curID != "" {
		if _, seen := visited[curID]; seen {
			return nil, ErrHistoryCycleDetected
		}
		if depth >= maxDepth {
			return nil, ErrHistoryDepthExceeded
		}
		visited[curID] = struct{}{}
		depth++

		rec, ok := lookup(curID)
		if !ok || rec == nil {
			return nil, ErrResponseNotFound
		}

		if len(rec.TurnMessages) > 0 {
			reversedTurns = append(reversedTurns, rec.TurnMessages)
			curID = strings.TrimSpace(rec.ParentResponseID)
			continue
		}
		if len(rec.Messages) > 0 {
			reversedTurns = append(reversedTurns, rec.Messages)
			break
		}
		curID = strings.TrimSpace(rec.ParentResponseID)
	}

	totalMsgs := 0
	for _, turn := range reversedTurns {
		totalMsgs += len(turn)
	}
	out := make([]openai.Message, 0, totalMsgs)
	for i := len(reversedTurns) - 1; i >= 0; i-- {
		for _, msg := range reversedTurns[i] {
			out = append(out, cloneMessage(msg))
		}
	}
	return out, nil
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
		s.removeResponseEntryLocked(entry)
		return false
	}
	if !ownerAuthorized(entry.rec.OwnerID, callerOwnerID, isMaster) {
		return false
	}

	s.removeResponseEntryLocked(entry)
	return true
}

// SaveGeneration stores rec under rec.ID, evicting expired or oldest FIFO
// entries when entry count, per-owner byte cap, or global byte cap is reached.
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
	s.evictExpiredResponsesLocked(now)

	stored := rec
	stored.ID = id
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}

	sizeBytes := estimateGenerationRecordBytes(stored)
	if sizeBytes > s.maxBytesPerOwner || sizeBytes > s.maxTotalBytes {
		return
	}

	if existing, ok := s.generations[id]; ok {
		s.removeGenerationEntryLocked(existing)
	}

	for s.ownerBytes[stored.OwnerID]+sizeBytes > s.maxBytesPerOwner {
		if !s.evictOldestForOwnerLocked(stored.OwnerID) {
			break
		}
	}

	for len(s.generations) >= s.maxEntries {
		front := s.genOrder.Front()
		if front == nil {
			break
		}
		oldestID, _ := front.Value.(string)
		if entry, ok := s.generations[oldestID]; ok {
			s.removeGenerationEntryLocked(entry)
		} else {
			s.genOrder.Remove(front)
		}
	}

	for s.totalBytes+sizeBytes > s.maxTotalBytes {
		if !s.evictOldestGlobalLocked(false) {
			break
		}
	}

	elem := s.genOrder.PushBack(id)
	ownerList, ok := s.ownerGenOrder[stored.OwnerID]
	if !ok {
		ownerList = list.New()
		s.ownerGenOrder[stored.OwnerID] = ownerList
	}
	ownerElem := ownerList.PushBack(id)

	s.generations[id] = &generationEntry{
		id:        id,
		rec:       stored,
		sizeBytes: sizeBytes,
		elem:      elem,
		ownerElem: ownerElem,
	}
	s.ownerBytes[stored.OwnerID] += sizeBytes
	s.totalBytes += sizeBytes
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
		s.removeGenerationEntryLocked(entry)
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

// StateResponseStore implements ResponseStorage backed by any shared KVStore
// (such as *state.ValkeyManager or *state.MemoryManager) so multi-replica
// deployments share Responses API state and generation attribution safely with
// strict fail-closed tenant authorization on every read and delete.
type StateResponseStore struct {
	kv              KVStore
	ttl             time.Duration
	opTimeout       time.Duration
	maxHistoryDepth int
	nowFn           func() time.Time
}

type stateResponseEnvelope struct {
	Deleted bool           `json:"deleted,omitempty"`
	Record  StoredResponse `json:"record"`
}

type stateGenerationEnvelope struct {
	Record GenerationRecord `json:"record"`
}

// NewStateResponseStore creates a KVStore-backed ResponseStorage with safe defaults.
func NewStateResponseStore(kv KVStore, ttl time.Duration) *StateResponseStore {
	if ttl <= 0 {
		ttl = DefaultResponseStoreTTL
	}
	return &StateResponseStore{
		kv:              kv,
		ttl:             ttl,
		opTimeout:       defaultStateStoreOpTimeout,
		maxHistoryDepth: DefaultMaxHistoryDepth,
		nowFn:           time.Now,
	}
}

func (s *StateResponseStore) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *StateResponseStore) effectiveTTL() time.Duration {
	if s != nil && s.ttl > 0 {
		return s.ttl
	}
	return DefaultResponseStoreTTL
}

func (s *StateResponseStore) opContext() (context.Context, context.CancelFunc) {
	timeout := defaultStateStoreOpTimeout
	if s != nil && s.opTimeout > 0 {
		timeout = s.opTimeout
	}
	return context.WithTimeout(context.Background(), timeout)
}

// SaveResponse serializes rec as an owner-scoped JSON envelope into KVStore.
func (s *StateResponseStore) SaveResponse(rec StoredResponse) {
	if s == nil || s.kv == nil || rec.Response == nil {
		return
	}
	id := strings.TrimSpace(rec.Response.ID)
	if id == "" {
		return
	}
	stored := cloneStoredResponse(rec)
	stored.Response.ID = id
	stored.ParentResponseID = strings.TrimSpace(stored.ParentResponseID)
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = s.now()
	}
	raw, err := json.Marshal(stateResponseEnvelope{Record: stored})
	if err != nil {
		return
	}
	ctx, cancel := s.opContext()
	defer cancel()
	_ = s.kv.SaveCache(ctx, stateStoreRespKeyPrefix+id, raw, s.effectiveTTL())
}

func (s *StateResponseStore) loadResponseRaw(id string) (*StoredResponse, bool) {
	if s == nil || s.kv == nil {
		return nil, false
	}
	ctx, cancel := s.opContext()
	defer cancel()
	raw, err := s.kv.LoadCache(ctx, stateStoreRespKeyPrefix+id)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	var env stateResponseEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false
	}
	if env.Deleted || env.Record.Response == nil {
		return nil, false
	}
	if !env.Record.CreatedAt.IsZero() && s.now().Sub(env.Record.CreatedAt) >= s.effectiveTTL() {
		return nil, false
	}
	return &env.Record, true
}

// GetResponse loads the response envelope from KVStore and enforces strict
// tenant authorization before returning a copy.
func (s *StateResponseStore) GetResponse(id, callerOwnerID string, isMaster bool) (*StoredResponse, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false
	}
	rec, ok := s.loadResponseRaw(id)
	if !ok {
		return nil, false
	}
	if !ownerAuthorized(rec.OwnerID, callerOwnerID, isMaster) {
		return nil, false
	}
	cp := cloneStoredResponse(*rec)
	return &cp, true
}

// DeleteResponse verifies existence, non-expiry, and strict tenant ownership
// before writing a tombstoned envelope into KVStore.
func (s *StateResponseStore) DeleteResponse(id, callerOwnerID string, isMaster bool) bool {
	if s == nil || s.kv == nil {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	rec, ok := s.loadResponseRaw(id)
	if !ok {
		return false
	}
	if !ownerAuthorized(rec.OwnerID, callerOwnerID, isMaster) {
		return false
	}
	tombstone, err := json.Marshal(stateResponseEnvelope{Deleted: true})
	if err != nil {
		return false
	}
	remaining := s.effectiveTTL()
	if !rec.CreatedAt.IsZero() {
		if rem := s.effectiveTTL() - s.now().Sub(rec.CreatedAt); rem > 0 {
			remaining = rem
		}
	}
	if remaining < time.Second {
		remaining = time.Second
	}
	ctx, cancel := s.opContext()
	defer cancel()
	if err := s.kv.SaveCache(ctx, stateStoreRespKeyPrefix+id, tombstone, remaining); err != nil {
		return false
	}
	return true
}

// GetConversationHistory reconstructs the full chronological conversation
// history by traversing ParentResponseID links in KVStore with cycle detection,
// depth bounds, and strict tenant authorization on every hop.
func (s *StateResponseStore) GetConversationHistory(id, callerOwnerID string, isMaster bool) ([]openai.Message, error) {
	if s == nil || s.kv == nil {
		return nil, ErrResponseNotFound
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrResponseNotFound
	}
	maxDepth := s.maxHistoryDepth
	if maxDepth <= 0 {
		maxDepth = DefaultMaxHistoryDepth
	}
	return walkHistoryChain(id, maxDepth, func(respID string) (*StoredResponse, bool) {
		rec, ok := s.loadResponseRaw(respID)
		if !ok {
			return nil, false
		}
		if !ownerAuthorized(rec.OwnerID, callerOwnerID, isMaster) {
			return nil, false
		}
		return rec, true
	})
}

// SaveGeneration persists rec as an owner-scoped JSON envelope in KVStore.
func (s *StateResponseStore) SaveGeneration(rec GenerationRecord) {
	if s == nil || s.kv == nil {
		return
	}
	id := strings.TrimSpace(rec.ID)
	if id == "" {
		return
	}
	stored := rec
	stored.ID = id
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = s.now()
	}
	raw, err := json.Marshal(stateGenerationEnvelope{Record: stored})
	if err != nil {
		return
	}
	ctx, cancel := s.opContext()
	defer cancel()
	_ = s.kv.SaveCache(ctx, stateStoreGenKeyPrefix+id, raw, s.effectiveTTL())
}

// GetGeneration loads the generation record from KVStore and enforces strict
// tenant authorization.
func (s *StateResponseStore) GetGeneration(id, callerOwnerID string, isMaster bool) (*GenerationRecord, bool) {
	if s == nil || s.kv == nil {
		return nil, false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false
	}
	ctx, cancel := s.opContext()
	defer cancel()
	raw, err := s.kv.LoadCache(ctx, stateStoreGenKeyPrefix+id)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	var env stateGenerationEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false
	}
	if !env.Record.CreatedAt.IsZero() && s.now().Sub(env.Record.CreatedAt) >= s.effectiveTTL() {
		return nil, false
	}
	if !ownerAuthorized(env.Record.OwnerID, callerOwnerID, isMaster) {
		return nil, false
	}
	cp := env.Record
	return &cp, true
}

func estimateStoredResponseBytes(rec StoredResponse) int64 {
	var total int64 = storedEntryBaseOverhead
	total += int64(len(rec.OwnerID) + len(rec.ParentResponseID))
	if rec.Response != nil {
		total += int64(len(rec.Response.ID) + len(rec.Response.Object) + len(rec.Response.Status) + len(rec.Response.Model) + len(rec.Response.OutputText))
		if rec.Response.IncompleteDetails != nil {
			total += int64(len(rec.Response.IncompleteDetails.Reason)) + 16
		}
		for _, item := range rec.Response.Output {
			total += int64(len(item.Type)+len(item.ID)+len(item.Status)+len(item.Role)+len(item.CallID)+len(item.Name)+len(item.Arguments)) + 64
			for _, c := range item.Content {
				total += int64(len(c.Type)+len(c.Text)+len(c.Refusal)) + 32
			}
			for _, c := range item.Summary {
				total += int64(len(c.Type)+len(c.Text)) + 32
			}
		}
		for k, v := range rec.Response.Metadata {
			total += int64(len(k)+len(v)) + 16
		}
	}
	for _, rawItem := range rec.RawInputItems {
		total += int64(len(rawItem)) + 16
	}
	total += estimateMessagesBytes(rec.TurnMessages)
	total += estimateMessagesBytes(rec.Messages)
	return total
}

func estimateMessagesBytes(msgs []openai.Message) int64 {
	var total int64
	for _, m := range msgs {
		total += int64(len(m.Role)) + 64
		if m.Content != nil {
			if m.Content.String != nil {
				total += int64(len(*m.Content.String))
			}
			for _, p := range m.Content.Parts {
				total += int64(len(p.Type)+len(p.GetText())+len(p.ThoughtSignature)) + 32
				if img := p.GetImageURL(); img != nil {
					total += int64(len(img.URL) + len(img.Detail))
				}
				if p.InputAudio != nil {
					total += int64(len(p.InputAudio.Data) + len(p.InputAudio.Format))
				}
				if p.File != nil {
					total += int64(len(p.File.FileID) + len(p.File.FileData) + len(p.File.Filename))
				}
				if p.Refusal != nil {
					total += int64(len(*p.Refusal))
				}
				if p.Document != nil {
					total += int64(len(p.Document.SourceType) + len(p.Document.MediaType) + len(p.Document.Data) + len(p.Document.URL) + len(p.Document.Text) + len(p.Document.FileID) + len(p.Document.Title) + len(p.Document.Context))
				}
			}
		}
		if m.ReasoningContent != nil {
			total += int64(len(*m.ReasoningContent))
		}
		for _, tb := range m.ThinkingBlocks {
			total += int64(len(tb.Type)+len(tb.Thinking)+len(tb.Signature)+len(tb.Data)) + 16
		}
		if m.Name != nil {
			total += int64(len(*m.Name))
		}
		if m.Refusal != nil {
			total += int64(len(*m.Refusal))
		}
		if m.ToolCallId != nil {
			total += int64(len(*m.ToolCallId))
		}
		for _, tc := range m.ToolCalls {
			total += int64(len(tc.Id)+len(tc.Type)+len(tc.ThoughtSignature)) + 32
			if tc.Function != nil {
				total += int64(len(tc.Function.Name) + len(tc.Function.Arguments))
			}
		}
		if m.FunctionCall != nil {
			total += int64(len(m.FunctionCall.Name) + len(m.FunctionCall.Arguments))
		}
		if m.Audio != nil {
			if m.Audio.Data != nil {
				total += int64(len(*m.Audio.Data))
			}
			if m.Audio.Transcript != nil {
				total += int64(len(*m.Audio.Transcript))
			}
		}
	}
	return total
}

func estimateGenerationRecordBytes(rec GenerationRecord) int64 {
	return storedEntryBaseOverhead + int64(len(rec.ID)+len(rec.OwnerID)+len(rec.Provider)+len(rec.Region)+len(rec.Model)+len(rec.CacheStatus)+len(rec.FinishReason)+len(rec.HTTPReferer)+len(rec.AppTitle))
}

func cloneRawInputItems(items []json.RawMessage) []json.RawMessage {
	if items == nil {
		return nil
	}
	cp := make([]json.RawMessage, len(items))
	for i, item := range items {
		if item != nil {
			buf := make(json.RawMessage, len(item))
			copy(buf, item)
			cp[i] = buf
		}
	}
	return cp
}

func cloneStoredResponse(src StoredResponse) StoredResponse {
	return StoredResponse{
		Response:         cloneResponsesResponse(src.Response),
		ParentResponseID: src.ParentResponseID,
		TurnMessages:     cloneMessages(src.TurnMessages),
		Messages:         cloneMessages(src.Messages),
		RawInputItems:    cloneRawInputItems(src.RawInputItems),
		OwnerID:          src.OwnerID,
		CreatedAt:        src.CreatedAt,
	}
}

func cloneResponsesResponse(src *ResponsesResponse) *ResponsesResponse {
	if src == nil {
		return nil
	}
	cp := &ResponsesResponse{
		ID:                 src.ID,
		Object:             src.Object,
		CreatedAt:          src.CreatedAt,
		Status:             src.Status,
		Instructions:       cloneStringPtr(src.Instructions),
		MaxOutputTokens:    cloneInt32Ptr(src.MaxOutputTokens),
		Model:              src.Model,
		OutputText:         src.OutputText,
		ParallelToolCalls:  src.ParallelToolCalls,
		PreviousResponseID: cloneStringPtr(src.PreviousResponseID),
		Reasoning:          cloneResponseReasoning(src.Reasoning),
		Temperature:        cloneFloat32Ptr(src.Temperature),
		ToolChoice:         cloneResponseToolChoice(src.ToolChoice),
		TopP:               cloneFloat32Ptr(src.TopP),
		Truncation:         src.Truncation,
	}
	if src.Error != nil {
		e := *src.Error
		cp.Error = &e
	}
	if src.Tools != nil {
		cp.Tools = cloneResponseTools(src.Tools)
	}
	if src.IncompleteDetails != nil {
		d := *src.IncompleteDetails
		cp.IncompleteDetails = &d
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
			Type:    c.Type,
			Text:    c.Text,
			Refusal: c.Refusal,
		}
		if c.Annotations != nil {
			cc.Annotations = make([]any, len(c.Annotations))
			copy(cc.Annotations, c.Annotations)
		}
		cp[i] = cc
	}
	return cp
}
