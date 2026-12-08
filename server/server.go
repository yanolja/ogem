package server

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/admin"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cache"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/azure"
	"github.com/yanolja/ogem/provider/bedrock"
	"github.com/yanolja/ogem/provider/claude"
	"github.com/yanolja/ogem/provider/cohere"
	"github.com/yanolja/ogem/provider/groq"
	"github.com/yanolja/ogem/provider/huggingface"
	"github.com/yanolja/ogem/provider/mistral"
	openaiProvider "github.com/yanolja/ogem/provider/openai"
	"github.com/yanolja/ogem/provider/openrouter"
	"github.com/yanolja/ogem/provider/studio"
	"github.com/yanolja/ogem/provider/vclaude"
	"github.com/yanolja/ogem/provider/vertex"
	"github.com/yanolja/ogem/provider/xai"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
	deepcopy "github.com/yanolja/ogem/utils/copy"
)

const (
	defaultInboundRateLimitRPM = 600
	defaultCacheTTL            = 5 * time.Minute
)

type (
	BadRequestError     struct{ error }
	ForbiddenError      struct{ error }
	NotFoundError       struct{ error }
	InternalServerError struct{ error }
	RateLimitError      struct{ error }
	RequestTimeoutError struct{ error }
	UnavailableError    struct{ error }
)

var (
	_ admin.StatsProvider = (*ModelProxy)(nil)
	_ admin.Reloader      = (*ModelProxy)(nil)
)

type ModelProxy struct {
	// Endpoints to use for generating completions.
	endpoints []provider.AiEndpoint

	// Status of the endpoints. Used for latency checking and rate limiting.
	endpointStatus ogem.ProvidersStatus

	// Mutex to synchronize access to mutable runtime state swapped during Reload.
	mutex sync.RWMutex

	// reloadMu serializes concurrent hot-reloads cleanly.
	reloadMu sync.Mutex

	// State manager for rate limiting and caching
	stateManager state.Manager

	// Cleanup function from memory manager if using in-memory state
	cleanup func()

	// Interval to retry when no available endpoints are found.
	retryInterval time.Duration

	// Interval to update the status of the providers.
	pingInterval time.Duration

	// Optional per-request upstream timeout for non-streaming inference calls.
	requestTimeout time.Duration

	// Configuration for the proxy server.
	config *config.Config

	// Optional path/URL to config file used by Reload().
	configPath string

	// Ordered cross-model fallback chains cloned from config.FallbackModels.
	fallbackModels map[string][]string

	// Logger for the proxy server.
	logger *zap.SugaredLogger

	// Auth manager for virtual keys
	authManager auth.Manager

	// Auth gate for constant-time key verification and access control
	authGate *auth.Gate

	// Image downloader for vision support
	imageDownloader *image.Downloader

	// Admin server for management UI
	adminServer *admin.AdminServer

	// Advanced router for intelligent request routing
	router *routing.Router

	// Speculative multi-region request hedging coordinator
	hedgeExecutor *routing.HedgeExecutor

	// Monitoring manager for metrics and observability
	monitor *monitoring.MonitoringManager

	// Security subsystems (optional, enabled via config flags)
	securityManager  *security.SecurityManager
	piiMasker        *security.PIIMasker
	rateLimiter      *security.AdvancedRateLimiter
	tokenRateLimiter *security.AdvancedRateLimiter

	// Intelligent response cache manager (optional, enabled via config.EnableCache)
	cacheManager *cache.CacheManager

	// Per-endpoint 1-minute TPM budget tracker
	tpmTracker     *endpointTPMTracker
	tpmTrackerOnce sync.Once

	// File manager for uploads, fine-tuning, and batch support
	fileManager *files.Manager

	// Fine-tuning job ownership store for tenant isolation
	jobOwners     *jobOwnerStore
	jobOwnersOnce sync.Once

	// Batch job ownership store for tenant isolation
	batchOwners     *jobOwnerStore
	batchOwnersOnce sync.Once

	// Live atomic runtime statistics for AdminServer (admin.StatsProvider)
	startedAt         time.Time
	totalRequests     atomic.Int64
	activeRequests    atomic.Int64
	totalTokens       atomic.Int64
	totalCostMicroUSD atomic.Int64

	shutdownOnce sync.Once
}

// azureDeploymentEndpoint wraps *azure.Endpoint to translate canonical model names
// into operator-configured Azure deployment names without mutating caller requests.
type azureDeploymentEndpoint struct {
	*azure.Endpoint
	deployments map[string]string
}

func (a *azureDeploymentEndpoint) resolveDeployment(model string) string {
	if dep, ok := a.deployments[model]; ok && dep != "" {
		return dep
	}
	return model
}

func (a *azureDeploymentEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if req == nil {
		return a.Endpoint.GenerateChatCompletion(ctx, nil)
	}
	cp := *req
	cp.Model = a.resolveDeployment(req.Model)
	return a.Endpoint.GenerateChatCompletion(ctx, &cp)
}

func (a *azureDeploymentEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if req == nil {
		return a.Endpoint.GenerateChatCompletionStream(ctx, nil)
	}
	cp := *req
	cp.Model = a.resolveDeployment(req.Model)
	return a.Endpoint.GenerateChatCompletionStream(ctx, &cp)
}

func (a *azureDeploymentEndpoint) GenerateEmbedding(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if req == nil {
		return a.Endpoint.GenerateEmbedding(ctx, nil)
	}
	cp := *req
	cp.Model = a.resolveDeployment(req.Model)
	return a.Endpoint.GenerateEmbedding(ctx, &cp)
}

func (a *azureDeploymentEndpoint) GenerateImage(ctx context.Context, req *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if req == nil || req.Model == nil {
		return a.Endpoint.GenerateImage(ctx, req)
	}
	cp := *req
	dep := a.resolveDeployment(*req.Model)
	cp.Model = &dep
	return a.Endpoint.GenerateImage(ctx, &cp)
}

func (a *azureDeploymentEndpoint) TranscribeAudio(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if req == nil {
		return a.Endpoint.TranscribeAudio(ctx, nil)
	}
	cp := *req
	cp.Model = a.resolveDeployment(req.Model)
	return a.Endpoint.TranscribeAudio(ctx, &cp)
}

func (a *azureDeploymentEndpoint) TranslateAudio(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if req == nil {
		return a.Endpoint.TranslateAudio(ctx, nil)
	}
	cp := *req
	cp.Model = a.resolveDeployment(req.Model)
	return a.Endpoint.TranslateAudio(ctx, &cp)
}

func (a *azureDeploymentEndpoint) GenerateSpeech(ctx context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if req == nil {
		return a.Endpoint.GenerateSpeech(ctx, nil)
	}
	cp := *req
	cp.Model = a.resolveDeployment(req.Model)
	return a.Endpoint.GenerateSpeech(ctx, &cp)
}

func (a *azureDeploymentEndpoint) ModerateContent(ctx context.Context, req *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	if req == nil || req.Model == nil {
		return a.Endpoint.ModerateContent(ctx, req)
	}
	cp := *req
	dep := a.resolveDeployment(*req.Model)
	cp.Model = &dep
	return a.Endpoint.ModerateContent(ctx, &cp)
}

// regionAliasEndpoint preserves the configured region label when an underlying provider
// normalizes a generic region key (e.g., "bedrock") to a specific cloud region.
type regionAliasEndpoint struct {
	provider.AiEndpoint
	region string
}

func (r *regionAliasEndpoint) Region() string { return r.region }

func newEndpoint(providerName string, region string, cfg *config.Config) (provider.AiEndpoint, error) {
	switch providerName {
	case "claude":
		if region != "claude" {
			return nil, fmt.Errorf("region is not supported for claude provider")
		}
		return claude.NewEndpoint(cfg.ClaudeApiKey)
	case "mistral":
		if region != "mistral" {
			return nil, fmt.Errorf("region is not supported for mistral provider")
		}
		return mistral.NewEndpoint(region, "", cfg.MistralApiKey)
	case "xai":
		if region != "xai" {
			return nil, fmt.Errorf("region is not supported for xai provider")
		}
		return xai.NewEndpoint(region, "", cfg.XAIApiKey)
	case "groq":
		if region != "groq" {
			return nil, fmt.Errorf("region is not supported for groq provider")
		}
		return groq.NewEndpoint(region, "", cfg.GroqApiKey)
	case "cohere":
		if region != "cohere" {
			return nil, fmt.Errorf("region is not supported for cohere provider")
		}
		return cohere.NewEndpoint(region, "", cfg.CohereApiKey)
	case "openrouter":
		if region != "openrouter" {
			return nil, fmt.Errorf("region is not supported for openrouter provider")
		}
		return openrouter.NewEndpoint(region, "", cfg.OpenRouterApiKey)
	case "vclaude":
		return vclaude.NewEndpoint(cfg.GoogleCloudProject, region)
	case "vertex":
		return vertex.NewEndpoint(cfg.GoogleCloudProject, region)
	case "studio":
		if region != "studio" {
			return nil, fmt.Errorf("region is not supported for studio provider")
		}
		return studio.NewEndpoint(cfg.GenaiStudioApiKey)
	case "openai":
		if region != "openai" {
			return nil, fmt.Errorf("region is not supported for openai provider")
		}
		return openaiProvider.NewEndpoint("openai", "openai", "https://api.openai.com/v1", cfg.OpenAiApiKey)
	case "azure":
		if strings.TrimSpace(cfg.AzureBaseUrl) == "" {
			return nil, fmt.Errorf("azure_base_url is required for azure provider")
		}
		ep, err := azure.NewEndpoint(region, cfg.AzureBaseUrl, cfg.AzureApiKey, cfg.AzureApiVersion)
		if err != nil {
			return nil, err
		}
		if len(cfg.AzureDeployments) > 0 {
			deployments := make(map[string]string, len(cfg.AzureDeployments))
			for k, v := range cfg.AzureDeployments {
				deployments[k] = v
			}
			return &azureDeploymentEndpoint{Endpoint: ep, deployments: deployments}, nil
		}
		return ep, nil
	case "bedrock":
		awsRegion := region
		if awsRegion == "" || awsRegion == bedrock.REGION {
			awsRegion = cfg.BedrockRegion
		}
		ep, err := bedrock.NewEndpoint(awsRegion, cfg.BedrockAccessKeyID, cfg.BedrockSecretAccessKey, cfg.BedrockSessionToken)
		if err != nil {
			return nil, err
		}
		if region != "" && ep.Region() != region {
			return &regionAliasEndpoint{AiEndpoint: ep, region: region}, nil
		}
		return ep, nil
	case "huggingface":
		return huggingface.NewEndpoint(region, cfg.HuggingFaceBaseUrl, cfg.HuggingFaceApiKey)
	default:
		return nil, fmt.Errorf("unsupported provider: %s", providerName)
	}
}

func newCustomEndpoint(providerName string, protocolName string, baseUrl string, apiKeyEnv string, region string) (provider.AiEndpoint, error) {
	switch protocolName {
	case "openai":
		if region != providerName {
			return nil, fmt.Errorf("region is not supported for custom openai provider; region field must match provider name")
		}
		var apiKey string
		if apiKeyEnv != "" {
			val, ok := os.LookupEnv(apiKeyEnv)
			if !ok {
				return nil, fmt.Errorf("environment variable %q is required for custom provider %s", apiKeyEnv, providerName)
			}
			apiKey = val
		}
		return openaiProvider.NewEndpoint(providerName, region, baseUrl, apiKey)
	default:
		return nil, fmt.Errorf("unsupported protocol: %s, only openai is supported", protocolName)
	}
}

// NewAuthManager initializes the virtual key manager according to cfg:
//   - If EnableVirtualKeys is false, returns (nil, nil).
//   - If KeyStorePath is set, uses atomic FileKeyStore persistence (fail-closed on error).
//   - Else if stateManager is a *state.ValkeyManager, uses StateKeyStore persistence (falling back to memory on load error).
//   - Else returns an in-memory MemoryManager.
func NewAuthManager(cfg *config.Config, stateManager state.Manager, logger *zap.SugaredLogger) (auth.Manager, error) {
	if cfg == nil || !cfg.EnableVirtualKeys {
		return nil, nil
	}

	if strings.TrimSpace(cfg.KeyStorePath) != "" {
		store, err := auth.NewFileKeyStore(cfg.KeyStorePath)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize file key store: %w", err)
		}
		mgr, err := auth.NewPersistentMemoryManager(store, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to load persistent virtual keys: %w", err)
		}
		if logger != nil {
			logger.Infow("Virtual keys initialized with file persistence", "path", cfg.KeyStorePath)
		}
		return mgr, nil
	}

	if valkeyMgr, ok := stateManager.(*state.ValkeyManager); ok && valkeyMgr != nil {
		store, err := auth.NewStateKeyStore(valkeyMgr, "", 0)
		if err == nil {
			mgr, loadErr := auth.NewPersistentMemoryManager(store, nil)
			if loadErr == nil {
				if logger != nil {
					logger.Info("Virtual keys initialized with Valkey persistence")
				}
				return mgr, nil
			}
			if logger != nil {
				logger.Warnw("Failed to load virtual keys from Valkey, falling back to in-memory store", "error", loadErr)
			}
		}
	}

	return auth.NewMemoryManager(), nil
}

func buildEndpoints(
	endpointStatus ogem.ProvidersStatus,
	cfg *config.Config,
	imageDownloader *image.Downloader,
	logger *zap.SugaredLogger,
) []provider.AiEndpoint {
	endpoints := make([]provider.AiEndpoint, 0)
	endpointStatus.ForEach(func(
		providerName string,
		providerData ogem.ProviderStatus,
		region string,
		_ ogem.RegionStatus,
		_ []*ogem.SupportedModel,
	) bool {
		var endpoint provider.AiEndpoint
		var err error
		if providerData.BaseUrl == "" {
			endpoint, err = newEndpoint(providerName, region, cfg)
		} else {
			endpoint, err = newCustomEndpoint(
				providerName,
				providerData.Protocol,
				providerData.BaseUrl,
				providerData.ApiKeyEnv,
				region,
			)
		}
		if err != nil {
			if logger != nil {
				logger.Warnw("Failed to create endpoint", "provider", providerName, "region", region, "error", err)
			}
			return false
		}

		if imageDownloader != nil {
			if claudeEndpoint, ok := endpoint.(*claude.Endpoint); ok {
				claudeEndpoint.SetImageDownloader(imageDownloader)
			}
			if studioEndpoint, ok := endpoint.(*studio.Endpoint); ok {
				studioEndpoint.SetImageDownloader(imageDownloader)
			}
			if vclaudeEndpoint, ok := endpoint.(*vclaude.Endpoint); ok {
				vclaudeEndpoint.SetImageDownloader(imageDownloader)
			}
			if vertexEndpoint, ok := endpoint.(*vertex.Endpoint); ok {
				vertexEndpoint.SetImageDownloader(imageDownloader)
			}
		}

		endpoints = append(endpoints, endpoint)
		return false
	})
	return endpoints
}

func parseHedgePolicy(hc *config.HedgeConfig) (routing.HedgePolicy, error) {
	if hc == nil {
		return routing.HedgePolicy{}, nil
	}
	var delay time.Duration
	if strings.TrimSpace(hc.Delay) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(hc.Delay))
		if err != nil {
			return routing.HedgePolicy{}, fmt.Errorf("invalid hedge delay %q: %w", hc.Delay, err)
		}
		delay = parsed
	}
	return routing.HedgePolicy{
		Enabled:      hc.Enabled,
		Delay:        delay,
		MaxHedgeRate: hc.MaxHedgeRate,
		Adaptive:     hc.Adaptive,
	}, nil
}

func buildAuthGate(cfg *config.Config, authManager auth.Manager) *auth.Gate {
	if cfg == nil {
		return auth.NewGate(auth.GateConfig{VirtualKeys: authManager})
	}
	return auth.NewGate(auth.GateConfig{
		APIKey:               auth.NewSecret(cfg.OgemApiKey),
		MasterKey:            auth.NewSecret(cfg.MasterApiKey),
		VirtualKeys:          authManager,
		EnableVirtualKeys:    cfg.EnableVirtualKeys,
		AllowUnauthenticated: cfg.AllowUnauthenticated,
	})
}

func cloneFallbackModels(src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string][]string, len(src))
	for model, chain := range src {
		trimmedModel := strings.TrimSpace(model)
		if trimmedModel == "" || len(chain) == 0 {
			continue
		}
		copied := make([]string, 0, len(chain))
		for _, target := range chain {
			if t := strings.TrimSpace(target); t != "" {
				copied = append(copied, t)
			}
		}
		if len(copied) > 0 {
			dst[trimmedModel] = copied
		}
	}
	return dst
}

func buildSecuritySubsystems(cfg *config.Config, logger *zap.SugaredLogger) (*security.PIIMasker, *security.AdvancedRateLimiter, *security.AdvancedRateLimiter, error) {
	var piiMasker *security.PIIMasker
	if cfg.EnablePIIMasking || cfg.EnableStreamPIIRedaction {
		var err error
		piiMasker, err = security.NewPIIMasker(security.DefaultPIIMaskingConfig(), logger)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to initialize PII masker: %w", err)
		}
	}

	var rpmLimiter, tpmLimiter *security.AdvancedRateLimiter
	if cfg.EnableRateLimiting {
		rpm := cfg.RateLimitRPM
		if rpm <= 0 && cfg.RateLimitTPM <= 0 {
			rpm = defaultInboundRateLimitRPM
		}
		if rpm > 0 {
			rpmLimiter = security.NewAdvancedRateLimiter(&security.RateLimitConfig{
				Enabled: true,
				UserLimits: []security.RateLimit{
					{
						Type:   security.RateLimitTypeRequests,
						Limit:  int64(rpm),
						Window: time.Minute,
						Action: security.RateLimitActionBlock,
					},
				},
			}, logger)
		}
		if cfg.RateLimitTPM > 0 {
			tpmLimiter = security.NewAdvancedRateLimiter(&security.RateLimitConfig{
				Enabled: true,
				UserLimits: []security.RateLimit{
					{
						Type:   security.RateLimitTypeTokens,
						Limit:  int64(cfg.RateLimitTPM),
						Window: time.Minute,
						Action: security.RateLimitActionBlock,
					},
				},
			}, logger)
		}
	}

	return piiMasker, rpmLimiter, tpmLimiter, nil
}

func buildCacheManager(cfg *config.Config, monitor *monitoring.MonitoringManager, logger *zap.SugaredLogger) (*cache.CacheManager, error) {
	if cfg == nil || !cfg.EnableCache {
		return nil, nil
	}
	ttl := defaultCacheTTL
	if strings.TrimSpace(cfg.CacheTTL) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(cfg.CacheTTL))
		if err != nil {
			return nil, fmt.Errorf("invalid cache_ttl %q: %w", cfg.CacheTTL, err)
		}
		if parsed > 0 {
			ttl = parsed
		}
	}
	cacheCfg := cache.DefaultCacheConfig()
	cacheCfg.Enabled = true
	cacheCfg.Strategy = cache.StrategyExact
	cacheCfg.Backend = cache.BackendMemory
	cacheCfg.DefaultTTL = ttl
	cacheCfg.EnableMetrics = false // Prometheus cache hit/miss metrics are recorded per-request by ModelProxy
	return cache.NewCacheManager(cacheCfg, monitor, logger)
}

func parseDurations(cfg *config.Config) (retryInterval, pingInterval, requestTimeout time.Duration, err error) {
	retryStr := cfg.RetryInterval
	if retryStr == "" {
		retryStr = "1m"
	}
	retryInterval, err = time.ParseDuration(retryStr)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("invalid retry interval: %w", err)
	}

	pingStr := cfg.PingInterval
	if pingStr == "" {
		pingStr = "0"
	}
	pingInterval, err = time.ParseDuration(pingStr)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("invalid ping interval: %w", err)
	}

	if strings.TrimSpace(cfg.RequestTimeout) != "" {
		requestTimeout, err = time.ParseDuration(strings.TrimSpace(cfg.RequestTimeout))
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid request timeout: %w", err)
		}
	}

	return retryInterval, pingInterval, requestTimeout, nil
}

func NewProxyServer(stateManager state.Manager, cleanup func(), cfg *config.Config, authManager auth.Manager, logger *zap.SugaredLogger) (*ModelProxy, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	retryInterval, pingInterval, requestTimeout, err := parseDurations(cfg)
	if err != nil {
		return nil, err
	}

	hedgePolicy, err := parseHedgePolicy(cfg.HedgeConfig)
	if err != nil {
		return nil, err
	}

	// Load custom pricing catalog overrides if configured (fail-closed).
	if strings.TrimSpace(cfg.PricingFile) != "" {
		if err := cost.LoadPricingFile(cfg.PricingFile); err != nil {
			return nil, fmt.Errorf("failed to load pricing file: %w", err)
		}
	}

	// Wire durable virtual-key persistence when virtual keys are enabled and no manager was supplied.
	if authManager == nil && cfg.EnableVirtualKeys {
		authManager, err = NewAuthManager(cfg, stateManager, logger)
		if err != nil {
			return nil, err
		}
	}

	endpointStatus, err := deepcopy.Deep(cfg.Providers)
	if err != nil {
		return nil, fmt.Errorf("failed to deep copy provider status: %w", err)
	}
	if endpointStatus == nil {
		endpointStatus = ogem.ProvidersStatus{}
	}

	var imageDownloader *image.Downloader
	if stateManager != nil {
		imageCache := image.NewStateCacheManager(stateManager)
		imageDownloader = image.NewDownloader(imageCache)
	}

	endpoints := buildEndpoints(endpointStatus, cfg, imageDownloader, logger)

	// Initialize monitoring system (Prometheus metrics exposition & request telemetry).
	var monitor *monitoring.MonitoringManager
	if cfg.EnableMetrics || (cfg.Routing != nil && cfg.Routing.EnableMetrics) {
		monitoringConfig := monitoring.DefaultMonitoringConfig()
		monitor, err = monitoring.NewMonitoringManager(monitoringConfig, logger)
		if err != nil {
			logger.Warnw("Failed to initialize monitoring manager", "error", err)
		}
	}

	// Initialize intelligent router
	var router *routing.Router
	if cfg.Routing != nil {
		router = routing.NewRouter(cfg.Routing, monitor, logger)
	} else {
		router = routing.NewRouter(routing.DefaultRoutingConfig(), monitor, logger)
	}

	// Initialize speculative hedging coordinator
	hedgeExecutor := routing.NewHedgeExecutor(hedgePolicy)

	// Initialize security subsystems (PII masker + inbound rate limiters)
	piiMasker, rateLimiter, tokenRateLimiter, err := buildSecuritySubsystems(cfg, logger)
	if err != nil {
		shutdownEndpoints(endpoints, logger)
		return nil, err
	}

	// Initialize intelligent cache manager if enabled
	cacheManager, err := buildCacheManager(cfg, monitor, logger)
	if err != nil {
		if rateLimiter != nil {
			_ = rateLimiter.Close()
		}
		if tokenRateLimiter != nil {
			_ = tokenRateLimiter.Close()
		}
		shutdownEndpoints(endpoints, logger)
		return nil, err
	}

	// Initialize authentication gate (fail-closed by default unless AllowUnauthenticated=true)
	authGate := buildAuthGate(cfg, authManager)

	// Initialize file manager for uploads, fine-tuning, and batch API support
	fileManager, err := files.NewManager(cfg.FileStorageDir, logger)
	if err != nil {
		if cacheManager != nil {
			cacheManager.Stop()
		}
		if rateLimiter != nil {
			_ = rateLimiter.Close()
		}
		if tokenRateLimiter != nil {
			_ = tokenRateLimiter.Close()
		}
		shutdownEndpoints(endpoints, logger)
		return nil, fmt.Errorf("failed to initialize file manager: %w", err)
	}

	proxy := &ModelProxy{
		endpoints:        endpoints,
		endpointStatus:   endpointStatus,
		stateManager:     stateManager,
		cleanup:          cleanup,
		retryInterval:    retryInterval,
		pingInterval:     pingInterval,
		requestTimeout:   requestTimeout,
		config:           cfg,
		fallbackModels:   cloneFallbackModels(cfg.FallbackModels),
		logger:           logger,
		authManager:      authManager,
		authGate:         authGate,
		imageDownloader:  imageDownloader,
		router:           router,
		hedgeExecutor:    hedgeExecutor,
		monitor:          monitor,
		piiMasker:        piiMasker,
		rateLimiter:      rateLimiter,
		tokenRateLimiter: tokenRateLimiter,
		cacheManager:     cacheManager,
		tpmTracker:       newEndpointTPMTracker(),
		fileManager:      fileManager,
		startedAt:        time.Now(),
	}

	proxy.jobOwners = newJobOwnerStore(proxy.ownerStorePath("fine_tuning_owners.json"))
	proxy.batchOwners = newJobOwnerStore(proxy.ownerStorePath("batch_owners.json"))

	// Dynamic master guard delegates to current authGate so hot-reloads update master auth immediately.
	dynamicMasterGuard := auth.GuardFunc(func(r *http.Request) auth.Decision {
		return proxy.getAuthGate().AuthorizeMaster(r)
	})
	adminServer := admin.NewAdminServer(authManager, dynamicMasterGuard)
	adminServer.SetStatsProvider(proxy)
	adminServer.SetReloader(proxy)
	proxy.adminServer = adminServer

	return proxy, nil
}

// SetConfigPath records the config file path/URL used by Reload() for SIGHUP and POST /admin/api/reload.
func (s *ModelProxy) SetConfigPath(path string) {
	s.mutex.Lock()
	s.configPath = strings.TrimSpace(path)
	s.mutex.Unlock()
}

// Reload atomically hot-reloads configuration from the configured path without dropping
// live traffic. If the new config or pricing file is invalid, Reload fails closed and leaves
// the currently running state completely untouched.
func (s *ModelProxy) Reload(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	s.mutex.RLock()
	cfgPath := s.configPath
	currentAuthManager := s.authManager
	currentMonitor := s.monitor
	currentDownloader := s.imageDownloader
	s.mutex.RUnlock()

	if cfgPath == "" {
		return fmt.Errorf("config path is not configured")
	}

	newCfg, err := config.LoadConfig(cfgPath, s.logger)
	if err != nil {
		return fmt.Errorf("failed to load updated config: %w", err)
	}

	retryInterval, pingInterval, requestTimeout, err := parseDurations(newCfg)
	if err != nil {
		return err
	}

	newHedgePolicy, err := parseHedgePolicy(newCfg.HedgeConfig)
	if err != nil {
		return err
	}

	newStatus, err := deepcopy.Deep(newCfg.Providers)
	if err != nil {
		return fmt.Errorf("failed to copy reloaded provider status: %w", err)
	}
	if newStatus == nil {
		newStatus = ogem.ProvidersStatus{}
	}

	if strings.TrimSpace(newCfg.PricingFile) != "" {
		if err := cost.LoadPricingFile(newCfg.PricingFile); err != nil {
			return fmt.Errorf("failed to reload pricing file: %w", err)
		}
	}

	newPIIMasker, newRateLimiter, newTokenRateLimiter, err := buildSecuritySubsystems(newCfg, s.logger)
	if err != nil {
		return err
	}

	newCacheManager, err := buildCacheManager(newCfg, currentMonitor, s.logger)
	if err != nil {
		if newRateLimiter != nil {
			_ = newRateLimiter.Close()
		}
		if newTokenRateLimiter != nil {
			_ = newTokenRateLimiter.Close()
		}
		return err
	}

	newEndpoints := buildEndpoints(newStatus, newCfg, currentDownloader, s.logger)
	newAuthGate := buildAuthGate(newCfg, currentAuthManager)
	newFallbacks := cloneFallbackModels(newCfg.FallbackModels)

	if s.router != nil && newCfg.Routing != nil {
		patch := routing.ConfigPatch{}
		if routing.IsValidStrategy(newCfg.Routing.Strategy) {
			strategy := newCfg.Routing.Strategy
			patch.Strategy = &strategy
		}
		if routing.IsValidStrategy(newCfg.Routing.FallbackStrategy) {
			fb := newCfg.Routing.FallbackStrategy
			patch.FallbackStrategy = &fb
		}
		if len(newCfg.Routing.EndpointWeights) > 0 {
			patch.EndpointWeights = newCfg.Routing.EndpointWeights
		}
		if _, patchErr := s.router.UpdateConfig(patch); patchErr != nil && s.logger != nil {
			s.logger.Warnw("Failed to apply reloaded routing config patch", "error", patchErr)
		}
	}

	// Atomically swap live state under exclusive write lock.
	s.mutex.Lock()
	oldEndpoints := s.endpoints
	oldRateLimiter := s.rateLimiter
	oldTokenRateLimiter := s.tokenRateLimiter
	oldCacheManager := s.cacheManager

	s.endpoints = newEndpoints
	s.endpointStatus = newStatus
	s.config = newCfg
	s.retryInterval = retryInterval
	s.pingInterval = pingInterval
	s.requestTimeout = requestTimeout
	s.authGate = newAuthGate
	s.fallbackModels = newFallbacks
	s.piiMasker = newPIIMasker
	s.rateLimiter = newRateLimiter
	s.tokenRateLimiter = newTokenRateLimiter
	s.cacheManager = newCacheManager
	s.mutex.Unlock()

	if s.hedgeExecutor != nil {
		s.hedgeExecutor.UpdatePolicy(newHedgePolicy)
	}

	// Cleanly retire replaced resources outside the lock.
	shutdownEndpoints(oldEndpoints, s.logger)
	if oldRateLimiter != nil {
		_ = oldRateLimiter.Close()
	}
	if oldTokenRateLimiter != nil {
		_ = oldTokenRateLimiter.Close()
	}
	if oldCacheManager != nil {
		oldCacheManager.Stop()
	}

	if s.logger != nil {
		s.logger.Infow("Configuration reloaded successfully", "endpoints", len(newEndpoints))
	}
	return nil
}

// Stats returns an atomic, point-in-time snapshot of proxy runtime statistics for AdminServer.
func (s *ModelProxy) Stats() admin.StatsSnapshot {
	s.mutex.RLock()
	epCount := len(s.endpoints)
	s.mutex.RUnlock()

	return admin.StatsSnapshot{
		TotalRequests:  s.totalRequests.Load(),
		ActiveRequests: s.activeRequests.Load(),
		TotalTokens:    s.totalTokens.Load(),
		TotalCostUSD:   float64(s.totalCostMicroUSD.Load()) / 1_000_000.0,
		EndpointCount:  epCount,
	}
}

func (s *ModelProxy) recordCompletedStats(tokens int64, costUSD float64) {
	if tokens > 0 {
		s.totalTokens.Add(tokens)
	}
	if costUSD > 0 && !math.IsNaN(costUSD) && !math.IsInf(costUSD, 0) {
		micro := int64(math.Round(costUSD * 1_000_000.0))
		if micro > 0 {
			s.totalCostMicroUSD.Add(micro)
		}
	}
}

func (s *ModelProxy) PingInterval() time.Duration {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.pingInterval
}

func (s *ModelProxy) StartPingLoop(ctx context.Context) {
	interval := s.PingInterval()
	if interval <= 0 {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Populate initial latency measurements without waiting for the first tick.
	s.pingAllEndpoints(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pingAllEndpoints(ctx)
		}
	}
}

func shutdownEndpoints(endpoints []provider.AiEndpoint, logger *zap.SugaredLogger) {
	for _, ep := range endpoints {
		if ep == nil {
			continue
		}
		if err := ep.Shutdown(); err != nil && logger != nil {
			logger.Warnw("Failed to shutdown endpoint", "provider", ep.Provider(), "region", ep.Region(), "error", err)
		}
	}
}

// Shutdown gracefully closes all proxy subsystems and endpoints idempotently.
func (s *ModelProxy) Shutdown() {
	if s == nil {
		return
	}
	s.shutdownOnce.Do(func() {
		if s.logger != nil {
			s.logger.Info("Shutting down ModelProxy")
		}

		s.mutex.RLock()
		endpoints := make([]provider.AiEndpoint, len(s.endpoints))
		copy(endpoints, s.endpoints)
		monitor := s.monitor
		secMgr := s.securityManager
		rl := s.rateLimiter
		trl := s.tokenRateLimiter
		cm := s.cacheManager
		s.mutex.RUnlock()

		if monitor != nil {
			if err := monitor.Close(); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to close monitoring manager", "error", err)
			}
		}
		if secMgr != nil {
			if err := secMgr.Close(); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to close security manager", "error", err)
			}
		}
		if rl != nil {
			_ = rl.Close()
		}
		if trl != nil {
			_ = trl.Close()
		}
		if cm != nil {
			cm.Stop()
		}
		if s.cleanup != nil {
			s.cleanup()
		}
		if closer, ok := s.stateManager.(io.Closer); ok && closer != nil {
			_ = closer.Close()
		}
		shutdownEndpoints(endpoints, s.logger)
	})
}

// RegisterAdminRoutes registers admin UI and reload API routes guarded by the master key.
func (s *ModelProxy) RegisterAdminRoutes(mux *http.ServeMux) {
	if s.adminServer != nil {
		s.adminServer.RegisterRoutes(mux)
	}
}

// RegisterRoutingRoutes registers routing API routes guarded by the master key.
func (s *ModelProxy) RegisterRoutingRoutes(mux *http.ServeMux) {
	if s.router != nil {
		dynamicMasterGuard := auth.GuardFunc(func(r *http.Request) auth.Decision {
			return s.getAuthGate().AuthorizeMaster(r)
		})
		apiHandler := routing.NewAPIHandler(s.router, dynamicMasterGuard, s.logger)
		apiHandler.RegisterRoutes(mux)
	}
}

func (s *ModelProxy) getRateLimiter() *security.AdvancedRateLimiter {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.rateLimiter
}

func (s *ModelProxy) getTokenRateLimiter() *security.AdvancedRateLimiter {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.tokenRateLimiter
}

func (s *ModelProxy) getPIIMasker() (*security.PIIMasker, bool, bool) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	if s.config == nil {
		return s.piiMasker, false, false
	}
	return s.piiMasker, s.config.EnablePIIMasking, s.config.EnableStreamPIIRedaction
}

func (s *ModelProxy) getCacheManager() *cache.CacheManager {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.cacheManager
}

func (s *ModelProxy) getRequestTimeout() time.Duration {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.requestTimeout
}

func (s *ModelProxy) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := s.getRequestTimeout()
	if timeout <= 0 {
		return ctx, func() {}
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}
