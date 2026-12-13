package cache

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
)

type sha256HasherState struct {
	h       hash.Hash
	scratch [256]byte
	sum     [sha256.Size]byte
}

var sha256HashPool = sync.Pool{
	New: func() any {
		return &sha256HasherState{h: sha256.New()}
	},
}

func safeRatio(num, den int64) float64 {
	if den <= 0 {
		return 0
	}
	r := float64(num) / float64(den)
	if math.IsNaN(r) || math.IsInf(r, 0) {
		return 0
	}
	return r
}

// lruIndex maintains O(1) LRU ordering via a doubly linked list and element index map.
type lruIndex struct {
	list  *list.List
	elems map[string]*list.Element
}

func newLRUIndex() *lruIndex {
	return &lruIndex{
		list:  list.New(),
		elems: make(map[string]*list.Element),
	}
}

func (l *lruIndex) ensureInit() {
	if l.list == nil {
		l.list = list.New()
	}
	if l.elems == nil {
		l.elems = make(map[string]*list.Element)
	}
}

func (l *lruIndex) touch(key string) {
	l.ensureInit()
	if elem, ok := l.elems[key]; ok {
		l.list.MoveToBack(elem)
		return
	}
	l.elems[key] = l.list.PushBack(key)
}

func (l *lruIndex) remove(key string) {
	if l == nil || len(l.elems) == 0 {
		return
	}
	if elem, ok := l.elems[key]; ok {
		l.list.Remove(elem)
		delete(l.elems, key)
	}
}

func (l *lruIndex) popOldest() (string, bool) {
	if l == nil || l.list == nil {
		return "", false
	}
	front := l.list.Front()
	if front == nil {
		return "", false
	}
	key, _ := front.Value.(string)
	l.list.Remove(front)
	delete(l.elems, key)
	return key, true
}

func (l *lruIndex) len() int {
	if l == nil {
		return 0
	}
	return len(l.elems)
}

func (l *lruIndex) back() *list.Element {
	if l == nil || l.list == nil {
		return nil
	}
	return l.list.Back()
}

func (l *lruIndex) reset() {
	if l == nil {
		return
	}
	l.list = list.New()
	l.elems = make(map[string]*list.Element)
}

type tenantAtomicStats struct {
	hits    atomic.Int64
	misses  atomic.Int64
	entries atomic.Int64
}

// CacheStrategy defines different caching strategies
type CacheStrategy string

const (
	// StrategyNone disables caching
	StrategyNone CacheStrategy = "none"

	// StrategyExact only caches exact request matches
	StrategyExact CacheStrategy = "exact"

	// StrategySemantic caches based on semantic similarity
	StrategySemantic CacheStrategy = "semantic"

	// StrategyToken caches based on token similarity with fuzzy matching
	StrategyToken CacheStrategy = "token"

	// StrategyHybrid combines multiple caching strategies
	StrategyHybrid CacheStrategy = "hybrid"

	// StrategyAdaptive dynamically adjusts caching based on patterns
	StrategyAdaptive CacheStrategy = "adaptive"
)

// CacheBackend defines different cache storage backends
type CacheBackend string

const (
	BackendMemory    CacheBackend = "memory"
	BackendRedis     CacheBackend = "redis"
	BackendMultiTier CacheBackend = "multi_tier"
)

// CacheConfig configures the caching system
type CacheConfig struct {
	// Enable caching
	Enabled bool `yaml:"enabled"`

	// Primary caching strategy
	Strategy CacheStrategy `yaml:"strategy"`

	// Cache backend
	Backend CacheBackend `yaml:"backend"`

	// TTL settings
	DefaultTTL  time.Duration `yaml:"default_ttl"`
	MaxTTL      time.Duration `yaml:"max_ttl"`
	SemanticTTL time.Duration `yaml:"semantic_ttl"`

	// Cache size limits
	MaxEntries  int64 `yaml:"max_entries"`
	MaxMemoryMB int64 `yaml:"max_memory_mb"`

	// Semantic caching configuration
	SemanticConfig *SemanticConfig `yaml:"semantic_config,omitempty"`

	// Token-based caching configuration
	TokenConfig *TokenConfig `yaml:"token_config,omitempty"`

	// Multi-tier cache configuration
	MultiTierConfig *MultiTierConfig `yaml:"multi_tier_config,omitempty"`

	// Adaptive caching configuration
	AdaptiveConfig *AdaptiveConfig `yaml:"adaptive_config,omitempty"`

	// Performance settings
	CompressionEnabled bool `yaml:"compression_enabled"`
	CompressionLevel   int  `yaml:"compression_level"`

	// Invalidation settings
	InvalidationPolicy InvalidationPolicy `yaml:"invalidation_policy"`

	// Redis configuration (if using Redis backend)
	RedisConfig *RedisConfig `yaml:"redis_config,omitempty"`

	// Tenant-specific settings
	PerTenantLimits    bool                     `yaml:"per_tenant_limits"`
	TenantTTLOverrides map[string]time.Duration `yaml:"tenant_ttl_overrides,omitempty"`

	// PolicyVersion namespaces cache keys across policy or guardrail revisions.
	PolicyVersion string `yaml:"policy_version,omitempty"`

	// Monitoring
	EnableMetrics   bool          `yaml:"enable_metrics"`
	MetricsInterval time.Duration `yaml:"metrics_interval"`
}

// SemanticConfig configures semantic similarity caching
type SemanticConfig struct {
	// Similarity threshold (0.0 to 1.0)
	SimilarityThreshold float64 `yaml:"similarity_threshold"`

	// Embedding service configuration
	EmbeddingProvider string `yaml:"embedding_provider"`
	EmbeddingModel    string `yaml:"embedding_model"`
	EmbeddingEndpoint string `yaml:"embedding_endpoint,omitempty"`

	// Vector similarity algorithm
	SimilarityAlgorithm string `yaml:"similarity_algorithm"` // "cosine", "euclidean", "dot_product"

	// Maximum embeddings to compute per hour
	MaxEmbeddingsPerHour int64 `yaml:"max_embeddings_per_hour"`

	// Cache embeddings for reuse
	CacheEmbeddings bool `yaml:"cache_embeddings"`

	// Maximum candidate vectors evaluated per semantic lookup (defaults to 1024)
	MaxCandidates int `yaml:"max_candidates,omitempty"`
}

// TokenConfig configures token-based caching
type TokenConfig struct {
	// Token similarity threshold
	TokenSimilarityThreshold float64 `yaml:"token_similarity_threshold"`

	// Maximum token distance for fuzzy matching
	MaxTokenDistance int `yaml:"max_token_distance"`

	// Enable fuzzy matching
	EnableFuzzyMatching bool `yaml:"enable_fuzzy_matching"`

	// Token normalization
	NormalizeTokens   bool `yaml:"normalize_tokens"`
	IgnoreCase        bool `yaml:"ignore_case"`
	RemovePunctuation bool `yaml:"remove_punctuation"`
}

// MultiTierConfig configures multi-tier caching
type MultiTierConfig struct {
	// L1 cache (fastest, smallest)
	L1Config *TierConfig `yaml:"l1_config"`

	// L2 cache (medium speed/size)
	L2Config *TierConfig `yaml:"l2_config"`

	// L3 cache (slower, largest)
	L3Config *TierConfig `yaml:"l3_config"`

	// Promotion/demotion thresholds
	L1PromotionThreshold int `yaml:"l1_promotion_threshold"`
	L2PromotionThreshold int `yaml:"l2_promotion_threshold"`
}

// TierConfig configures a cache tier
type TierConfig struct {
	Backend    CacheBackend  `yaml:"backend"`
	MaxEntries int64         `yaml:"max_entries"`
	TTL        time.Duration `yaml:"ttl"`
}

// AdaptiveConfig configures adaptive caching behavior
type AdaptiveConfig struct {
	// Learning window for pattern analysis
	LearningWindow time.Duration `yaml:"learning_window"`

	// Minimum samples before adaptation
	MinSamples int `yaml:"min_samples"`

	// Adaptation sensitivity (0.0 to 1.0)
	Sensitivity float64 `yaml:"sensitivity"`

	// Cache hit rate thresholds for strategy switching
	HighHitThreshold float64 `yaml:"high_hit_threshold"`
	LowHitThreshold  float64 `yaml:"low_hit_threshold"`

	// Pattern detection
	EnablePatternDetection bool `yaml:"enable_pattern_detection"`

	// Auto-tuning parameters
	EnableAutoTuning bool          `yaml:"enable_auto_tuning"`
	TuningInterval   time.Duration `yaml:"tuning_interval"`
}

// InvalidationPolicy defines cache invalidation behavior
type InvalidationPolicy string

const (
	InvalidationLRU    InvalidationPolicy = "lru"
	InvalidationLFU    InvalidationPolicy = "lfu"
	InvalidationTTL    InvalidationPolicy = "ttl"
	InvalidationRandom InvalidationPolicy = "random"
)

// RedisConfig configures Redis backend
type RedisConfig struct {
	Address      string        `yaml:"address"`
	Password     string        `yaml:"password,omitempty"`
	Database     int           `yaml:"database"`
	PoolSize     int           `yaml:"pool_size"`
	MaxRetries   int           `yaml:"max_retries"`
	DialTimeout  time.Duration `yaml:"dial_timeout"`
	ReadTimeout  time.Duration `yaml:"read_timeout"`
	WriteTimeout time.Duration `yaml:"write_timeout"`
	IdleTimeout  time.Duration `yaml:"idle_timeout"`
	KeyPrefix    string        `yaml:"key_prefix,omitempty"`
	TLS          bool          `yaml:"tls,omitempty"`
}

// CacheEntry represents a cached item
type CacheEntry struct {
	Key         string                         `json:"key"`
	Hash        string                         `json:"hash"`
	Request     *CacheRequest                  `json:"request"`
	Response    *openai.ChatCompletionResponse `json:"response"`
	CreatedAt   time.Time                      `json:"created_at"`
	ExpiresAt   time.Time                      `json:"expires_at"`
	AccessCount int64                          `json:"access_count"`
	LastAccess  time.Time                      `json:"last_access"`
	TenantID    string                         `json:"tenant_id,omitempty"`
	Metadata    map[string]interface{}         `json:"metadata,omitempty"`

	// Semantic caching fields
	Embedding  []float32 `json:"embedding,omitempty"`
	Similarity float64   `json:"similarity,omitempty"`

	// Token caching fields (precomputed at insert time to avoid per-lookup re-tokenization)
	Tokens   []string            `json:"tokens,omitempty"`
	tokenSet map[string]struct{} `json:"-"`

	// Compression
	Compressed     bool   `json:"compressed"`
	OriginalSize   int64  `json:"original_size"`
	CompressedSize int64  `json:"compressed_size,omitempty"`
	CompressedData []byte `json:"-"`
}

// Embedder computes a dense vector embedding for semantic cache matching.
type Embedder interface {
	Embed(ctx context.Context, model string, text string) ([]float32, error)
}

// CacheRequest represents a cacheable request
type CacheRequest struct {
	Model          string                       `json:"model"`
	Messages       []openai.Message             `json:"messages"`
	Settings       map[string]interface{}       `json:"settings,omitempty"`
	Tools          []openai.Tool                `json:"tools,omitempty"`
	ToolChoice     *openai.ToolChoice           `json:"tool_choice,omitempty"`
	ResponseFormat *openai.ResponseFormat       `json:"response_format,omitempty"`
	Seed           *int32                       `json:"seed,omitempty"`
	Stop           *openai.StopSequences        `json:"stop,omitempty"`
	ProviderPrefs  *openai.ProviderRoutingPrefs `json:"provider_prefs,omitempty"`
	PolicyVersion  string                       `json:"policy_version,omitempty"`
}

// CacheManager provides intelligent caching capabilities
type CacheManager struct {
	config         *CacheConfig
	memoryCache    map[string]*CacheEntry
	accessOrder    *lruIndex
	semanticIndex  map[semanticBucketKey]*semanticBucket
	streamCache    map[string]*CachedStreamEntry
	streamOrder    *lruIndex
	embeddingCache map[string]*CachedEmbeddingEntry
	embeddingOrder *lruIndex
	vectorCache    map[string]*CachedVectorEntry
	vectorOrder    *lruIndex
	valkeyClient   ValkeyClient
	ownsValkey     bool
	mutex          sync.RWMutex
	stats          *CacheStats
	adaptiveState  *AdaptiveState
	backend        CacheBackend
	strategy       CacheStrategy
	embedder       Embedder
	policyVersion  string
	monitor        *monitoring.MonitoringManager
	logger         *zap.SugaredLogger

	// Lock-free hot-path stats counters (merged into CacheStats on GetStats)
	perTenantLimits  atomic.Bool
	statHits         atomic.Int64
	statMisses       atomic.Int64
	statExactHits    atomic.Int64
	statSemanticHits atomic.Int64
	statTokenHits    atomic.Int64
	statStores       atomic.Int64
	statEvictions    atomic.Int64
	statLatencySumNS atomic.Int64
	statLatencyCount atomic.Int64
	tenantCounters   sync.Map // map[string]*tenantAtomicStats

	// Background services
	cleanupTicker *time.Ticker
	metricsTicker *time.Ticker
	stopChan      chan struct{}
	stopOnce      sync.Once
}

func (cm *CacheManager) getConfig() *CacheConfig {
	cm.mutex.RLock()
	cfg := cm.config
	cm.mutex.RUnlock()
	return cfg
}

func (cm *CacheManager) getConfigAndPolicyVersion() (*CacheConfig, string) {
	cm.mutex.RLock()
	cfg := cm.config
	v := cm.policyVersion
	if v == "" && cfg != nil {
		v = cfg.PolicyVersion
	}
	cm.mutex.RUnlock()
	return cfg, v
}

// SetPolicyVersion sets an active policy version mixed into all cache keys
// so policy/guardrail updates cleanly invalidate prior cached entries.
func (cm *CacheManager) SetPolicyVersion(version string) {
	if cm == nil {
		return
	}
	cm.mutex.Lock()
	cm.policyVersion = version
	cm.mutex.Unlock()
}

func (cm *CacheManager) getPolicyVersion() string {
	cm.mutex.RLock()
	v := cm.policyVersion
	if v == "" && cm.config != nil {
		v = cm.config.PolicyVersion
	}
	cm.mutex.RUnlock()
	return v
}

// SetEmbedder configures the embedding provider used by semantic and hybrid
// caching strategies. Passing nil disables semantic embedding generation so
// semantic lookups fail safely back to exact matching.
func (cm *CacheManager) SetEmbedder(e Embedder) {
	if cm == nil {
		return
	}
	cm.mutex.Lock()
	cm.embedder = e
	cm.mutex.Unlock()
}

func (cm *CacheManager) getEmbedder() Embedder {
	cm.mutex.RLock()
	e := cm.embedder
	cm.mutex.RUnlock()
	return e
}

// CacheStats tracks cache performance metrics
type CacheStats struct {
	Hits           int64         `json:"hits"`
	Misses         int64         `json:"misses"`
	Stores         int64         `json:"stores"`
	Evictions      int64         `json:"evictions"`
	TotalEntries   int64         `json:"total_entries"`
	MemoryUsageMB  float64       `json:"memory_usage_mb"`
	HitRate        float64       `json:"hit_rate"`
	AverageLatency time.Duration `json:"average_latency"`

	// Strategy-specific stats
	ExactHits    int64 `json:"exact_hits"`
	SemanticHits int64 `json:"semantic_hits"`
	TokenHits    int64 `json:"token_hits"`

	// Per-tenant stats
	TenantStats map[string]*TenantCacheStats `json:"tenant_stats,omitempty"`

	LastUpdated time.Time `json:"last_updated"`
}

// TenantCacheStats tracks per-tenant cache statistics
type TenantCacheStats struct {
	Hits     int64   `json:"hits"`
	Misses   int64   `json:"misses"`
	HitRate  float64 `json:"hit_rate"`
	Entries  int64   `json:"entries"`
	MemoryMB float64 `json:"memory_mb"`
}

// AdaptiveState tracks adaptive caching decisions
type AdaptiveState struct {
	CurrentStrategy  CacheStrategy          `json:"current_strategy"`
	StrategyHistory  []StrategyChange       `json:"strategy_history"`
	LearningData     map[string]interface{} `json:"learning_data"`
	LastEvaluation   time.Time              `json:"last_evaluation"`
	SampleCount      int                    `json:"sample_count"`
	PatternDetection *PatternData           `json:"pattern_detection,omitempty"`
	mutex            sync.RWMutex
}

// StrategyChange records when and why caching strategy changed
type StrategyChange struct {
	Timestamp    time.Time              `json:"timestamp"`
	FromStrategy CacheStrategy          `json:"from_strategy"`
	ToStrategy   CacheStrategy          `json:"to_strategy"`
	Reason       string                 `json:"reason"`
	HitRate      float64                `json:"hit_rate"`
	Metrics      map[string]interface{} `json:"metrics"`
}

// PatternData tracks detected usage patterns
type PatternData struct {
	CommonModels map[string]int64 `json:"common_models"`
	TimePatterns map[int]int64    `json:"time_patterns"` // hour -> count
	UserPatterns map[string]int64 `json:"user_patterns"`
	QueryLength  []int            `json:"query_length"`
	ResponseSize []int            `json:"response_size"`
	LastAnalysis time.Time        `json:"last_analysis"`
}

// CacheLookupResult represents the result of a cache lookup
type CacheLookupResult struct {
	Found      bool          `json:"found"`
	Entry      *CacheEntry   `json:"entry,omitempty"`
	Strategy   CacheStrategy `json:"strategy"`
	Similarity float64       `json:"similarity,omitempty"`
	Latency    time.Duration `json:"latency"`
	Source     string        `json:"source"` // "l1", "l2", "l3", "redis", "memory"
}

// NewCacheManager creates a new cache manager
func NewCacheManager(config *CacheConfig, monitor *monitoring.MonitoringManager, logger *zap.SugaredLogger) (*CacheManager, error) {
	return NewCacheManagerWithValkey(config, nil, monitor, logger)
}

// NewCacheManagerWithValkey creates a new cache manager using an optional pre-configured
// ValkeyClient for BackendRedis or BackendMultiTier. When valkeyClient is nil and a Redis
// or MultiTier backend is configured, initializeBackend dials Valkey using config.RedisConfig.
func NewCacheManagerWithValkey(config *CacheConfig, valkeyClient ValkeyClient, monitor *monitoring.MonitoringManager, logger *zap.SugaredLogger) (*CacheManager, error) {
	if config == nil {
		config = DefaultCacheConfig()
	}

	manager := &CacheManager{
		config:         config,
		backend:        config.Backend,
		strategy:       config.Strategy,
		monitor:        monitor,
		logger:         logger,
		valkeyClient:   valkeyClient,
		memoryCache:    make(map[string]*CacheEntry),
		accessOrder:    newLRUIndex(),
		semanticIndex:  make(map[semanticBucketKey]*semanticBucket),
		streamCache:    make(map[string]*CachedStreamEntry),
		streamOrder:    newLRUIndex(),
		embeddingCache: make(map[string]*CachedEmbeddingEntry),
		embeddingOrder: newLRUIndex(),
		vectorCache:    make(map[string]*CachedVectorEntry),
		vectorOrder:    newLRUIndex(),
		stats:          &CacheStats{TenantStats: make(map[string]*TenantCacheStats)},
		stopChan:       make(chan struct{}),
	}
	manager.perTenantLimits.Store(config.PerTenantLimits)

	// Initialize adaptive state if using adaptive strategy
	if config.Strategy == StrategyAdaptive {
		manager.adaptiveState = &AdaptiveState{
			CurrentStrategy: StrategyExact, // Start with exact matching
			StrategyHistory: make([]StrategyChange, 0),
			LearningData:    make(map[string]interface{}),
			LastEvaluation:  time.Now(),
			PatternDetection: &PatternData{
				CommonModels: make(map[string]int64),
				TimePatterns: make(map[int]int64),
				UserPatterns: make(map[string]int64),
				QueryLength:  make([]int, 0),
				ResponseSize: make([]int, 0),
			},
		}
	}

	// Initialize backend-specific components
	if err := manager.initializeBackend(); err != nil {
		return nil, fmt.Errorf("failed to initialize cache backend: %w", err)
	}

	// Start background services
	if config.Enabled {
		manager.startBackgroundServices()
	}

	return manager, nil
}

// DefaultCacheConfig returns default cache configuration
func DefaultCacheConfig() *CacheConfig {
	return &CacheConfig{
		Enabled:            true,
		Strategy:           StrategyExact,
		Backend:            BackendMemory,
		DefaultTTL:         1 * time.Hour,
		MaxTTL:             24 * time.Hour,
		SemanticTTL:        30 * time.Minute,
		MaxEntries:         10000,
		MaxMemoryMB:        500,
		CompressionEnabled: true,
		CompressionLevel:   6,
		InvalidationPolicy: InvalidationLRU,
		PerTenantLimits:    true,
		EnableMetrics:      true,
		MetricsInterval:    5 * time.Minute,

		SemanticConfig: &SemanticConfig{
			SimilarityThreshold:  0.95,
			EmbeddingProvider:    "openai",
			EmbeddingModel:       "text-embedding-3-small",
			SimilarityAlgorithm:  "cosine",
			MaxEmbeddingsPerHour: 1000,
			CacheEmbeddings:      true,
		},

		TokenConfig: &TokenConfig{
			TokenSimilarityThreshold: 0.9,
			MaxTokenDistance:         5,
			EnableFuzzyMatching:      true,
			NormalizeTokens:          true,
			IgnoreCase:               true,
			RemovePunctuation:        false,
		},

		AdaptiveConfig: &AdaptiveConfig{
			LearningWindow:         24 * time.Hour,
			MinSamples:             100,
			Sensitivity:            0.1,
			HighHitThreshold:       0.8,
			LowHitThreshold:        0.3,
			EnablePatternDetection: true,
			EnableAutoTuning:       true,
			TuningInterval:         time.Hour,
		},
	}
}

// Lookup searches for a cached response
func (cm *CacheManager) Lookup(ctx context.Context, request *openai.ChatCompletionRequest, tenantID string) (*CacheLookupResult, error) {
	cfg, policyVersion := cm.getConfigAndPolicyVersion()
	if cfg == nil || !cfg.Enabled {
		return &CacheLookupResult{Found: false, Strategy: StrategyNone}, nil
	}

	startTime := time.Now()

	// Determine active strategy
	strategy := cm.getActiveStrategy()

	var (
		result *CacheLookupResult
		err    error
	)

	// Fast path for exact strategy without adaptive learning: stream ChatCompletionRequest
	// directly into the pooled SHA-256 hasher (zero CacheRequest or Settings map allocations).
	if strategy == StrategyExact && cm.adaptiveState == nil {
		result, err = cm.lookupExactChatCtx(ctx, request, policyVersion, tenantID)
		if err != nil {
			if cm.logger != nil {
				cm.logger.Warnw("Cache lookup failed", "error", err, "strategy", strategy)
			}
			return &CacheLookupResult{Found: false, Strategy: strategy}, nil
		}
		result.Latency = time.Since(startTime)
		cm.updateLookupStats(result, tenantID)
		return result, nil
	}

	// Convert request to cacheable format
	cacheReq := cm.convertToCacheRequestWithPolicy(request, policyVersion)

	// Perform lookup based on strategy
	switch strategy {
	case StrategyExact:
		result, err = cm.lookupExactCtx(ctx, cacheReq, tenantID)
	case StrategySemantic:
		result, err = cm.lookupSemantic(ctx, cacheReq, tenantID)
	case StrategyToken:
		result, err = cm.lookupTokenCtx(ctx, cacheReq, tenantID)
	case StrategyHybrid:
		result, err = cm.lookupHybrid(ctx, cacheReq, tenantID)
	default:
		result = &CacheLookupResult{Found: false, Strategy: strategy}
	}

	if err != nil {
		if cm.logger != nil {
			cm.logger.Warnw("Cache lookup failed", "error", err, "strategy", strategy)
		}
		return &CacheLookupResult{Found: false, Strategy: strategy}, nil
	}

	result.Latency = time.Since(startTime)

	// Update statistics
	cm.updateLookupStats(result, tenantID)

	// Update adaptive learning
	if cm.adaptiveState != nil {
		cm.updateAdaptiveLearning(result, cacheReq, tenantID)
	}

	return result, nil
}

// Store caches a response using the configured TTL policy.
func (cm *CacheManager) Store(ctx context.Context, request *openai.ChatCompletionRequest, response *openai.ChatCompletionResponse, tenantID string) error {
	return cm.Set(ctx, request, response, tenantID, 0)
}

// Set caches a response with an optional explicit TTL override.
// When ttl <= 0, the configured default/tenant TTL policy is used.
// When MaxTTL > 0, ttl is clamped to MaxTTL.
func (cm *CacheManager) Set(ctx context.Context, request *openai.ChatCompletionRequest, response *openai.ChatCompletionResponse, tenantID string, ttl time.Duration) error {
	cfg, policyVersion := cm.getConfigAndPolicyVersion()
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	if request == nil {
		return fmt.Errorf("cache request is required")
	}
	if response == nil {
		return fmt.Errorf("cache response is required")
	}

	// Convert request to cacheable format
	cacheReq := cm.convertToCacheRequestWithPolicy(request, policyVersion)

	// Generate cache key (fail closed by skipping cache if canonical marshaling fails)
	key := cm.generateCacheKey(cacheReq, tenantID)
	if key == "" {
		if cm.logger != nil {
			cm.logger.Warnw("Skipping cache store: failed to build canonical cache key", "model", request.Model)
		}
		return nil
	}

	// Calculate TTL
	if ttl <= 0 {
		ttl = cm.calculateTTL(cacheReq, tenantID)
	}
	if cfg.MaxTTL > 0 && ttl > cfg.MaxTTL {
		ttl = cfg.MaxTTL
	}

	now := time.Now()

	// Create cache entry
	entry := &CacheEntry{
		Key:         key,
		Hash:        cm.generateHash(cacheReq),
		Request:     cacheReq,
		Response:    response,
		CreatedAt:   now,
		ExpiresAt:   now.Add(ttl),
		AccessCount: 1,
		LastAccess:  now,
		TenantID:    tenantID,
		Metadata:    make(map[string]interface{}),
	}

	// Add semantic embedding if using semantic or hybrid caching
	activeStrategy := cm.getActiveStrategy()
	if activeStrategy == StrategySemantic || activeStrategy == StrategyHybrid {
		if embedding, err := cm.generateEmbeddingWithTenant(ctx, cacheReq, tenantID); err == nil {
			entry.Embedding = embedding
		}
	}

	// Precompute normalized tokens once at insert time for token/hybrid/adaptive strategies
	if cfg.TokenConfig != nil &&
		(activeStrategy == StrategyToken || activeStrategy == StrategyHybrid || cm.strategy == StrategyAdaptive) {
		tokens := cm.extractTokensLocked(cacheReq, cfg.TokenConfig)
		entry.Tokens = tokens
		entry.tokenSet = buildTokenSet(tokens)
	}

	// Compress if enabled
	if cfg.CompressionEnabled {
		if err := cm.compressEntry(entry); err != nil && cm.logger != nil {
			cm.logger.Warnw("Failed to compress cache entry", "error", err)
		}
	}

	// Store in backend
	if err := cm.storeEntryCtx(ctx, entry); err != nil {
		if cm.logger != nil {
			cm.logger.Errorw("Failed to store cache entry", "error", err, "key", key)
		}
		return err
	}

	// Update statistics
	cm.updateStoreStats(entry)

	return nil
}

// Clear removes all cached entries
func (cm *CacheManager) Clear() error {
	cm.mutex.Lock()

	// Clear all entries from memory cache and auxiliary indexes/caches
	cm.memoryCache = make(map[string]*CacheEntry)
	cm.accessOrder.reset()
	cm.semanticIndex = make(map[semanticBucketKey]*semanticBucket)
	cm.streamCache = make(map[string]*CachedStreamEntry)
	cm.streamOrder.reset()
	cm.embeddingCache = make(map[string]*CachedEmbeddingEntry)
	cm.embeddingOrder.reset()
	cm.vectorCache = make(map[string]*CachedVectorEntry)
	cm.vectorOrder.reset()

	// Clear all statistics (both baseline and atomic counters)
	cm.stats = &CacheStats{TenantStats: make(map[string]*TenantCacheStats)}
	cm.statHits.Store(0)
	cm.statMisses.Store(0)
	cm.statExactHits.Store(0)
	cm.statSemanticHits.Store(0)
	cm.statTokenHits.Store(0)
	cm.statStores.Store(0)
	cm.statEvictions.Store(0)
	cm.statLatencySumNS.Store(0)
	cm.statLatencyCount.Store(0)
	cm.tenantCounters.Clear()

	hasValkey := cm.valkeyClient != nil && (cm.backend == BackendRedis || cm.backend == BackendMultiTier)
	cm.mutex.Unlock()

	if hasValkey {
		if err := cm.deleteRedisPattern(context.Background(), cm.redisKeyPrefix()+"*"); err != nil {
			return fmt.Errorf("failed to clear valkey cache: %w", err)
		}
	}

	if cm.logger != nil {
		cm.logger.Info("Full cache cleared")
	}
	return nil
}

// ClearTenant removes all cached entries for a specific tenant
func (cm *CacheManager) ClearTenant(tenantID string) error {
	cm.mutex.Lock()

	// Remove tenant entries from memory cache
	for key, entry := range cm.memoryCache {
		if entry.TenantID == tenantID {
			cm.removeSemanticEntryLocked(entry)
			delete(cm.memoryCache, key)
			cm.removeFromAccessOrder(key)
		}
	}
	for bk := range cm.semanticIndex {
		if bk.TenantID == tenantID {
			delete(cm.semanticIndex, bk)
		}
	}
	for key, entry := range cm.streamCache {
		if entry.TenantID == tenantID {
			delete(cm.streamCache, key)
			cm.streamOrder.remove(key)
		}
	}
	for key, entry := range cm.embeddingCache {
		if entry.TenantID == tenantID {
			delete(cm.embeddingCache, key)
			cm.embeddingOrder.remove(key)
		}
	}
	for key, entry := range cm.vectorCache {
		if entry.TenantID == tenantID {
			delete(cm.vectorCache, key)
			cm.vectorOrder.remove(key)
		}
	}

	// Clear tenant statistics
	delete(cm.stats.TenantStats, tenantID)
	cm.tenantCounters.Delete(tenantID)
	hasValkey := cm.valkeyClient != nil && (cm.backend == BackendRedis || cm.backend == BackendMultiTier)
	cm.mutex.Unlock()

	if hasValkey {
		ns := tenantKeyNamespace(tenantID)
		prefix := cm.redisKeyPrefix()
		for _, sub := range []string{"entry:", "sem:", "stream:", "emb:", "vec:"} {
			if err := cm.deleteRedisPattern(context.Background(), prefix+sub+ns+":*"); err != nil {
				return fmt.Errorf("failed to clear tenant valkey cache: %w", err)
			}
		}
	}

	if cm.logger != nil {
		cm.logger.Infow("Tenant cache cleared", "tenant_id", tenantID)
	}
	return nil
}

// GetStats returns current cache statistics
func (cm *CacheManager) GetStats() *CacheStats {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	// Merge baseline stats with lock-free atomic counters.
	statsCopy := *cm.stats
	statsCopy.Hits += cm.statHits.Load()
	statsCopy.Misses += cm.statMisses.Load()
	statsCopy.Stores += cm.statStores.Load()
	statsCopy.Evictions += cm.statEvictions.Load()
	statsCopy.ExactHits += cm.statExactHits.Load()
	statsCopy.SemanticHits += cm.statSemanticHits.Load()
	statsCopy.TokenHits += cm.statTokenHits.Load()

	if count := cm.statLatencyCount.Load(); count > 0 {
		statsCopy.AverageLatency = time.Duration(cm.statLatencySumNS.Load() / count)
	}

	statsCopy.TenantStats = make(map[string]*TenantCacheStats)
	for k, v := range cm.stats.TenantStats {
		tenantStatsCopy := *v
		statsCopy.TenantStats[k] = &tenantStatsCopy
	}
	cm.tenantCounters.Range(func(k, v any) bool {
		tid, ok := k.(string)
		if !ok {
			return true
		}
		tc, ok := v.(*tenantAtomicStats)
		if !ok || tc == nil {
			return true
		}
		ts, exists := statsCopy.TenantStats[tid]
		if !exists {
			ts = &TenantCacheStats{}
			statsCopy.TenantStats[tid] = ts
		}
		ts.Hits += tc.hits.Load()
		ts.Misses += tc.misses.Load()
		ts.Entries += tc.entries.Load()
		ts.HitRate = safeRatio(ts.Hits, ts.Hits+ts.Misses)
		return true
	})

	// Update hit rate safely (guards against 0/0 NaN)
	statsCopy.HitRate = safeRatio(statsCopy.Hits, statsCopy.Hits+statsCopy.Misses)

	// Update memory usage (without additional locking since we're already locked)
	entryCount := len(cm.memoryCache)
	statsCopy.TotalEntries = int64(entryCount)

	averageEntrySize := 10.0                                                  // KB estimate
	statsCopy.MemoryUsageMB = float64(entryCount) * averageEntrySize / 1024.0 // Convert to MB
	statsCopy.LastUpdated = time.Now()

	return &statsCopy
}

// Helper methods

func (cm *CacheManager) convertToCacheRequest(req *openai.ChatCompletionRequest) *CacheRequest {
	return cm.convertToCacheRequestWithPolicy(req, cm.getPolicyVersion())
}

func (cm *CacheManager) convertToCacheRequestWithPolicy(req *openai.ChatCompletionRequest, policyVersion string) *CacheRequest {
	cacheReq := &CacheRequest{}
	cm.populateCacheRequest(cacheReq, req, policyVersion)
	return cacheReq
}

func (cm *CacheManager) populateCacheRequest(cacheReq *CacheRequest, req *openai.ChatCompletionRequest, policyVersion string) {
	cacheReq.Model = req.Model
	cacheReq.Messages = req.Messages
	cacheReq.Tools = req.Tools
	cacheReq.ToolChoice = req.ToolChoice
	cacheReq.ResponseFormat = req.ResponseFormat
	cacheReq.Seed = req.Seed
	cacheReq.Stop = req.StopSequences
	cacheReq.ProviderPrefs = req.Provider
	cacheReq.PolicyVersion = policyVersion

	setSetting := func(k string, v interface{}) {
		if cacheReq.Settings == nil {
			cacheReq.Settings = make(map[string]interface{}, 4)
		}
		cacheReq.Settings[k] = v
	}

	// Include relevant settings that affect response (allocate Settings map lazily).
	if req.Temperature != nil {
		setSetting("temperature", *req.Temperature)
	}
	if req.MaxCompletionTokens != nil {
		setSetting("max_completion_tokens", *req.MaxCompletionTokens)
	}
	if maxTokens := req.MaxTokens; maxTokens != nil {
		setSetting("max_tokens", *maxTokens)
	}
	if req.TopP != nil {
		setSetting("top_p", *req.TopP)
	}
	if req.FrequencyPenalty != nil {
		setSetting("frequency_penalty", *req.FrequencyPenalty)
	}
	if req.PresencePenalty != nil {
		setSetting("presence_penalty", *req.PresencePenalty)
	}
	if req.CandidateCount != nil {
		setSetting("n", *req.CandidateCount)
	}
	if len(req.LogitBias) > 0 {
		setSetting("logit_bias", req.LogitBias)
	}
	if req.Logprobs != nil {
		setSetting("logprobs", *req.Logprobs)
	}
	if req.TopLogprobs != nil {
		setSetting("top_logprobs", *req.TopLogprobs)
	}
	if req.ParallelToolCalls != nil {
		setSetting("parallel_tool_calls", *req.ParallelToolCalls)
	}
	if req.ReasoningEffort != nil {
		setSetting("reasoning_effort", *req.ReasoningEffort)
	}
	if req.Thinking != nil {
		setSetting("thinking", req.Thinking)
	}
	if req.Modalities != nil {
		setSetting("modalities", *req.Modalities)
	}
	if req.Audio != nil {
		setSetting("audio", req.Audio)
	}
	if req.WebSearchOptions != nil {
		setSetting("web_search_options", req.WebSearchOptions)
	}
	if req.ServiceTier != nil {
		setSetting("service_tier", *req.ServiceTier)
	}
	if req.FunctionCall != nil {
		setSetting("function_call", req.FunctionCall)
	}
	if len(req.Functions) > 0 {
		setSetting("functions", req.Functions)
	}
	if len(req.Models) > 0 {
		setSetting("models", req.Models)
	}
	if len(req.Transforms) > 0 {
		setSetting("transforms", req.Transforms)
	}
}

func (st *sha256HasherState) writeByte(b byte) {
	st.scratch[0] = b
	_, _ = st.h.Write(st.scratch[:1])
}

func (st *sha256HasherState) writeUint64(v uint64) {
	binary.BigEndian.PutUint64(st.scratch[:8], v)
	_, _ = st.h.Write(st.scratch[:8])
}

func (st *sha256HasherState) writeString(s string) {
	st.writeUint64(uint64(len(s)))
	for len(s) > 0 {
		n := copy(st.scratch[:], s)
		_, _ = st.h.Write(st.scratch[:n])
		s = s[n:]
	}
}

func (st *sha256HasherState) writeBool(v bool) {
	st.scratch[0] = 'b'
	if v {
		st.scratch[1] = 1
	} else {
		st.scratch[1] = 0
	}
	_, _ = st.h.Write(st.scratch[:2])
}

func (st *sha256HasherState) writeSettingString(s string) {
	st.writeByte('s')
	st.writeString(s)
}

func (st *sha256HasherState) writeSettingStrings(vals []string) {
	st.writeByte('a')
	st.writeUint64(uint64(len(vals)))
	for _, elem := range vals {
		st.writeString(elem)
	}
}

func (st *sha256HasherState) writeFloat(v float64, bitSize int) bool {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return false
	}
	if v == 0 {
		v = 0
	}
	abs := math.Abs(v)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	num := strconv.AppendFloat(st.scratch[9:9], v, fmtByte, -1, bitSize)
	n := len(num)
	st.scratch[0] = 'n'
	binary.BigEndian.PutUint64(st.scratch[1:9], uint64(n))
	_, _ = st.h.Write(st.scratch[:9+n])
	return true
}

func (st *sha256HasherState) writeInt(v int64) {
	num := strconv.AppendInt(st.scratch[9:9], v, 10)
	n := len(num)
	st.scratch[0] = 'n'
	binary.BigEndian.PutUint64(st.scratch[1:9], uint64(n))
	_, _ = st.h.Write(st.scratch[:9+n])
}

func (st *sha256HasherState) writeTaggedJSON(tag byte, v any) bool {
	st.writeByte(tag)
	data, err := json.Marshal(v)
	if err != nil {
		return false
	}
	st.writeUint64(uint64(len(data)))
	_, _ = st.h.Write(data)
	return true
}

func isSimpleTextMessage(msg *openai.Message) bool {
	if msg.ReasoningContent != nil ||
		msg.CacheControl != nil ||
		msg.Name != nil ||
		msg.Refusal != nil ||
		len(msg.ToolCalls) > 0 ||
		msg.ToolCallId != nil ||
		msg.FunctionCall != nil ||
		msg.Annotations != nil ||
		msg.Audio != nil {
		return false
	}
	return msg.Content == nil || (msg.Content.String != nil && len(msg.Content.Parts) == 0)
}

func (st *sha256HasherState) writeSettingValue(v interface{}) bool {
	switch val := v.(type) {
	case float32:
		return st.writeFloat(float64(val), 32)
	case float64:
		return st.writeFloat(val, 64)
	case int:
		st.writeInt(int64(val))
		return true
	case int32:
		st.writeInt(int64(val))
		return true
	case int64:
		st.writeInt(val)
		return true
	case bool:
		st.writeBool(val)
		return true
	case string:
		st.writeSettingString(val)
		return true
	case []string:
		st.writeSettingStrings(val)
		return true
	default:
		return st.writeTaggedJSON('j', v)
	}
}

func (st *sha256HasherState) writeHeaderAndMessages(
	model, policyVersion, tenantID string,
	includeTenant bool,
	messages []openai.Message,
) bool {
	st.writeByte(1) // canonical hash format version
	if includeTenant {
		st.writeByte('T')
		st.writeString(tenantID)
	}
	st.writeByte('M')
	st.writeString(model)
	st.writeByte('P')
	st.writeString(policyVersion)

	st.writeByte('m')
	st.writeUint64(uint64(len(messages)))
	for i := range messages {
		msg := &messages[i]
		if isSimpleTextMessage(msg) {
			st.writeByte('s')
			st.writeString(msg.Role)
			if msg.Content == nil {
				st.writeByte(0)
			} else {
				st.writeByte(1)
				st.writeString(*msg.Content.String)
			}
		} else {
			if !st.writeTaggedJSON('j', msg) {
				return false
			}
		}
	}
	return true
}

func (st *sha256HasherState) writeTrailingFields(
	tools []openai.Tool,
	toolChoice *openai.ToolChoice,
	responseFormat *openai.ResponseFormat,
	seed *int32,
	stop *openai.StopSequences,
	providerPrefs *openai.ProviderRoutingPrefs,
) bool {
	if len(tools) > 0 {
		if !st.writeTaggedJSON('o', tools) {
			return false
		}
	}
	if toolChoice != nil {
		if !st.writeTaggedJSON('c', toolChoice) {
			return false
		}
	}
	if responseFormat != nil {
		if !st.writeTaggedJSON('r', responseFormat) {
			return false
		}
	}
	if seed != nil {
		st.writeByte('d')
		st.writeInt(int64(*seed))
	}
	if stop != nil {
		if !st.writeTaggedJSON('x', stop) {
			return false
		}
	}
	if providerPrefs != nil {
		if !st.writeTaggedJSON('p', providerPrefs) {
			return false
		}
	}
	return true
}

// computeCacheKeyHex streams req directly into a pooled SHA-256 hasher using length-prefixed
// canonical framing (zero heap allocations for standard text chat requests) and writes the
// 64-byte hex digest into dst. Fails closed (returns false) if any arbitrary field fails to encode.
func (cm *CacheManager) computeCacheKeyHex(dst *[sha256.Size * 2]byte, req *CacheRequest, tenantID string, includeTenant bool) bool {
	if req == nil {
		return false
	}

	st := sha256HashPool.Get().(*sha256HasherState)
	st.h.Reset()
	defer sha256HashPool.Put(st)

	if !st.writeHeaderAndMessages(req.Model, req.PolicyVersion, tenantID, includeTenant, req.Messages) {
		return false
	}

	if len(req.Settings) > 0 {
		st.writeByte('S')
		st.writeUint64(uint64(len(req.Settings)))
		var stackKeys [24]string
		var keys []string
		if len(req.Settings) <= len(stackKeys) {
			keys = stackKeys[:0]
		} else {
			keys = make([]string, 0, len(req.Settings))
		}
		for k := range req.Settings {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			st.writeString(k)
			if !st.writeSettingValue(req.Settings[k]) {
				return false
			}
		}
	}

	if !st.writeTrailingFields(req.Tools, req.ToolChoice, req.ResponseFormat, req.Seed, req.Stop, req.ProviderPrefs) {
		return false
	}

	st.h.Sum(st.sum[:0])
	hex.Encode(dst[:], st.sum[:])
	return true
}

// computeChatCacheKeyHex produces the exact same canonical SHA-256 hex digest as
// computeCacheKeyHex(convertToCacheRequestWithPolicy(req, policyVersion)) without
// allocating an intermediate CacheRequest or Settings map.
func (cm *CacheManager) computeChatCacheKeyHex(
	dst *[sha256.Size * 2]byte,
	req *openai.ChatCompletionRequest,
	policyVersion, tenantID string,
	includeTenant bool,
) bool {
	if req == nil {
		return false
	}

	st := sha256HashPool.Get().(*sha256HasherState)
	st.h.Reset()
	defer sha256HashPool.Put(st)

	if !st.writeHeaderAndMessages(req.Model, policyVersion, tenantID, includeTenant, req.Messages) {
		return false
	}

	// Count populated settings fields matching populateCacheRequest.
	var settingCount uint64
	if req.Audio != nil {
		settingCount++
	}
	if req.FrequencyPenalty != nil {
		settingCount++
	}
	if req.FunctionCall != nil {
		settingCount++
	}
	if len(req.Functions) > 0 {
		settingCount++
	}
	if len(req.LogitBias) > 0 {
		settingCount++
	}
	if req.Logprobs != nil {
		settingCount++
	}
	if req.MaxCompletionTokens != nil {
		settingCount++
	}
	if req.MaxTokens != nil {
		settingCount++
	}
	if req.Modalities != nil {
		settingCount++
	}
	if len(req.Models) > 0 {
		settingCount++
	}
	if req.CandidateCount != nil {
		settingCount++
	}
	if req.ParallelToolCalls != nil {
		settingCount++
	}
	if req.PresencePenalty != nil {
		settingCount++
	}
	if req.ReasoningEffort != nil {
		settingCount++
	}
	if req.ServiceTier != nil {
		settingCount++
	}
	if req.Temperature != nil {
		settingCount++
	}
	if req.Thinking != nil {
		settingCount++
	}
	if req.TopLogprobs != nil {
		settingCount++
	}
	if req.TopP != nil {
		settingCount++
	}
	if len(req.Transforms) > 0 {
		settingCount++
	}
	if req.WebSearchOptions != nil {
		settingCount++
	}

	if settingCount > 0 {
		st.writeByte('S')
		st.writeUint64(settingCount)
		// Emit settings in strict ASCII alphabetical key order matching computeCacheKeyHex.
		if req.Audio != nil {
			st.writeString("audio")
			if !st.writeTaggedJSON('j', req.Audio) {
				return false
			}
		}
		if req.FrequencyPenalty != nil {
			st.writeString("frequency_penalty")
			if !st.writeFloat(float64(*req.FrequencyPenalty), 32) {
				return false
			}
		}
		if req.FunctionCall != nil {
			st.writeString("function_call")
			if !st.writeTaggedJSON('j', req.FunctionCall) {
				return false
			}
		}
		if len(req.Functions) > 0 {
			st.writeString("functions")
			if !st.writeTaggedJSON('j', req.Functions) {
				return false
			}
		}
		if len(req.LogitBias) > 0 {
			st.writeString("logit_bias")
			if !st.writeTaggedJSON('j', req.LogitBias) {
				return false
			}
		}
		if req.Logprobs != nil {
			st.writeString("logprobs")
			st.writeBool(*req.Logprobs)
		}
		if req.MaxCompletionTokens != nil {
			st.writeString("max_completion_tokens")
			st.writeInt(int64(*req.MaxCompletionTokens))
		}
		if req.MaxTokens != nil {
			st.writeString("max_tokens")
			st.writeInt(int64(*req.MaxTokens))
		}
		if req.Modalities != nil {
			st.writeString("modalities")
			st.writeSettingStrings(*req.Modalities)
		}
		if len(req.Models) > 0 {
			st.writeString("models")
			st.writeSettingStrings(req.Models)
		}
		if req.CandidateCount != nil {
			st.writeString("n")
			st.writeInt(int64(*req.CandidateCount))
		}
		if req.ParallelToolCalls != nil {
			st.writeString("parallel_tool_calls")
			st.writeBool(*req.ParallelToolCalls)
		}
		if req.PresencePenalty != nil {
			st.writeString("presence_penalty")
			if !st.writeFloat(float64(*req.PresencePenalty), 32) {
				return false
			}
		}
		if req.ReasoningEffort != nil {
			st.writeString("reasoning_effort")
			st.writeSettingString(*req.ReasoningEffort)
		}
		if req.ServiceTier != nil {
			st.writeString("service_tier")
			st.writeSettingString(*req.ServiceTier)
		}
		if req.Temperature != nil {
			st.writeString("temperature")
			if !st.writeFloat(float64(*req.Temperature), 32) {
				return false
			}
		}
		if req.Thinking != nil {
			st.writeString("thinking")
			if !st.writeTaggedJSON('j', req.Thinking) {
				return false
			}
		}
		if req.TopLogprobs != nil {
			st.writeString("top_logprobs")
			st.writeInt(int64(*req.TopLogprobs))
		}
		if req.TopP != nil {
			st.writeString("top_p")
			if !st.writeFloat(float64(*req.TopP), 32) {
				return false
			}
		}
		if len(req.Transforms) > 0 {
			st.writeString("transforms")
			st.writeSettingStrings(req.Transforms)
		}
		if req.WebSearchOptions != nil {
			st.writeString("web_search_options")
			if !st.writeTaggedJSON('j', req.WebSearchOptions) {
				return false
			}
		}
	}

	if !st.writeTrailingFields(req.Tools, req.ToolChoice, req.ResponseFormat, req.Seed, req.StopSequences, req.Provider) {
		return false
	}

	st.h.Sum(st.sum[:0])
	hex.Encode(dst[:], st.sum[:])
	return true
}

func (cm *CacheManager) generateCacheKey(req *CacheRequest, tenantID string) string {
	var hexBuf [sha256.Size * 2]byte
	if !cm.computeCacheKeyHex(&hexBuf, req, tenantID, true) {
		// Fail closed: return empty key so caller skips cache instead of using a lossy fallback hash.
		return ""
	}
	return string(hexBuf[:])
}

func (cm *CacheManager) generateHash(req *CacheRequest) string {
	var hexBuf [sha256.Size * 2]byte
	if !cm.computeCacheKeyHex(&hexBuf, req, "", false) {
		return ""
	}
	return string(hexBuf[:16]) // Shortened hash for display
}

func (cm *CacheManager) calculateTTL(req *CacheRequest, tenantID string) time.Duration {
	cfg := cm.getConfig()
	if cfg == nil {
		return time.Hour
	}

	// Check for tenant-specific TTL overrides
	if cfg.TenantTTLOverrides != nil {
		if ttl, exists := cfg.TenantTTLOverrides[tenantID]; exists {
			return ttl
		}
	}

	// Use default TTL or strategy-specific TTL (falling back safely when unset)
	switch cm.getActiveStrategy() {
	case StrategySemantic:
		if cfg.SemanticTTL > 0 {
			return cfg.SemanticTTL
		}
	}
	if cfg.DefaultTTL > 0 {
		return cfg.DefaultTTL
	}
	return time.Hour
}

func (cm *CacheManager) getActiveStrategy() CacheStrategy {
	if cm.strategy == StrategyAdaptive && cm.adaptiveState != nil {
		cm.adaptiveState.mutex.RLock()
		defer cm.adaptiveState.mutex.RUnlock()
		return cm.adaptiveState.CurrentStrategy
	}
	return cm.strategy
}

func (cm *CacheManager) initializeBackend() error {
	switch cm.backend {
	case BackendRedis, BackendMultiTier:
		if cm.valkeyClient == nil {
			vc, err := NewValkeyClient(cm.config.RedisConfig)
			if err != nil {
				return err
			}
			cm.valkeyClient = vc
			cm.ownsValkey = true
		}
		if cm.logger != nil {
			if cm.backend == BackendRedis {
				cm.logger.Info("Valkey/Redis cache backend initialized")
			} else {
				cm.logger.Info("Multi-tier (L1 memory + L2 Valkey/Redis) cache backend initialized")
			}
		}
	default:
		if cm.logger != nil {
			cm.logger.Info("Memory cache backend initialized")
		}
	}
	return nil
}

func (cm *CacheManager) startBackgroundServices() {
	// Cleanup service
	cm.cleanupTicker = time.NewTicker(time.Hour)
	go cm.runCleanupService()

	// Metrics service
	if cm.config.EnableMetrics {
		interval := cm.config.MetricsInterval
		if interval <= 0 {
			interval = 5 * time.Minute
		}
		cm.metricsTicker = time.NewTicker(interval)
		go cm.runMetricsService()
	}

	// Adaptive tuning service
	if cm.adaptiveState != nil && cm.config.AdaptiveConfig != nil && cm.config.AdaptiveConfig.EnableAutoTuning {
		go cm.runAdaptiveTuningService()
	}
}

func (cm *CacheManager) runCleanupService() {
	for {
		select {
		case <-cm.cleanupTicker.C:
			cm.performCleanup()
		case <-cm.stopChan:
			return
		}
	}
}

func (cm *CacheManager) runMetricsService() {
	for {
		select {
		case <-cm.metricsTicker.C:
			cm.recordMetrics()
		case <-cm.stopChan:
			return
		}
	}
}

func (cm *CacheManager) runAdaptiveTuningService() {
	cfg := cm.getConfig()
	interval := time.Hour
	if cfg != nil && cfg.AdaptiveConfig != nil && cfg.AdaptiveConfig.TuningInterval > 0 {
		interval = cfg.AdaptiveConfig.TuningInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			cm.performAdaptiveTuning()
		case <-cm.stopChan:
			return
		}
	}
}

func (cm *CacheManager) performCleanup() {
	cm.mutex.Lock()

	now := time.Now()
	expiredKeys := make([]string, 0)

	// Find expired entries
	for key, entry := range cm.memoryCache {
		if now.After(entry.ExpiresAt) {
			expiredKeys = append(expiredKeys, key)
		}
	}

	// Remove expired entries
	for _, key := range expiredKeys {
		cm.removeSemanticEntryLocked(cm.memoryCache[key])
		delete(cm.memoryCache, key)
		cm.removeFromAccessOrder(key)
	}

	// Clean expired vectors in semantic buckets
	for bk, bucket := range cm.semanticIndex {
		for k, vec := range bucket.entries {
			if now.After(vec.ExpiresAt) {
				bucket.remove(k)
			}
		}
		if len(bucket.entries) == 0 {
			delete(cm.semanticIndex, bk)
		}
	}

	// Clean expired stream, embedding, and vector cache entries
	for key, entry := range cm.streamCache {
		if now.After(entry.ExpiresAt) {
			delete(cm.streamCache, key)
			cm.streamOrder.remove(key)
		}
	}
	for key, entry := range cm.embeddingCache {
		if now.After(entry.ExpiresAt) {
			delete(cm.embeddingCache, key)
			cm.embeddingOrder.remove(key)
		}
	}
	for key, entry := range cm.vectorCache {
		if now.After(entry.ExpiresAt) {
			delete(cm.vectorCache, key)
			cm.vectorOrder.remove(key)
		}
	}

	// Enforce memory limits
	evictedOverflow := int64(0)
	maxEntries := cm.l1MaxEntriesLocked()
	if maxEntries > 0 && int64(len(cm.memoryCache)) > maxEntries {
		evictedOverflow = int64(len(cm.memoryCache)) - maxEntries
		cm.evictOldestEntries(evictedOverflow)
	}

	expiredCount := len(expiredKeys)
	cm.statEvictions.Add(int64(expiredCount) + evictedOverflow)
	cm.mutex.Unlock()

	if expiredCount > 0 && cm.logger != nil {
		cm.logger.Infow("Cache cleanup completed", "expired_entries", expiredCount)
	}
}

func (cm *CacheManager) recordMetrics() {
	if cm.monitor == nil {
		return
	}

	stats := cm.GetStats()

	// Record cache metrics
	metrics := []*monitoring.Metric{
		{
			Name:      "cache_hits_total",
			Type:      monitoring.MetricTypeCounter,
			Value:     float64(stats.Hits),
			Timestamp: time.Now(),
		},
		{
			Name:      "cache_misses_total",
			Type:      monitoring.MetricTypeCounter,
			Value:     float64(stats.Misses),
			Timestamp: time.Now(),
		},
		{
			Name:      "cache_hit_rate",
			Type:      monitoring.MetricTypeGauge,
			Value:     stats.HitRate,
			Timestamp: time.Now(),
		},
		{
			Name:      "cache_entries_total",
			Type:      monitoring.MetricTypeGauge,
			Value:     float64(stats.TotalEntries),
			Timestamp: time.Now(),
		},
		{
			Name:      "cache_memory_usage_mb",
			Type:      monitoring.MetricTypeGauge,
			Value:     stats.MemoryUsageMB,
			Timestamp: time.Now(),
		},
	}

	for _, metric := range metrics {
		if err := cm.monitor.RecordMetric(metric); err != nil {
			cm.logger.Warnw("Failed to record cache metric", "error", err)
		}
	}
}

func (cm *CacheManager) removeFromAccessOrder(key string) {
	cm.accessOrder.remove(key)
}

func (cm *CacheManager) evictOldestEntries(count int64) {
	for i := int64(0); i < count; i++ {
		oldestKey, ok := cm.accessOrder.popOldest()
		if !ok {
			break
		}
		if evicted, exists := cm.memoryCache[oldestKey]; exists {
			cm.removeSemanticEntryLocked(evicted)
		}
		delete(cm.memoryCache, oldestKey)
	}
}

// Stop gracefully stops the cache manager. Safe to call multiple times.
func (cm *CacheManager) Stop() {
	if cm == nil {
		return
	}
	cm.stopOnce.Do(func() {
		if cm.stopChan != nil {
			close(cm.stopChan)
		}

		if cm.cleanupTicker != nil {
			cm.cleanupTicker.Stop()
		}
		if cm.metricsTicker != nil {
			cm.metricsTicker.Stop()
		}

		cm.mutex.Lock()
		var toClose ValkeyClient
		if cm.ownsValkey && cm.valkeyClient != nil {
			toClose = cm.valkeyClient
			cm.valkeyClient = nil
			cm.ownsValkey = false
		}
		cm.mutex.Unlock()
		if toClose != nil {
			toClose.Close()
		}

		if cm.logger != nil {
			cm.logger.Info("Cache manager stopped")
		}
	})
}
