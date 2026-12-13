package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-json"
	"github.com/gorilla/mux"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/a2a"
	"github.com/yanolja/ogem/admin"
	"github.com/yanolja/ogem/alerting"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/cache"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/diagnostics"
	"github.com/yanolja/ogem/enterpriseapi"
	"github.com/yanolja/ogem/extension"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/mcp"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/oauthpool"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/passthrough"
	"github.com/yanolja/ogem/payload"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/azure"
	"github.com/yanolja/ogem/provider/bedrock"
	"github.com/yanolja/ogem/provider/bfl"
	"github.com/yanolja/ogem/provider/claude"
	"github.com/yanolja/ogem/provider/cohere"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/provider/deepgram"
	"github.com/yanolja/ogem/provider/elevenlabs"
	"github.com/yanolja/ogem/provider/groq"
	"github.com/yanolja/ogem/provider/huggingface"
	"github.com/yanolja/ogem/provider/mistral"
	"github.com/yanolja/ogem/provider/modelgarden"
	openaiProvider "github.com/yanolja/ogem/provider/openai"
	"github.com/yanolja/ogem/provider/openrouter"
	"github.com/yanolja/ogem/provider/studio"
	"github.com/yanolja/ogem/provider/vclaude" //nolint:staticcheck // SA1019: retained for backwards-compatible legacy vclaude configs.
	"github.com/yanolja/ogem/provider/vertex"
	"github.com/yanolja/ogem/provider/watsonx"
	"github.com/yanolja/ogem/provider/xai"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/secrets"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/store"
	"github.com/yanolja/ogem/tenancy"
	deepcopy "github.com/yanolja/ogem/utils/copy"
)

const (
	defaultInboundRateLimitRPM = 600
	defaultCacheTTL            = 5 * time.Minute
	spendLogQueueCapacity      = 4096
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

func (e BadRequestError) Unwrap() error     { return e.error }
func (e ForbiddenError) Unwrap() error      { return e.error }
func (e NotFoundError) Unwrap() error       { return e.error }
func (e InternalServerError) Unwrap() error { return e.error }
func (e RateLimitError) Unwrap() error      { return e.error }
func (e RequestTimeoutError) Unwrap() error { return e.error }
func (e UnavailableError) Unwrap() error    { return e.error }

// GuardrailBlockedError represents a content-policy block from the guardrails pipeline.
type GuardrailBlockedError struct {
	Status int
	Reason string
}

func (e GuardrailBlockedError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	return "request blocked by guardrail policy"
}

var (
	_ admin.StatsProvider           = (*ModelProxy)(nil)
	_ admin.Reloader                = (*ModelProxy)(nil)
	_ admin.ProviderCatalogProvider = (*ModelProxy)(nil)
	_ admin.AccountStatusProvider   = (*ModelProxy)(nil)
)

type ModelProxy struct {
	// Endpoints to use for generating completions.
	endpoints []provider.AiEndpoint

	// Status of the endpoints. Used for latency checking and rate limiting.
	endpointStatus ogem.ProvidersStatus

	// Precomputed immutable exact configured model lookup index ("provider\x00region\x00model").
	exactModels map[string]struct{}

	// Lock-free pre-indexed routing snapshot and read-mostly runtime snapshot.
	routingSnap atomic.Pointer[routingSnapshot]
	runtimeSnap atomic.Pointer[runtimeSnapshot]

	// Programmatically registered in-process custom endpoints preserved across Reload().
	customEndpoints []customEndpointRegistration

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

	// CLIProxyAPI-style exact/glob model alias resolver and OpenRouter @preset/<slug> registry.
	modelAliases    *routing.ModelAliasResolver
	presets         *routing.PresetRegistry
	residencyGroups *routing.ResidencyRegistry

	// Async billing usage callback, proactive alerting monitor, Vertex AI batch client, and HTTP passthrough router.
	usageCallback *billing.CallbackDispatcher
	alertMonitor  *alerting.Monitor
	vertexBatch   *vertex.VertexBatchClient
	passthrough   *passthroughRouter
	bgCancel      context.CancelFunc

	// Lock-free round-robin counter for multi-account native pools.
	accountRRIdx atomic.Uint64

	// Logger for the proxy server.
	logger   *zap.SugaredLogger
	debugLog bool

	// Auth manager for virtual keys
	authManager auth.Manager

	// Auth gate for constant-time key verification and access control
	authGate *auth.Gate

	// Optional generic OIDC browser SSO authenticator
	oidcAuth *auth.OIDCAuthenticator

	// Optional JWT bearer token manager (HS256 / RS256)
	jwtManager *auth.JWTManager

	// Image downloader for vision support
	imageDownloader *image.Downloader

	// Admin server for management UI
	adminServer *admin.AdminServer

	// Advanced router for intelligent request routing
	router *routing.Router

	// Speculative multi-region request hedging coordinator
	hedgeExecutor *routing.HedgeExecutor

	// Per-endpoint 3-state circuit breakers
	circuitBreakers *routing.CircuitBreakerRegistry

	// Pluggable pre/post/stream content guardrails pipeline
	guardrails       *guardrails.Pipeline
	guardrailsCloser io.Closer

	// Aggregated MCP tool gateway (/v1/mcp, /v1/mcp/tools)
	mcpGateway *mcp.Gateway

	// WebSocket Realtime API proxy (/v1/realtime)
	realtimeProxy *protocol.RealtimeProxy

	// Bounded tenant-isolated Responses API & OpenRouter generation store
	responseStore     protocol.ResponseStorage
	responseStoreOnce sync.Once

	// Active in-flight /v1/responses cancellations keyed by response ID
	inflightRespMu sync.Mutex
	inflightResps  map[string]*inflightResponse

	// Optional multi-tenant manager for control-plane tenancy API and inference admission
	tenantManager *tenancy.TenantManager

	// Monitoring manager for metrics and observability
	monitor *monitoring.MonitoringManager

	// Security subsystems (optional, enabled via config flags)
	securityManager        *security.SecurityManager
	piiMasker              *security.PIIMasker
	rateLimiter            *security.AdvancedRateLimiter
	tokenRateLimiter       *security.AdvancedRateLimiter
	activeTokenRateLimiter *security.AdvancedRateLimiter

	// Intelligent response cache manager and control-plane API (optional, enabled via config.EnableCache)
	cacheManager *cache.CacheManager
	cacheAPI     *cache.CacheAPI

	// Tracks endpoints whose most recent health ping failed (key: "provider/region")
	pingUnhealthy map[string]bool

	// Monotonic policy epoch bumped on runtime SetGuardrails updates for cache invalidation
	policyEpoch atomic.Uint64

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

	// Durable bidirectional local <-> upstream file ID mapping for Batch & Fine-Tuning staging
	upstreamFiles     *upstreamFileMappingStore
	upstreamFilesOnce sync.Once

	// Bounded, sanitized recent inference activity ring buffer (/v1/activity)
	activity     *activityRing
	activityOnce sync.Once

	// Enterprise control-plane & data-plane subsystems
	sqlStore            *store.Store
	rbacPolicy          *auth.RBACPolicy
	auditLogger         *security.AuditLogger
	contentFilter       *security.ContentFilter
	encryptor           *security.FieldEncryptor
	fallbackPolicy      *routing.FallbackPolicy
	errorClassifier     *routing.ErrorClassifier
	cooldownTracker     *routing.ModelCooldownTracker
	payloadEngine       *payload.Engine
	responsesWSProxy    *protocol.ResponsesWSProxy
	requestSpool        *diagnostics.RequestSpool
	remotePricingSyncer *cost.RemotePricingSyncer
	gcpBillingSyncer    *cost.GCPBillingSyncer
	oauthPool           *oauthpool.Pool
	oauthEndpoints      []provider.AiEndpoint

	// Wave 1/2 enterprise subsystems (SCIM, SAML, Secret Manager, MCP OAuth, A2A, Guardrails PolicyRouter, Cloud Passthroughs, Specialized APIs)
	secretProvider     secrets.Provider
	virtualKeyMirror   *secrets.VirtualKeyMirror
	secretManagerCfg   *secrets.Config
	fallbackSessionMgr *security.SessionManager
	scimHandler        *auth.SCIMHandler
	samlSP             *auth.SAMLServiceProvider
	samlSigner         *samlCookieSigner
	mcpOAuth           *mcp.OAuthServer
	a2aGateway         *a2a.Gateway
	policyRouter       *guardrails.PolicyRouter
	bedrockPassthrough *passthrough.BedrockHandler
	vertexPassthrough  *passthrough.VertexHandler
	liveWSPassthrough  *passthrough.LiveWSHandler
	vectorRAGHandler   *enterpriseapi.VectorRAGHandler
	videosHandler      *enterpriseapi.VideosHandler
	ocrHandler         *enterpriseapi.OCRHandler
	searchHandler      *enterpriseapi.SearchHandler
	promptsHandler     *enterpriseapi.PromptsHandler
	evalsHandler       *enterpriseapi.EvalsHandler

	// Async SpendLog writer (bounded channel, drained on Shutdown)
	spendLogMu     sync.RWMutex
	spendLogCh     chan *store.SpendLog
	spendLogDone   chan struct{}
	spendLogClosed bool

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

func (a *azureDeploymentEndpoint) GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	if req == nil {
		return a.Endpoint.GenerateCompletion(ctx, nil)
	}
	cp := *req
	cp.Model = a.resolveDeployment(req.Model)
	return a.Endpoint.GenerateCompletion(ctx, &cp)
}

func (a *azureDeploymentEndpoint) EditImage(ctx context.Context, req *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
	if req == nil {
		return a.Endpoint.EditImage(ctx, nil)
	}
	cp := *req
	cp.Model = a.resolveDeployment(req.Model)
	return a.Endpoint.EditImage(ctx, &cp)
}

var (
	_ provider.TextCompletionEndpoint     = (*azureDeploymentEndpoint)(nil)
	_ provider.ImageEditEndpoint          = (*azureDeploymentEndpoint)(nil)
	_ provider.BatchEndpoint              = (*azureDeploymentEndpoint)(nil)
	_ provider.FileStagingEndpoint        = (*azureDeploymentEndpoint)(nil)
	_ provider.FineTuningExtendedEndpoint = (*azureDeploymentEndpoint)(nil)
)

type inflightResponse struct {
	ownerID string
	cancel  context.CancelFunc
	model   string
}

// regionAliasEndpoint preserves the configured region label when an underlying provider
// normalizes a generic region key (e.g., "bedrock") to a specific cloud region or when
// multi-account native keys are materialized under distinct account regions (region#acct-N).
type regionAliasEndpoint struct {
	provider.AiEndpoint
	region string
}

func (r *regionAliasEndpoint) Region() string { return r.region }

func unwrapEndpoint(ep provider.AiEndpoint) provider.AiEndpoint {
	for {
		alias, ok := ep.(*regionAliasEndpoint)
		if !ok || alias == nil || alias.AiEndpoint == nil {
			return ep
		}
		ep = alias.AiEndpoint
	}
}

func baseRegionName(region string) string {
	if base, _, ok := strings.Cut(region, "#acct-"); ok {
		return base
	}
	return region
}

func isNativeAPIKeyProvider(providerName string) bool {
	switch providerName {
	case "openai", "claude", "studio", "cohere", "groq", "mistral", "xai",
		"openrouter", "huggingface", "elevenlabs", "deepgram", "bfl", "azure", "watsonx":
		return true
	default:
		return false
	}
}

func supportsNativeCredentialPool(providerName string) bool {
	switch providerName {
	case "openai", "claude", "openrouter", "groq", "mistral", "xai", "cohere", "studio", "azure", "huggingface":
		return true
	default:
		return false
	}
}

func parseCredentialStrategy(cfg *config.Config) (provider.CredentialSelectionStrategy, error) {
	if cfg == nil {
		return provider.CredentialStrategyFillFirst, nil
	}
	switch strings.ToLower(strings.TrimSpace(cfg.CredentialStrategy)) {
	case "", "fill_first", "fill-first":
		return provider.CredentialStrategyFillFirst, nil
	case "weighted":
		return provider.CredentialStrategyWeighted, nil
	case "round_robin", "round-robin":
		return provider.CredentialStrategyRoundRobin, nil
	default:
		return "", fmt.Errorf("invalid credential_strategy %q (expected fill_first, weighted, or round_robin)", cfg.CredentialStrategy)
	}
}

func lookupProviderCredentials(cfg *config.Config, providerName string) ([]provider.CredentialConfig, bool) {
	if cfg == nil || len(cfg.ProviderCredentials) == 0 {
		return nil, false
	}
	var raw []provider.CredentialConfig
	if list, ok := cfg.ProviderCredentials[providerName]; ok && len(list) > 0 {
		raw = list
	} else {
		for k, list := range cfg.ProviderCredentials {
			if strings.EqualFold(strings.TrimSpace(k), providerName) && len(list) > 0 {
				raw = list
				break
			}
		}
	}
	if len(raw) == 0 {
		return nil, false
	}
	hasEnabled := false
	for _, c := range raw {
		if c.IsEnabled() {
			hasEnabled = true
			break
		}
	}
	if !hasEnabled {
		return nil, false
	}
	return raw, true
}

func lookupProviderBaseURL(cfg *config.Config, providerName string) string {
	if cfg == nil || len(cfg.ProviderBaseURLs) == 0 {
		return ""
	}
	if raw, ok := cfg.ProviderBaseURLs[providerName]; ok && strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw)
	}
	for k, raw := range cfg.ProviderBaseURLs {
		if strings.EqualFold(strings.TrimSpace(k), providerName) && strings.TrimSpace(raw) != "" {
			return strings.TrimSpace(raw)
		}
	}
	return ""
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func newNativeCredentialPoolEndpoint(
	providerName string,
	region string,
	creds []provider.CredentialConfig,
	strategy provider.CredentialSelectionStrategy,
	cfg *config.Config,
	imageDownloader *image.Downloader,
) (provider.AiEndpoint, error) {
	switch providerName {
	case "claude", "mistral", "xai", "groq", "cohere", "openrouter", "studio", "openai":
		if region != providerName {
			return nil, fmt.Errorf("region is not supported for %s provider", providerName)
		}
	}

	factory := func(cred provider.CredentialConfig, client, streamClient *http.Client) (provider.AiEndpoint, error) {
		apiKey := strings.TrimSpace(cred.APIKey)
		if apiKey == "" {
			return nil, fmt.Errorf("%s API key is required", providerName)
		}
		var (
			ep  provider.AiEndpoint
			err error
		)
		switch providerName {
		case "openai":
			baseURL := firstNonEmptyString(cred.BaseURL, lookupProviderBaseURL(cfg, "openai"), "https://api.openai.com/v1")
			oaiEP, oaiErr := openaiProvider.NewEndpoint("openai", region, baseURL, apiKey)
			if oaiErr != nil {
				return nil, oaiErr
			}
			if org := strings.TrimSpace(cfg.OpenAiOrganization); org != "" {
				oaiEP.SetOrganization(org)
			}
			if proj := strings.TrimSpace(cfg.OpenAiProject); proj != "" {
				oaiEP.SetProject(proj)
			}
			oaiEP.SetHTTPClients(client, streamClient)
			ep = oaiEP
		case "claude":
			clEP, clErr := claude.NewEndpoint(apiKey)
			if clErr != nil {
				return nil, clErr
			}
			attachImageDownloader(clEP, imageDownloader)
			clEP.SetHTTPClients(client, streamClient)
			ep = clEP
		case "openrouter":
			baseURL := firstNonEmptyString(cred.BaseURL, lookupProviderBaseURL(cfg, "openrouter"))
			orEP, orErr := openrouter.NewEndpoint(region, baseURL, apiKey)
			if orErr != nil {
				return nil, orErr
			}
			orEP.SetHTTPClients(client, streamClient)
			ep = orEP
		case "groq":
			baseURL := firstNonEmptyString(cred.BaseURL, lookupProviderBaseURL(cfg, "groq"))
			gqEP, gqErr := groq.NewEndpoint(region, baseURL, apiKey)
			if gqErr != nil {
				return nil, gqErr
			}
			gqEP.SetHTTPClients(client, streamClient)
			ep = gqEP
		case "mistral":
			baseURL := firstNonEmptyString(cred.BaseURL, lookupProviderBaseURL(cfg, "mistral"))
			msEP, msErr := mistral.NewEndpoint(region, baseURL, apiKey)
			if msErr != nil {
				return nil, msErr
			}
			msEP.SetHTTPClients(client, streamClient)
			ep = msEP
		case "xai":
			baseURL := firstNonEmptyString(cred.BaseURL, lookupProviderBaseURL(cfg, "xai"))
			xEP, xErr := xai.NewEndpoint(region, baseURL, apiKey)
			if xErr != nil {
				return nil, xErr
			}
			xEP.SetHTTPClients(client, streamClient)
			ep = xEP
		case "cohere":
			baseURL := firstNonEmptyString(cred.BaseURL, lookupProviderBaseURL(cfg, "cohere"))
			coEP, coErr := cohere.NewEndpoint(region, baseURL, apiKey)
			if coErr != nil {
				return nil, coErr
			}
			coEP.SetHTTPClients(client, streamClient)
			ep = coEP
		case "studio":
			stEP, stErr := studio.NewEndpoint(apiKey)
			if stErr != nil {
				return nil, stErr
			}
			attachImageDownloader(stEP, imageDownloader)
			stEP.SetHTTPClients(client, streamClient)
			ep = stEP
		case "azure":
			baseURL := firstNonEmptyString(cred.BaseURL, cfg.AzureBaseUrl, lookupProviderBaseURL(cfg, "azure"))
			if baseURL == "" {
				return nil, fmt.Errorf("azure_base_url is required for azure provider")
			}
			azEP, azErr := azure.NewEndpoint(region, baseURL, apiKey, cfg.AzureApiVersion)
			if azErr != nil {
				return nil, azErr
			}
			azEP.SetHTTPClients(client, streamClient)
			if len(cfg.AzureDeployments) > 0 {
				deployments := make(map[string]string, len(cfg.AzureDeployments))
				for k, v := range cfg.AzureDeployments {
					deployments[k] = v
				}
				ep = &azureDeploymentEndpoint{Endpoint: azEP, deployments: deployments}
			} else {
				ep = azEP
			}
		case "huggingface":
			baseURL := firstNonEmptyString(cred.BaseURL, cfg.HuggingFaceBaseUrl, lookupProviderBaseURL(cfg, "huggingface"))
			hfEP, hfErr := huggingface.NewEndpoint(region, baseURL, apiKey)
			if hfErr != nil {
				return nil, hfErr
			}
			hfEP.SetHTTPClients(client, streamClient)
			ep = hfEP
		default:
			err = fmt.Errorf("provider %q does not support native credential pooling", providerName)
		}
		if err != nil {
			return nil, err
		}
		return ep, nil
	}

	return provider.NewCredentialPoolEndpoint(providerName, region, creds, strategy, factory)
}

func nativeMultiAccountKeys(providerName string, cfg *config.Config) []string {
	if cfg == nil || !isNativeAPIKeyProvider(providerName) {
		return nil
	}
	var rawKeys []string
	if len(cfg.ProviderAPIKeys) > 0 {
		if keys, ok := cfg.ProviderAPIKeys[providerName]; ok && len(keys) > 0 {
			rawKeys = keys
		} else {
			for k, keys := range cfg.ProviderAPIKeys {
				if strings.EqualFold(strings.TrimSpace(k), providerName) && len(keys) > 0 {
					rawKeys = keys
					break
				}
			}
		}
	}
	if len(rawKeys) == 0 && len(cfg.ProviderCredentials) > 0 {
		var creds []provider.CredentialConfig
		if list, ok := cfg.ProviderCredentials[providerName]; ok && len(list) > 0 {
			creds = list
		} else {
			for k, list := range cfg.ProviderCredentials {
				if strings.EqualFold(strings.TrimSpace(k), providerName) && len(list) > 0 {
					creds = list
					break
				}
			}
		}
		for _, c := range creds {
			if c.IsEnabled() && strings.TrimSpace(c.APIKey) != "" {
				rawKeys = append(rawKeys, c.APIKey)
			}
		}
	}
	if len(rawKeys) <= 1 {
		return nil
	}
	seen := make(map[string]struct{}, len(rawKeys))
	out := make([]string, 0, len(rawKeys))
	for _, k := range rawKeys {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) <= 1 {
		return nil
	}
	return out
}

func cloneConfigWithNativeKey(cfg *config.Config, providerName, apiKey string) *config.Config {
	cp := *cfg
	switch providerName {
	case "openai":
		cp.OpenAiApiKey = apiKey
	case "claude":
		cp.ClaudeApiKey = apiKey
	case "studio":
		cp.GenaiStudioApiKey = apiKey
	case "cohere":
		cp.CohereApiKey = apiKey
	case "groq":
		cp.GroqApiKey = apiKey
	case "mistral":
		cp.MistralApiKey = apiKey
	case "xai":
		cp.XAIApiKey = apiKey
	case "openrouter":
		cp.OpenRouterApiKey = apiKey
	case "huggingface":
		cp.HuggingFaceApiKey = apiKey
	case "elevenlabs":
		cp.ElevenLabsApiKey = apiKey
	case "deepgram":
		cp.DeepgramApiKey = apiKey
	case "bfl":
		cp.BflApiKey = apiKey
	case "azure":
		cp.AzureApiKey = apiKey
	case "watsonx":
		cp.WatsonxApiKey = apiKey
	}
	return &cp
}

func attachImageDownloader(endpoint provider.AiEndpoint, imageDownloader *image.Downloader) {
	if imageDownloader == nil || endpoint == nil {
		return
	}
	raw := unwrapEndpoint(endpoint)
	if claudeEndpoint, ok := raw.(*claude.Endpoint); ok {
		claudeEndpoint.SetImageDownloader(imageDownloader)
	}
	if studioEndpoint, ok := raw.(*studio.Endpoint); ok {
		studioEndpoint.SetImageDownloader(imageDownloader)
	}
	if vclaudeEndpoint, ok := raw.(*vclaude.Endpoint); ok { //nolint:staticcheck // SA1019: retained for backwards-compatible legacy vclaude configs.
		vclaudeEndpoint.SetImageDownloader(imageDownloader)
	}
	if vertexEndpoint, ok := raw.(*vertex.Endpoint); ok {
		vertexEndpoint.SetImageDownloader(imageDownloader)
	}
}

func hasBedrockCredentials(cfg *config.Config) bool {
	if cfg != nil && strings.TrimSpace(cfg.BedrockAccessKeyID) != "" && strings.TrimSpace(cfg.BedrockSecretAccessKey) != "" {
		return true
	}
	if strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID")) != "" && strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY")) != "" {
		return true
	}
	for _, envKey := range []string{
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_PROFILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
	} {
		if strings.TrimSpace(os.Getenv(envKey)) != "" {
			return true
		}
	}
	return false
}

func newEndpoint(providerName string, region string, cfg *config.Config) (provider.AiEndpoint, error) {
	return newEndpointWithImageDownloader(providerName, region, cfg, nil)
}

func newEndpointWithImageDownloader(
	providerName string,
	region string,
	cfg *config.Config,
	imageDownloader *image.Downloader,
) (provider.AiEndpoint, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	if creds, ok := lookupProviderCredentials(cfg, providerName); ok {
		strategy, stratErr := parseCredentialStrategy(cfg)
		if stratErr != nil {
			return nil, stratErr
		}
		if supportsNativeCredentialPool(providerName) {
			return newNativeCredentialPoolEndpoint(providerName, region, creds, strategy, cfg, imageDownloader)
		}
		if preset, isPreset := compat.LookupPreset(providerName); isPreset {
			fallbackBaseURL := lookupCompatBaseURL(cfg, preset)
			resolvedCreds := make([]provider.CredentialConfig, len(creds))
			hasAnyOllamaConfig := fallbackBaseURL != ""
			for i, c := range creds {
				cp := c.Clone()
				if strings.TrimSpace(cp.BaseURL) == "" && fallbackBaseURL != "" {
					cp.BaseURL = fallbackBaseURL
				}
				if cp.IsEnabled() && (strings.TrimSpace(cp.BaseURL) != "" || strings.TrimSpace(cp.APIKey) != "") {
					hasAnyOllamaConfig = true
				}
				resolvedCreds[i] = cp
			}
			if preset.Name == "ollama" && !hasAnyOllamaConfig {
				return nil, fmt.Errorf("ollama requires OLLAMA_BASE_URL, OLLAMA_API_KEY, or provider_base_urls.ollama")
			}
			return compat.NewEndpointWithCredentials(preset, region, resolvedCreds, strategy)
		}
	}
	switch providerName {
	case "claude":
		if region != "claude" {
			return nil, fmt.Errorf("region is not supported for claude provider")
		}
		if strings.TrimSpace(cfg.ClaudeApiKey) == "" {
			return nil, fmt.Errorf("claude API key is required")
		}
		return claude.NewEndpoint(cfg.ClaudeApiKey)
	case "mistral":
		if region != "mistral" {
			return nil, fmt.Errorf("region is not supported for mistral provider")
		}
		if strings.TrimSpace(cfg.MistralApiKey) == "" {
			return nil, fmt.Errorf("mistral API key is required")
		}
		return mistral.NewEndpoint(region, "", cfg.MistralApiKey)
	case "xai":
		if region != "xai" {
			return nil, fmt.Errorf("region is not supported for xai provider")
		}
		if strings.TrimSpace(cfg.XAIApiKey) == "" {
			return nil, fmt.Errorf("xai API key is required")
		}
		return xai.NewEndpoint(region, "", cfg.XAIApiKey)
	case "groq":
		if region != "groq" {
			return nil, fmt.Errorf("region is not supported for groq provider")
		}
		if strings.TrimSpace(cfg.GroqApiKey) == "" {
			return nil, fmt.Errorf("groq API key is required")
		}
		return groq.NewEndpoint(region, "", cfg.GroqApiKey)
	case "cohere":
		if region != "cohere" {
			return nil, fmt.Errorf("region is not supported for cohere provider")
		}
		if strings.TrimSpace(cfg.CohereApiKey) == "" {
			return nil, fmt.Errorf("cohere API key is required")
		}
		return cohere.NewEndpoint(region, "", cfg.CohereApiKey)
	case "openrouter":
		if region != "openrouter" {
			return nil, fmt.Errorf("region is not supported for openrouter provider")
		}
		if strings.TrimSpace(cfg.OpenRouterApiKey) == "" {
			return nil, fmt.Errorf("openrouter API key is required")
		}
		return openrouter.NewEndpoint(region, "", cfg.OpenRouterApiKey)
	case "vclaude":
		return vclaude.NewEndpoint(cfg.GoogleCloudProject, region) //nolint:staticcheck // SA1019: retained for backwards-compatible legacy vclaude configs.
	case "vertex":
		return vertex.NewEndpoint(cfg.GoogleCloudProject, region)
	case "studio":
		if region != "studio" {
			return nil, fmt.Errorf("region is not supported for studio provider")
		}
		if strings.TrimSpace(cfg.GenaiStudioApiKey) == "" {
			return nil, fmt.Errorf("studio API key is required")
		}
		return studio.NewEndpoint(cfg.GenaiStudioApiKey)
	case "openai":
		if region != "openai" {
			return nil, fmt.Errorf("region is not supported for openai provider")
		}
		if strings.TrimSpace(cfg.OpenAiApiKey) == "" {
			return nil, fmt.Errorf("openai API key is required")
		}
		ep, err := openaiProvider.NewEndpoint("openai", "openai", "https://api.openai.com/v1", cfg.OpenAiApiKey)
		if err != nil {
			return nil, err
		}
		if org := strings.TrimSpace(cfg.OpenAiOrganization); org != "" {
			ep.SetOrganization(org)
		}
		if proj := strings.TrimSpace(cfg.OpenAiProject); proj != "" {
			ep.SetProject(proj)
		}
		return ep, nil
	case "azure":
		if strings.TrimSpace(cfg.AzureBaseUrl) == "" {
			return nil, fmt.Errorf("azure_base_url is required for azure provider")
		}
		if strings.TrimSpace(cfg.AzureApiKey) == "" {
			return nil, fmt.Errorf("azure API key is required")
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
		if !hasBedrockCredentials(cfg) {
			return nil, fmt.Errorf("AWS credentials are required for bedrock provider")
		}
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
		if strings.TrimSpace(cfg.HuggingFaceApiKey) == "" {
			return nil, fmt.Errorf("huggingface API key is required")
		}
		return huggingface.NewEndpoint(region, cfg.HuggingFaceBaseUrl, cfg.HuggingFaceApiKey)
	case "modelgarden":
		project := strings.TrimSpace(cfg.ModelGardenProject)
		if project == "" {
			return nil, fmt.Errorf("model_garden_project is required for modelgarden provider")
		}
		mgRegion := region
		if mgRegion == "" || mgRegion == "modelgarden" {
			mgRegion = strings.TrimSpace(cfg.ModelGardenRegion)
		}
		if mgRegion == "" {
			mgRegion = modelgarden.GlobalRegion
		}
		var (
			ep  *modelgarden.Endpoint
			err error
		)
		if apiVer := strings.TrimSpace(cfg.ModelGardenAPIVersion); apiVer != "" {
			ep, err = modelgarden.NewEndpointWithAPIVersion(project, mgRegion, apiVer)
		} else {
			ep, err = modelgarden.NewEndpoint(project, mgRegion)
		}
		if err != nil {
			return nil, err
		}
		if region != "" && ep.Region() != region {
			return &regionAliasEndpoint{AiEndpoint: ep, region: region}, nil
		}
		return ep, nil
	case "elevenlabs":
		if strings.TrimSpace(cfg.ElevenLabsApiKey) == "" {
			return nil, fmt.Errorf("elevenlabs API key is required")
		}
		return elevenlabs.NewEndpoint(region, cfg.ElevenLabsBaseUrl, cfg.ElevenLabsApiKey)
	case "deepgram":
		if strings.TrimSpace(cfg.DeepgramApiKey) == "" {
			return nil, fmt.Errorf("deepgram API key is required")
		}
		return deepgram.NewEndpoint(region, cfg.DeepgramBaseUrl, cfg.DeepgramApiKey)
	case "bfl":
		if strings.TrimSpace(cfg.BflApiKey) == "" {
			return nil, fmt.Errorf("bfl API key is required")
		}
		return bfl.NewEndpoint(region, cfg.BflBaseUrl, cfg.BflApiKey)
	case "watsonx":
		if strings.TrimSpace(cfg.WatsonxApiKey) == "" {
			return nil, fmt.Errorf("watsonx API key is required")
		}
		return watsonx.NewEndpointWithConfig(watsonx.Config{
			Region:    region,
			BaseURL:   cfg.WatsonxBaseUrl,
			IAMURL:    cfg.WatsonxIAMUrl,
			APIKey:    cfg.WatsonxApiKey,
			ProjectID: cfg.WatsonxProjectID,
			SpaceID:   cfg.WatsonxSpaceID,
		})
	default:
		if preset, ok := compat.LookupPreset(providerName); ok {
			apiKeys := lookupCompatAPIKeys(cfg, preset)
			baseURL := lookupCompatBaseURL(cfg, preset)
			if preset.Name == "ollama" && baseURL == "" && len(apiKeys) == 0 {
				return nil, fmt.Errorf("ollama requires OLLAMA_BASE_URL, OLLAMA_API_KEY, or provider_base_urls.ollama")
			}
			return compat.NewPresetEndpoint(preset.Name, region, baseURL, apiKeys)
		}
		return nil, fmt.Errorf("unsupported provider: %s", providerName)
	}
}

func lookupCompatAPIKeys(cfg *config.Config, preset compat.Preset) []string {
	if cfg != nil && len(cfg.ProviderAPIKeys) > 0 {
		if keys, ok := cfg.ProviderAPIKeys[preset.Name]; ok && len(keys) > 0 {
			return keys
		}
		for k, keys := range cfg.ProviderAPIKeys {
			if strings.EqualFold(strings.TrimSpace(k), preset.Name) && len(keys) > 0 {
				return keys
			}
		}
	}
	if cfg != nil && len(cfg.ProviderCredentials) > 0 {
		var out []string
		for k, creds := range cfg.ProviderCredentials {
			if strings.EqualFold(strings.TrimSpace(k), preset.Name) {
				for _, c := range creds {
					if c.IsEnabled() && strings.TrimSpace(c.APIKey) != "" {
						out = append(out, strings.TrimSpace(c.APIKey))
					}
				}
				if len(out) > 0 {
					return out
				}
			}
		}
	}
	envPrefix := strings.ToUpper(preset.Name)
	if multi := strings.TrimSpace(os.Getenv(envPrefix + "_API_KEYS")); multi != "" {
		parts := strings.Split(multi, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if single := strings.TrimSpace(os.Getenv(preset.EnvAPIKey)); single != "" {
		return []string{single}
	}
	return nil
}

func lookupCompatBaseURL(cfg *config.Config, preset compat.Preset) string {
	if cfg != nil && len(cfg.ProviderBaseURLs) > 0 {
		if raw, ok := cfg.ProviderBaseURLs[preset.Name]; ok && strings.TrimSpace(raw) != "" {
			return strings.TrimSpace(raw)
		}
		for k, raw := range cfg.ProviderBaseURLs {
			if strings.EqualFold(strings.TrimSpace(k), preset.Name) && strings.TrimSpace(raw) != "" {
				return strings.TrimSpace(raw)
			}
		}
	}
	return strings.TrimSpace(os.Getenv(preset.EnvBaseURL))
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

// isSharedStateManager reports whether sm is a shared multi-replica state backend
// (such as *state.ValkeyManager or another non-local state.Manager implementation).
func isSharedStateManager(sm state.Manager) bool {
	if sm == nil {
		return false
	}
	switch v := sm.(type) {
	case *state.MemoryManager:
		return false
	case *state.ValkeyManager:
		return v != nil
	default:
		return true
	}
}

func countConfiguredEndpoints(status ogem.ProvidersStatus) int {
	count := 0
	status.ForEach(func(_ string, _ ogem.ProviderStatus, _ string, _ ogem.RegionStatus, _ []*ogem.SupportedModel) bool {
		count++
		return false
	})
	return count
}

// computePolicyVersion produces a deterministic hash capturing active PII masking,
// guardrails configuration, and runtime policy overrides so policy changes cleanly
// invalidate previously cached responses.
func computePolicyVersion(cfg *config.Config, hasPipeline bool, epoch uint64) string {
	h := sha256.New()
	writeField := func(k, v string) {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{1})
	}
	if cfg != nil {
		writeField("pii", fmt.Sprintf("%t:%t", cfg.EnablePIIMasking, cfg.EnableStreamPIIRedaction))
		if cfg.Guardrails != nil && cfg.Guardrails.Enabled {
			g := cfg.Guardrails
			writeField("guardrails_enabled", "true")
			writeField("failure_mode", strings.ToLower(strings.TrimSpace(g.FailureMode)))
			writeField("prompt_injection", fmt.Sprintf("%t", g.BlockPromptInjection))
			writeField("keyword_action", strings.ToLower(strings.TrimSpace(g.KeywordAction)))
			writeField("max_chars", fmt.Sprintf("%d:%d", g.MaxInputChars, g.MaxOutputChars))
			writeField("webhook_url", strings.TrimSpace(g.WebhookURL))
			if len(g.BlockedKeywords) > 0 {
				sortedKW := make([]string, len(g.BlockedKeywords))
				copy(sortedKW, g.BlockedKeywords)
				sort.Strings(sortedKW)
				writeField("blocked_keywords", strings.Join(sortedKW, "\x1f"))
			}
		} else {
			writeField("guardrails_enabled", "false")
		}
		cfEnabled := (cfg.ContentFilter != nil && cfg.ContentFilter.Enabled) ||
			(cfg.Security != nil && cfg.Security.ContentFiltering != nil && cfg.Security.ContentFiltering.Enabled)
		writeField("content_filter_enabled", fmt.Sprintf("%t", cfEnabled))
	}
	writeField("has_pipeline", fmt.Sprintf("%t", hasPipeline))
	writeField("epoch", fmt.Sprintf("%d", epoch))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// NewAuthManager initializes the virtual key manager according to cfg:
//   - If EnableVirtualKeys is false, returns (nil, nil).
//   - If KeyStorePath is set, uses atomic FileKeyStore persistence (fail-closed on error).
//   - Else if stateManager is shared (e.g., *state.ValkeyManager), uses authoritative per-key
//     ValkeyKeyManager with tombstones so revoked keys can never be resurrected across replicas.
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

	if isSharedStateManager(stateManager) {
		mgr, err := auth.NewValkeyKeyManager(stateManager, slog.Default())
		if err != nil {
			return nil, fmt.Errorf("failed to initialize authoritative Valkey virtual key manager: %w", err)
		}
		if logger != nil {
			logger.Info("Virtual keys initialized with authoritative Valkey key manager")
		}
		return mgr, nil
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
	warnedVClaude := false
	endpointStatus.ForEach(func(
		providerName string,
		providerData ogem.ProviderStatus,
		region string,
		_ ogem.RegionStatus,
		_ []*ogem.SupportedModel,
	) bool {
		if providerName == "vclaude" && !warnedVClaude && logger != nil {
			warnedVClaude = true
			logger.Warnw("Provider 'vclaude' is deprecated; configure claude-* models under 'vertex' instead")
		}
		// OAuth pool endpoints are registered separately via oauthpool.NewEndpoints when opt-in oauth_pool.enabled is true.
		if strings.HasPrefix(providerName, "oauth-") {
			return false
		}
		if providerData.BaseUrl == "" {
			_, hasCredPool := lookupProviderCredentials(cfg, providerName)
			if !hasCredPool || !supportsNativeCredentialPool(providerName) {
				if multiKeys := nativeMultiAccountKeys(providerName, cfg); len(multiKeys) > 1 {
					for idx, apiKey := range multiKeys {
						acctRegion := fmt.Sprintf("%s#acct-%d", region, idx+1)
						clonedCfg := cloneConfigWithNativeKey(cfg, providerName, apiKey)
						ep, err := newEndpointWithImageDownloader(providerName, region, clonedCfg, imageDownloader)
						if err != nil {
							if logger != nil {
								logger.Warnw("Failed to create multi-account endpoint", "provider", providerName, "region", acctRegion, "error", err)
							}
							continue
						}
						attachImageDownloader(ep, imageDownloader)
						endpoints = append(endpoints, &regionAliasEndpoint{AiEndpoint: ep, region: acctRegion})
					}
					return false
				}
			}
		}

		var endpoint provider.AiEndpoint
		var err error
		if providerData.BaseUrl == "" {
			endpoint, err = newEndpointWithImageDownloader(providerName, region, cfg, imageDownloader)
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

		attachImageDownloader(endpoint, imageDownloader)
		endpoints = append(endpoints, endpoint)
		return false
	})
	return endpoints
}

func buildPresetDefinitions(cfgPresets map[string]*config.PresetConfig) (map[string]routing.PresetDefinition, error) {
	if len(cfgPresets) == 0 {
		return nil, nil
	}
	defs := make(map[string]routing.PresetDefinition, len(cfgPresets))
	for slug, pc := range cfgPresets {
		if pc == nil {
			continue
		}
		var prefs *routing.ProviderPreferences
		if pc.Provider != nil {
			parsed, err := parseProviderPreferences(pc.Provider)
			if err != nil {
				return nil, fmt.Errorf("invalid provider preferences in preset %q: %w", slug, err)
			}
			prefs = parsed
		}
		def := routing.PresetDefinition{
			Name:            slug,
			Model:           strings.TrimSpace(pc.Model),
			Models:          append([]string(nil), pc.Models...),
			SystemPrompt:    pc.SystemPrompt,
			ReasoningEffort: strings.TrimSpace(pc.ReasoningEffort),
			Provider:        prefs,
			Transforms:      append([]string(nil), pc.Transforms...),
		}
		if pc.Temperature != nil {
			v := *pc.Temperature
			def.Temperature = &v
		}
		if pc.MaxTokens != nil {
			v := *pc.MaxTokens
			def.MaxTokens = &v
		}
		defs[slug] = def
	}
	return defs, nil
}

func buildResidencyRegistry(cfgGroups map[string]*config.ResidencyGroupConfig) (*routing.ResidencyRegistry, error) {
	if len(cfgGroups) == 0 {
		return nil, nil
	}
	reg := routing.NewResidencyRegistry()
	names := make([]string, 0, len(cfgGroups))
	for name := range cfgGroups {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rc := cfgGroups[name]
		if rc == nil {
			continue
		}
		trimmedName := strings.TrimSpace(name)
		if trimmedName == "" {
			return nil, fmt.Errorf("residency group name must not be empty")
		}
		if strings.TrimSpace(rc.Model) == "" {
			return nil, fmt.Errorf("residency group %q requires a target model", trimmedName)
		}
		if err := reg.Register(routing.ResidencyGroup{
			Name:           trimmedName,
			Model:          rc.Model,
			Providers:      rc.Providers,
			Regions:        rc.Regions,
			Tags:           rc.Tags,
			AllowFallbacks: rc.AllowFallbacks,
		}); err != nil {
			return nil, fmt.Errorf("invalid residency group %q: %w", trimmedName, err)
		}
	}
	if reg.Len() == 0 {
		return nil, nil
	}
	return reg, nil
}

func buildUsageCallback(cfg *billing.CallbackConfig, logger *zap.SugaredLogger) (*billing.CallbackDispatcher, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, nil
	}
	return billing.NewCallbackDispatcher(*cfg, logger)
}

func buildAlertMonitor(cfg *alerting.Config, stateManager state.Manager, logger *zap.SugaredLogger) (*alerting.Monitor, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, nil
	}
	return alerting.NewMonitor(*cfg, stateManager, logger)
}

func buildVertexBatchClient(cfg *config.Config, usageCallback *billing.CallbackDispatcher) (*vertex.VertexBatchClient, error) {
	if cfg == nil || cfg.VertexBatch == nil || !cfg.VertexBatch.Enabled {
		return nil, nil
	}
	vb := cfg.VertexBatch
	project := strings.TrimSpace(vb.Project)
	if project == "" {
		project = strings.TrimSpace(cfg.GoogleCloudProject)
	}

	var onCompleted func(ctx context.Context, summary vertex.BatchBillingSummary)
	if usageCallback != nil && usageCallback.Enabled() {
		cb := usageCallback
		onCompleted = func(_ context.Context, summary vertex.BatchBillingSummary) {
			promptTokens := summary.InputTokens
			if strings.EqualFold(summary.Kind, "claude") {
				promptTokens += summary.CacheReadInputTokens + summary.CacheCreationInputTokens
			}
			completionTokens := summary.OutputTokens
			if strings.EqualFold(summary.Kind, "gemini") && summary.ReasoningTokens > 0 {
				completionTokens += summary.ReasoningTokens
			}
			oaUsage := openai.Usage{
				PromptTokens:     clampInt32(promptTokens),
				CompletionTokens: clampInt32(completionTokens),
				TotalTokens:      clampInt32(summary.TotalTokens),
			}
			if summary.CacheReadInputTokens > 0 || summary.CacheCreationInputTokens > 0 {
				oaUsage.PromptTokensDetails = &openai.PromptTokensDetails{
					CachedTokens:        clampInt32(summary.CacheReadInputTokens),
					CacheCreationTokens: clampInt32(summary.CacheCreationInputTokens),
				}
			}
			if summary.ReasoningTokens > 0 {
				oaUsage.CompletionTokensDetails = &openai.CompletionTokensDetails{
					ReasoningTokens: clampInt32(summary.ReasoningTokens),
				}
			}
			batchRegion := vb.Region
			if strings.EqualFold(summary.Kind, "gemini") && strings.TrimSpace(vb.GeminiRegion) != "" {
				batchRegion = vb.GeminiRegion
			}
			// Vertex AI Batch Prediction bills at a 50% discount relative to online token rates.
			batchCost := cost.CalculateChatCostForProviderRegion("vertex", batchRegion, summary.Model, oaUsage) * 0.5
			cb.Report(billing.UsageEvent{
				Cost:         batchCost,
				Model:        summary.Model,
				Provider:     "vertex",
				InputTokens:  summary.InputTokens,
				OutputTokens: summary.OutputTokens,
				CachedTokens: summary.CacheReadInputTokens,
				ExtraAttributes: map[string]any{
					"batch_id":        summary.BatchID,
					"batch_kind":      summary.Kind,
					"request_count":   summary.RequestCount,
					"succeeded_count": summary.SucceededCount,
					"errored_count":   summary.ErroredCount,
				},
			})
		}
	}

	return vertex.NewVertexBatchClient(vertex.BatchConfig{
		Project:          project,
		Region:           vb.Region,
		GeminiRegion:     vb.GeminiRegion,
		Bucket:           vb.Bucket,
		APIBaseURL:       vb.APIBaseURL,
		StorageBaseURL:   vb.StorageBaseURL,
		MaxRequests:      vb.MaxRequests,
		OnBatchCompleted: onCompleted,
	})
}

func closeCallbackWithTimeout(cb *billing.CallbackDispatcher) {
	if cb == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = cb.Close(closeCtx)
}

func closeAlertMonitorWithTimeout(am *alerting.Monitor) {
	if am == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = am.Close(closeCtx)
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

func parseCircuitBreakerConfig(cfg *config.Config) (routing.BreakerConfig, error) {
	if cfg == nil || cfg.CircuitBreaker == nil {
		return routing.DefaultBreakerConfig(), nil
	}
	cb := cfg.CircuitBreaker
	var openTimeout time.Duration
	if strings.TrimSpace(cb.OpenTimeout) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(cb.OpenTimeout))
		if err != nil || parsed <= 0 {
			return routing.BreakerConfig{}, fmt.Errorf("invalid circuit_breaker.open_timeout %q", cb.OpenTimeout)
		}
		openTimeout = parsed
	}
	return routing.BreakerConfig{
		Enabled:             cb.Enabled,
		FailureThreshold:    cb.FailureThreshold,
		SuccessThreshold:    cb.SuccessThreshold,
		OpenTimeout:         openTimeout,
		HalfOpenMaxInFlight: cb.HalfOpenMaxInFlight,
	}, nil
}

func parseImagePolicy(cfg *config.Config) (image.Policy, error) {
	policy := image.DefaultPolicy()
	if cfg == nil {
		return policy, nil
	}
	if strings.TrimSpace(cfg.ImageTimeout) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(cfg.ImageTimeout))
		if err != nil || d <= 0 {
			return image.Policy{}, fmt.Errorf("invalid image_timeout %q", cfg.ImageTimeout)
		}
		policy.Timeout = d
	}
	if strings.TrimSpace(cfg.ImageCacheTTL) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(cfg.ImageCacheTTL))
		if err != nil || d <= 0 {
			return image.Policy{}, fmt.Errorf("invalid image_cache_ttl %q", cfg.ImageCacheTTL)
		}
		policy.CacheTTL = d
	}
	return policy, nil
}

func buildImageDownloader(stateManager state.Manager, cfg *config.Config) (*image.Downloader, error) {
	policy, err := parseImagePolicy(cfg)
	if err != nil {
		return nil, err
	}
	if stateManager == nil {
		return nil, nil
	}
	imageCache := image.NewStateCacheManager(stateManager)
	return image.NewDownloaderWithPolicy(imageCache, policy), nil
}

func buildMCPGateway(cfg *config.Config, logger *zap.SugaredLogger) (*mcp.Gateway, error) {
	if cfg == nil || len(cfg.MCPServers) == 0 {
		return nil, nil
	}
	servers := make([]mcp.ServerConfig, 0, len(cfg.MCPServers))
	for _, s := range cfg.MCPServers {
		var timeout time.Duration
		if strings.TrimSpace(s.Timeout) != "" {
			parsed, err := time.ParseDuration(strings.TrimSpace(s.Timeout))
			if err != nil || parsed <= 0 {
				return nil, fmt.Errorf("invalid mcp server %q timeout %q", s.Name, s.Timeout)
			}
			timeout = parsed
		}
		servers = append(servers, mcp.ServerConfig{
			Name:                 s.Name,
			Transport:            s.Transport,
			URL:                  s.URL,
			Command:              s.Command,
			Args:                 s.Args,
			Env:                  s.Env,
			Headers:              s.Headers,
			Auth:                 s.Auth,
			Timeout:              timeout,
			Enabled:              s.Enabled,
			AllowPrivateNetworks: s.AllowPrivateNetworks,
		})
	}
	toolPolicy := mcp.NewToolPolicy(mcp.ToolPolicyConfig{
		AllowAnonymous: cfg.AllowUnauthenticated,
	})
	gw, err := mcp.NewGateway(servers, toolPolicy, logger)
	if err != nil {
		return nil, err
	}
	if gw != nil && len(cfg.AllowedOrigins) > 0 {
		gw.SetAllowedOrigins(cfg.AllowedOrigins)
	}
	return gw, nil
}

func buildOIDCAuthenticator(cfg *config.Config) (*auth.OIDCAuthenticator, error) {
	if cfg == nil || cfg.OIDC == nil || !cfg.OIDC.Enabled {
		return nil, nil
	}
	oc := cfg.OIDC
	var sessionTTL time.Duration
	if rawTTL := strings.TrimSpace(oc.SessionTTL); rawTTL != "" {
		parsed, err := time.ParseDuration(rawTTL)
		if err != nil || parsed <= 0 {
			return nil, fmt.Errorf("invalid oidc.session_ttl %q", oc.SessionTTL)
		}
		sessionTTL = parsed
	}
	return auth.NewOIDCAuthenticator(auth.OIDCConfig{
		Issuer:           oc.Issuer,
		ClientID:         oc.ClientID,
		ClientSecret:     oc.ClientSecret,
		RedirectURL:      oc.RedirectURL,
		Scopes:           oc.Scopes,
		AllowedOrgs:      oc.AllowedOrgs,
		AllowedDomains:   oc.AllowedDomains,
		SessionSecret:    oc.SessionSecret,
		SessionTTL:       sessionTTL,
		ProviderName:     oc.ProviderName,
		DiscoveryURL:     oc.DiscoveryURL,
		GroupRoleMapping: oc.GroupRoleMapping,
		AdminEmails:      oc.AdminEmails,
	})
}

func buildJWTManager(cfg *config.Config, logger *zap.SugaredLogger) *auth.JWTManager {
	if cfg == nil || cfg.JWT == nil || !cfg.JWT.IsConfigured() {
		return nil
	}
	return auth.NewJWTManager(cfg.JWT, logger)
}

func composeExternalAuthenticator(ext auth.ExternalAuthenticator, jwtMgr *auth.JWTManager) auth.ExternalAuthenticator {
	var jwtExt auth.ExternalAuthenticator
	if jwtMgr != nil {
		jwtExt = jwtMgr.ExternalAuthenticator()
	}
	switch {
	case ext != nil && jwtExt != nil:
		return func(r *http.Request, token string) (*auth.VirtualKey, bool) {
			if vk, ok := ext(r, token); ok && vk != nil && vk.IsActive {
				return vk, true
			}
			return jwtExt(r, token)
		}
	case ext != nil:
		return ext
	case jwtExt != nil:
		return jwtExt
	default:
		return nil
	}
}

func buildAuthGate(cfg *config.Config, authManager auth.Manager) *auth.Gate {
	var oidcAuth *auth.OIDCAuthenticator
	if a, err := buildOIDCAuthenticator(cfg); err == nil {
		oidcAuth = a
	}
	return buildAuthGateWithOIDC(cfg, authManager, oidcAuth)
}

func buildAuthGateWithOIDC(cfg *config.Config, authManager auth.Manager, oidcAuth *auth.OIDCAuthenticator) *auth.Gate {
	return buildAuthGateWithOptions(cfg, authManager, oidcAuth, buildJWTManager(cfg, nil))
}

func buildAuthGateWithOptions(cfg *config.Config, authManager auth.Manager, oidcAuth *auth.OIDCAuthenticator, jwtMgr *auth.JWTManager) *auth.Gate {
	return buildAuthGateWithCookie(cfg, authManager, oidcAuth, jwtMgr, nil)
}

func buildAuthGateWithCookie(
	cfg *config.Config,
	authManager auth.Manager,
	oidcAuth *auth.OIDCAuthenticator,
	jwtMgr *auth.JWTManager,
	cookieAuth func(r *http.Request) (auth.Identity, auth.Decision),
) *auth.Gate {
	if cfg == nil {
		return auth.NewGate(auth.GateConfig{
			VirtualKeys:         authManager,
			External:            composeExternalAuthenticator(nil, jwtMgr),
			OIDCAuthenticator:   oidcAuth,
			CookieAuthenticator: cookieAuth,
		})
	}
	return auth.NewGate(auth.GateConfig{
		APIKey:               auth.NewSecret(cfg.OgemApiKey),
		MasterKey:            auth.NewSecret(cfg.MasterApiKey),
		VirtualKeys:          authManager,
		EnableVirtualKeys:    cfg.EnableVirtualKeys,
		AllowUnauthenticated: cfg.AllowUnauthenticated,
		External:             composeExternalAuthenticator(extension.Current().Authenticate, jwtMgr),
		OIDCAuthenticator:    oidcAuth,
		CookieAuthenticator:  cookieAuth,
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
	if cfg == nil {
		return nil, nil
	}
	if cfg.Cache != nil && cfg.Cache.Enabled {
		cCfg := *cfg.Cache
		if cCfg.Strategy == "" {
			cCfg.Strategy = cache.StrategyExact
		}
		if cCfg.Backend == "" {
			cCfg.Backend = cache.BackendMemory
		}
		if cCfg.DefaultTTL <= 0 {
			cCfg.DefaultTTL = defaultCacheTTL
		}
		if cCfg.MaxEntries <= 0 {
			cCfg.MaxEntries = 10000
		}
		if cCfg.MaxMemoryMB <= 0 {
			cCfg.MaxMemoryMB = 500
		}
		if (cCfg.Backend == cache.BackendRedis || cCfg.Backend == cache.BackendMultiTier) &&
			cCfg.RedisConfig == nil && strings.TrimSpace(cfg.ValkeyEndpoint) != "" {
			cCfg.RedisConfig = &cache.RedisConfig{
				Address: strings.TrimSpace(cfg.ValkeyEndpoint),
			}
		}
		return cache.NewCacheManagerWithValkey(&cCfg, nil, monitor, logger)
	}
	if !cfg.EnableCache {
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
	return cache.NewCacheManagerWithValkey(cacheCfg, nil, monitor, logger)
}

func buildSQLStore(cfg *config.Config, logger *zap.SugaredLogger) (*store.Store, error) {
	if cfg == nil || cfg.Database == nil {
		return nil, nil
	}
	if strings.TrimSpace(cfg.Database.Driver) == "" && strings.TrimSpace(cfg.Database.DSN) == "" {
		return nil, nil
	}
	st, err := store.Open(*cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("failed to open SQL store: %w", err)
	}
	if logger != nil {
		logger.Infow("SQL persistence store initialized", "dialect", st.Dialect())
	}
	return st, nil
}

func buildMonitoringManager(cfg *config.Config, logger *zap.SugaredLogger) (*monitoring.MonitoringManager, error) {
	if cfg == nil {
		return nil, nil
	}
	if cfg.Monitoring != nil && cfg.Monitoring.Enabled {
		mCfg := *cfg.Monitoring
		if mCfg.Prometheus == nil && (cfg.EnableMetrics || (cfg.Routing != nil && cfg.Routing.EnableMetrics)) {
			def := monitoring.DefaultMonitoringConfig()
			mCfg.Prometheus = def.Prometheus
			if mCfg.Prometheus != nil {
				mCfg.Prometheus.IncludeUserLabel = cfg.PrometheusIncludeUserLabel
			}
		}
		return monitoring.NewMonitoringManager(&mCfg, logger)
	}
	if cfg.EnableMetrics || (cfg.Routing != nil && cfg.Routing.EnableMetrics) {
		monitoringConfig := monitoring.DefaultMonitoringConfig()
		if monitoringConfig.Prometheus != nil {
			monitoringConfig.Prometheus.IncludeUserLabel = cfg.PrometheusIncludeUserLabel
		}
		monitor, err := monitoring.NewMonitoringManager(monitoringConfig, logger)
		if err != nil {
			if logger != nil {
				logger.Warnw("Failed to initialize monitoring manager", "error", err)
			}
			return nil, nil
		}
		return monitor, nil
	}
	return nil, nil
}

func buildAuditLogger(cfg *config.Config, sqlStore *store.Store, logger *zap.SugaredLogger) (*security.AuditLogger, error) {
	if cfg != nil && cfg.AuditLog != nil && cfg.AuditLog.Enabled {
		al := security.NewAuditLogger(cfg.AuditLog, logger)
		if sqlStore != nil {
			al.SetStore(sqlStore)
		}
		return al, nil
	}
	if sqlStore != nil {
		al := security.NewAuditLogger(&security.AuditConfig{
			Enabled:           true,
			MinSeverity:       security.AuditSeverityInfo,
			IncludeClientInfo: true,
			BufferSize:        1024,
			FlushInterval:     2 * time.Second,
		}, logger)
		al.SetStore(sqlStore)
		return al, nil
	}
	return nil, nil
}

func resolveContentFilterConfig(cfg *config.Config) *security.ContentFilteringConfig {
	if cfg == nil {
		return nil
	}
	if cfg.ContentFilter != nil && cfg.ContentFilter.Enabled {
		return cfg.ContentFilter
	}
	if cfg.Security != nil && cfg.Security.ContentFiltering != nil && cfg.Security.ContentFiltering.Enabled {
		return cfg.Security.ContentFiltering
	}
	return nil
}

func buildContentFilter(cfg *config.Config, logger *zap.SugaredLogger) (*security.ContentFilter, error) {
	cfCfg := resolveContentFilterConfig(cfg)
	if cfCfg == nil {
		return nil, nil
	}
	cf, err := security.NewContentFilter(cfCfg, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize content filter: %w", err)
	}
	return cf, nil
}

func attachContentFilterToGuardrails(pipeline *guardrails.Pipeline, cf *security.ContentFilter, logger *zap.SugaredLogger) *guardrails.Pipeline {
	if cf == nil {
		return pipeline
	}
	if pipeline == nil {
		pipeline = guardrails.NewPipeline(guardrails.FailureModeClosed)
		if logger != nil {
			pipeline.SetLogger(logger)
		}
	}
	fullFilter := func(ctx context.Context, text string) (guardrails.TextFilterResult, error) {
		modified, res, err := cf.EvaluateText(ctx, text)
		if res == nil {
			return guardrails.TextFilterResult{Allowed: err == nil}, err
		}
		return guardrails.TextFilterResult{
			Allowed:         res.Allowed,
			Redacted:        res.Redacted,
			ModifiedContent: modified,
			Reason:          res.Reason,
			Score:           res.Confidence,
		}, err
	}
	if !cf.HasModerationAPI() {
		pipeline.AddWithFailureMode(guardrails.NewContentFilterGuardrail("content_filter", fullFilter), guardrails.FailureModeClosed)
		return pipeline
	}
	pipeline.AddWithFailureMode(
		guardrails.NewContentFilterGuardrail("content_filter", fullFilter, guardrails.PhasePreCall, guardrails.PhasePostCall),
		guardrails.FailureModeClosed,
	)
	if cf.HasLocalRules() {
		localFilter := func(_ context.Context, text string) (guardrails.TextFilterResult, error) {
			modified, res := cf.EvaluateLocalText(text)
			if res == nil {
				return guardrails.TextFilterResult{Allowed: true}, nil
			}
			return guardrails.TextFilterResult{
				Allowed:         res.Allowed,
				Redacted:        res.Redacted,
				ModifiedContent: modified,
				Reason:          res.Reason,
				Score:           res.Confidence,
			}, nil
		}
		pipeline.AddWithFailureMode(
			guardrails.NewContentFilterGuardrail("content_filter_stream", localFilter, guardrails.PhaseStream),
			guardrails.FailureModeClosed,
		)
	}
	return pipeline
}

func resolveEncryptionConfig(cfg *config.Config) *security.EncryptionConfig {
	if cfg == nil {
		return nil
	}
	if cfg.Encryption != nil {
		return cfg.Encryption
	}
	if cfg.Security != nil && cfg.Security.Encryption != nil {
		return cfg.Security.Encryption
	}
	return nil
}

func buildFieldEncryptor(cfg *config.Config) (*security.FieldEncryptor, error) {
	encCfg := resolveEncryptionConfig(cfg)
	if encCfg == nil || !encCfg.Enabled {
		return nil, nil
	}
	enc, err := security.NewFieldEncryptor(encCfg)
	if err != nil {
		// Allow KMS-only envelope encryption when a KMS provider is configured without a static local key.
		if encCfg.KMS != nil && strings.TrimSpace(encCfg.Key) == "" && strings.TrimSpace(encCfg.KeyEnvVar) == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to initialize field encryptor: %w", err)
	}
	return enc, nil
}

func buildSecurityManager(cfg *config.Config, sqlStore *store.Store, logger *zap.SugaredLogger) (*security.SecurityManager, error) {
	if cfg == nil || cfg.Security == nil {
		return nil, nil
	}
	// Shallow-copy SecurityConfig and omit subsystems already owned by top-level
	// ModelProxy instances so we never spawn duplicate ticker/flush goroutines or
	// redundant HTTP transports.
	secCfg := *cfg.Security
	if cfg.EnablePIIMasking || cfg.EnableStreamPIIRedaction {
		secCfg.PIIMasking = nil
	}
	if (cfg.AuditLog != nil && cfg.AuditLog.Enabled) || sqlStore != nil {
		secCfg.AuditLogging = nil
	}
	if cfg.EnableRateLimiting {
		secCfg.RateLimiting = nil
	}
	if resolveContentFilterConfig(cfg) != nil {
		secCfg.ContentFiltering = nil
	}
	secMgr, err := security.NewSecurityManager(&secCfg, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize security manager: %w", err)
	}
	if sqlStore != nil {
		secMgr.SetAuditStore(sqlStore)
	}
	return secMgr, nil
}

func resolveSQLFieldCipher(secMgr *security.SecurityManager, enc *security.FieldEncryptor) store.FieldCipher {
	fallback := enc
	if fallback == nil && secMgr != nil {
		fallback = secMgr.Encryptor()
	}
	if secMgr != nil && secMgr.KMSProvider() != nil {
		return security.NewKMSEnvelopeCipher(secMgr.KMSProvider(), fallback)
	}
	if fallback != nil {
		return fallback
	}
	return nil
}

func buildPayloadEngine(cfg *config.Config) (*payload.Engine, error) {
	if cfg == nil || cfg.PayloadRules == nil {
		return nil, nil
	}
	eng, err := payload.NewEngine(*cfg.PayloadRules)
	if err != nil {
		return nil, fmt.Errorf("failed to compile payload rules: %w", err)
	}
	return eng, nil
}

func buildRequestSpool(cfg *config.Config) (*diagnostics.RequestSpool, error) {
	if cfg == nil || cfg.Diagnostics == nil || !cfg.Diagnostics.Enabled {
		return nil, nil
	}
	sp, err := diagnostics.NewRequestSpool(*cfg.Diagnostics)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize diagnostics request spool: %w", err)
	}
	return sp, nil
}

func buildRemotePricingSyncer(cfg *config.Config) (*cost.RemotePricingSyncer, error) {
	if cfg == nil || cfg.RemotePricing == nil || !cfg.RemotePricing.Enabled {
		return nil, nil
	}
	syncer, err := cost.NewRemotePricingSyncer(*cfg.RemotePricing)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize remote pricing syncer: %w", err)
	}
	return syncer, nil
}

func buildGCPBillingSyncer(cfg *config.Config) (*cost.GCPBillingSyncer, error) {
	if cfg == nil || cfg.GCPBillingPricing == nil || !cfg.GCPBillingPricing.Enabled {
		return nil, nil
	}
	syncer, err := cost.NewGCPBillingSyncer(*cfg.GCPBillingPricing)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize GCP billing pricing syncer: %w", err)
	}
	return syncer, nil
}

func buildFallbackPolicy(cfg *config.Config) *routing.FallbackPolicy {
	if cfg == nil {
		return nil
	}
	if cfg.Fallbacks != nil {
		fp := *cfg.Fallbacks
		if len(fp.DefaultFallbacks) == 0 && len(cfg.FallbackModels) > 0 {
			fp.DefaultFallbacks = cloneFallbackModels(cfg.FallbackModels)
		}
		return &fp
	}
	if len(cfg.FallbackModels) > 0 {
		return &routing.FallbackPolicy{
			DefaultFallbacks: cloneFallbackModels(cfg.FallbackModels),
		}
	}
	return nil
}

func buildErrorClassifier(fp *routing.FallbackPolicy) (*routing.ErrorClassifier, error) {
	var patterns []string
	if fp != nil {
		patterns = fp.RequestScopedErrors
	}
	return routing.NewErrorClassifier(patterns)
}

func buildOAuthPool(cfg *config.Config, bgCtx context.Context, logger *zap.SugaredLogger) (*oauthpool.Pool, []provider.AiEndpoint, error) {
	if cfg == nil || cfg.OAuthPool == nil || !cfg.OAuthPool.Enabled {
		return nil, nil, nil
	}
	pool, err := oauthpool.NewPool(*cfg.OAuthPool, oauthpool.WithLogger(logger))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize oauth pool: %w", err)
	}
	if err := pool.Start(bgCtx); err != nil {
		_ = pool.Close()
		return nil, nil, fmt.Errorf("failed to start oauth pool: %w", err)
	}
	epMap, err := oauthpool.NewEndpoints(pool)
	if err != nil {
		_ = pool.Close()
		return nil, nil, fmt.Errorf("failed to build oauth pool endpoints: %w", err)
	}
	keys := make([]string, 0, len(epMap))
	for k := range epMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	eps := make([]provider.AiEndpoint, 0, len(keys))
	for _, k := range keys {
		eps = append(eps, epMap[k])
	}
	if logger != nil {
		logger.Infow("Opt-in OAuth pool initialized", "endpoints", keys)
	}
	return pool, eps, nil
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
	return NewProxyServerWithSecrets(stateManager, cleanup, cfg, authManager, nil, logger)
}

// NewProxyServerWithSecrets initializes ModelProxy with an optional pre-initialized
// external secrets.Provider. When secProvider is nil and cfg.SecretManager is configured,
// the provider is initialized and config secret references are resolved automatically.
func NewProxyServerWithSecrets(
	stateManager state.Manager,
	cleanup func(),
	cfg *config.Config,
	authManager auth.Manager,
	secProvider secrets.Provider,
	logger *zap.SugaredLogger,
) (*ModelProxy, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	ownsSecretProvider := false
	if secProvider == nil && cfg.SecretManager != nil && strings.TrimSpace(cfg.SecretManager.Provider) != "" {
		prov, secErr := secrets.NewProvider(context.Background(), *cfg.SecretManager)
		if secErr != nil {
			return nil, fmt.Errorf("failed to initialize secret manager: %w", secErr)
		}
		if resErr := config.ResolveConfigSecrets(context.Background(), cfg, prov); resErr != nil {
			_ = prov.Close()
			return nil, fmt.Errorf("failed to resolve config secrets: %w", resErr)
		}
		secProvider = prov
		ownsSecretProvider = true
	}
	closeOwnedSecretProvider := func() {
		if ownsSecretProvider && secProvider != nil {
			_ = secProvider.Close()
		}
	}

	retryInterval, pingInterval, requestTimeout, err := parseDurations(cfg)
	if err != nil {
		closeOwnedSecretProvider()
		return nil, err
	}

	if _, err := parseCredentialStrategy(cfg); err != nil {
		closeOwnedSecretProvider()
		return nil, err
	}

	hedgePolicy, err := parseHedgePolicy(cfg.HedgeConfig)
	if err != nil {
		closeOwnedSecretProvider()
		return nil, err
	}

	breakerCfg, err := parseCircuitBreakerConfig(cfg)
	if err != nil {
		closeOwnedSecretProvider()
		return nil, err
	}

	presetDefs, err := buildPresetDefinitions(cfg.Presets)
	if err != nil {
		closeOwnedSecretProvider()
		return nil, err
	}

	residencyGroups, err := buildResidencyRegistry(cfg.ResidencyGroups)
	if err != nil {
		closeOwnedSecretProvider()
		return nil, err
	}

	usageCallback, err := buildUsageCallback(cfg.UsageCallback, logger)
	if err != nil {
		closeOwnedSecretProvider()
		return nil, fmt.Errorf("failed to initialize usage callback: %w", err)
	}

	alertMonitor, err := buildAlertMonitor(cfg.Alerting, stateManager, logger)
	if err != nil {
		closeCallbackWithTimeout(usageCallback)
		closeOwnedSecretProvider()
		return nil, fmt.Errorf("failed to initialize alert monitor: %w", err)
	}

	vertexBatch, err := buildVertexBatchClient(cfg, usageCallback)
	if err != nil {
		closeAlertMonitorWithTimeout(alertMonitor)
		closeCallbackWithTimeout(usageCallback)
		closeOwnedSecretProvider()
		return nil, fmt.Errorf("failed to initialize vertex batch client: %w", err)
	}

	passthroughRouterInst, err := newPassthroughRouter(cfg.PassthroughRoutes)
	if err != nil {
		closeAlertMonitorWithTimeout(alertMonitor)
		closeCallbackWithTimeout(usageCallback)
		closeOwnedSecretProvider()
		return nil, fmt.Errorf("failed to initialize passthrough routes: %w", err)
	}

	cleanupParitySubsystems := func() {
		passthroughRouterInst.Close()
		closeAlertMonitorWithTimeout(alertMonitor)
		closeCallbackWithTimeout(usageCallback)
		closeOwnedSecretProvider()
	}

	// Open optional durable SQL store (SQLite / Postgres) and wire SQL-backed subsystems.
	sqlStore, err := buildSQLStore(cfg, logger)
	if err != nil {
		cleanupParitySubsystems()
		return nil, err
	}

	var (
		securityManager     *security.SecurityManager
		auditLogger         *security.AuditLogger
		contentFilter       *security.ContentFilter
		encryptor           *security.FieldEncryptor
		payloadEngine       *payload.Engine
		requestSpool        *diagnostics.RequestSpool
		remotePricingSyncer *cost.RemotePricingSyncer
		gcpBillingSyncer    *cost.GCPBillingSyncer
		oauthPool           *oauthpool.Pool
		oauthEndpoints      []provider.AiEndpoint
		monitor             *monitoring.MonitoringManager
		rateLimiter         *security.AdvancedRateLimiter
		tokenRateLimiter    *security.AdvancedRateLimiter
		cacheManager        *cache.CacheManager
		tenantManager       *tenancy.TenantManager
		mcpGateway          *mcp.Gateway
		guardrailCloser     io.Closer
		endpoints           []provider.AiEndpoint
		bgCancel            context.CancelFunc
	)

	committed := false
	defer func() {
		if committed {
			return
		}
		if bgCancel != nil {
			bgCancel()
		}
		if remotePricingSyncer != nil {
			remotePricingSyncer.Stop()
		}
		if gcpBillingSyncer != nil {
			gcpBillingSyncer.Stop()
		}
		if auditLogger != nil {
			_ = auditLogger.Close()
		}
		if securityManager != nil {
			_ = securityManager.Close()
		}
		if contentFilter != nil {
			_ = contentFilter.Close()
		}
		if oauthPool != nil {
			_ = oauthPool.Close()
		}
		if tenantManager != nil {
			tenantManager.Stop()
		}
		if cacheManager != nil {
			cacheManager.Stop()
		}
		if rateLimiter != nil {
			_ = rateLimiter.Close()
		}
		if tokenRateLimiter != nil {
			_ = tokenRateLimiter.Close()
		}
		if monitor != nil {
			sCtx, sCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = monitor.Shutdown(sCtx)
			sCancel()
		}
		if mcpGateway != nil {
			_ = mcpGateway.Close()
		}
		if guardrailCloser != nil {
			_ = guardrailCloser.Close()
		}
		shutdownEndpoints(endpoints, logger)
		shutdownEndpoints(oauthEndpoints, logger)
		if sqlStore != nil {
			_ = sqlStore.Close()
		}
		cleanupParitySubsystems()
	}()

	// Initialize optional security manager (KMS, session manager, audit, etc.) and AES-256-GCM
	// at-rest field encryption BEFORE opening SQLKeyManager or loading tenants so SQL reads/writes
	// use the active KMS envelope or local field cipher from the very first query.
	encryptor, err = buildFieldEncryptor(cfg)
	if err != nil {
		return nil, err
	}
	securityManager, err = buildSecurityManager(cfg, sqlStore, logger)
	if err != nil {
		return nil, err
	}
	if sqlStore != nil {
		sqlStore.SetFieldCipher(resolveSQLFieldCipher(securityManager, encryptor))
	}

	imageDownloader, err := buildImageDownloader(stateManager, cfg)
	if err != nil {
		return nil, err
	}

	var guardrailPipeline *guardrails.Pipeline
	guardrailPipeline, guardrailCloser, err = buildGuardrailsPipeline(cfg.Guardrails, logger)
	if err != nil {
		return nil, err
	}

	mcpGateway, err = buildMCPGateway(cfg, logger)
	if err != nil {
		return nil, err
	}

	// Build candidate custom pricing catalog if configured (fail-closed; swapped only on commit).
	var candidatePricingCatalog *cost.PricingCatalog
	if strings.TrimSpace(cfg.PricingFile) != "" {
		candidatePricingCatalog, err = cost.BuildCatalogFromFile(cfg.PricingFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load pricing file: %w", err)
		}
	}

	// Wire durable virtual-key persistence when virtual keys are enabled and no manager was supplied.
	// When a SQL database is configured (and FileKeyStore is not explicitly set), prefer SQLKeyManager.
	if authManager == nil && cfg.EnableVirtualKeys {
		if sqlStore != nil && strings.TrimSpace(cfg.KeyStorePath) == "" {
			authManager, err = auth.NewSQLKeyManager(sqlStore, slog.Default())
			if err != nil {
				return nil, fmt.Errorf("failed to initialize SQL virtual key manager: %w", err)
			}
			logger.Infow("Virtual keys initialized with SQL persistence", "dialect", sqlStore.Dialect())
		} else {
			authManager, err = NewAuthManager(cfg, stateManager, logger)
			if err != nil {
				return nil, err
			}
		}
	}

	endpointStatus, err := deepcopy.Deep(cfg.Providers)
	if err != nil {
		return nil, fmt.Errorf("failed to deep copy provider status: %w", err)
	}
	if endpointStatus == nil {
		endpointStatus = ogem.ProvidersStatus{}
	}

	endpoints = buildEndpoints(endpointStatus, cfg, imageDownloader, logger)

	// Initialize monitoring system (Prometheus + optional Datadog/OTel/Custom/Langfuse/ClickHouse/S3JSONL).
	monitor, err = buildMonitoringManager(cfg, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize monitoring manager: %w", err)
	}

	// Initialize intelligent router
	var router *routing.Router
	if cfg.Routing != nil {
		router = routing.NewRouter(cfg.Routing, monitor, logger)
	} else {
		router = routing.NewRouter(routing.DefaultRoutingConfig(), monitor, logger)
	}
	router.SetStateManager(stateManager)
	router.SetResidencyRegistry(residencyGroups)

	// Initialize speculative hedging coordinator, 3-state circuit breakers, error-class fallbacks, and model cooldown tracker.
	hedgeExecutor := routing.NewHedgeExecutor(hedgePolicy)
	circuitBreakers := routing.NewCircuitBreakerRegistry(breakerCfg)
	fallbackPolicy := buildFallbackPolicy(cfg)
	errorClassifier, err := buildErrorClassifier(fallbackPolicy)
	if err != nil {
		return nil, err
	}
	var cooldownSM state.Manager
	if isSharedStateManager(stateManager) {
		cooldownSM = stateManager
	}
	cooldownTracker := routing.NewModelCooldownTracker(routing.CooldownConfig{}, cooldownSM)
	router.SetCooldownTracker(cooldownTracker)
	router.SetCircuitBreakers(circuitBreakers)

	// Initialize security subsystems (PII masker, inbound rate limiters, audit logger, content filter, encryptor)
	var piiMasker *security.PIIMasker
	piiMasker, rateLimiter, tokenRateLimiter, err = buildSecuritySubsystems(cfg, logger)
	if err != nil {
		return nil, err
	}

	auditLogger, err = buildAuditLogger(cfg, sqlStore, logger)
	if err != nil {
		return nil, err
	}

	contentFilter, err = buildContentFilter(cfg, logger)
	if err != nil {
		return nil, err
	}
	guardrailPipeline = attachContentFilterToGuardrails(guardrailPipeline, contentFilter, logger)

	// Initialize declarative payload transformation engine, error wire spool, and remote pricing syncer.
	payloadEngine, err = buildPayloadEngine(cfg)
	if err != nil {
		return nil, err
	}

	requestSpool, err = buildRequestSpool(cfg)
	if err != nil {
		return nil, err
	}

	remotePricingSyncer, err = buildRemotePricingSyncer(cfg)
	if err != nil {
		return nil, err
	}

	gcpBillingSyncer, err = buildGCPBillingSyncer(cfg)
	if err != nil {
		return nil, err
	}

	// Initialize intelligent cache manager if enabled (Memory / Redis / MultiTier)
	cacheManager, err = buildCacheManager(cfg, monitor, logger)
	if err != nil {
		return nil, err
	}

	// Initialize optional tenant manager for control-plane tenancy API (backed by SQL store when configured)
	if cfg.EnableTenancyAPI {
		if sqlStore != nil {
			sqlTenantStore, pErr := tenancy.NewSQLTenantPersistence(sqlStore)
			if pErr != nil {
				return nil, fmt.Errorf("failed to initialize SQL tenant persistence: %w", pErr)
			}
			tenantManager, err = tenancy.NewTenantManagerWithPersistence(tenancy.DefaultTenantConfig(), sqlTenantStore, nil, monitor, logger)
		} else {
			tenantManager, err = tenancy.NewTenantManager(tenancy.DefaultTenantConfig(), nil, monitor, logger)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to initialize tenant manager: %w", err)
		}
	}

	// Initialize optional OIDC browser SSO authenticator (fail-closed if enabled with invalid config)
	oidcAuth, err := buildOIDCAuthenticator(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize OIDC authenticator: %w", err)
	}
	if oidcAuth != nil && securityManager != nil && securityManager.SessionManager() != nil {
		oidcAuth.SetSessionStore(oidcSessionStoreAdapter{sm: securityManager.SessionManager()})
	}

	// Initialize optional JWT bearer token manager (HS256 / RS256)
	jwtManager := buildJWTManager(cfg, logger)

	// Initialize authentication gate (fail-closed by default unless AllowUnauthenticated=true)
	authGate := buildAuthGateWithOptions(cfg, authManager, oidcAuth, jwtManager)

	// Initialize file manager for uploads, fine-tuning, and batch API support
	fileManager, err := files.NewManager(cfg.FileStorageDir, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize file manager: %w", err)
	}

	var responseStore protocol.ResponseStorage
	if isSharedStateManager(stateManager) {
		responseStore = protocol.NewStateResponseStore(stateManager, 24*time.Hour)
	} else {
		responseStore = protocol.NewResponseStore(0, 0)
	}

	var bgCtx context.Context
	bgCtx, bgCancel = context.WithCancel(context.Background())

	// Initialize opt-in consumer OAuth pool (strictly disabled unless oauth_pool.enabled=true)
	oauthPool, oauthEndpoints, err = buildOAuthPool(cfg, bgCtx, logger)
	if err != nil {
		bgCancel()
		return nil, err
	}
	if len(oauthEndpoints) > 0 {
		endpoints = append(endpoints, oauthEndpoints...)
	}

	if cfg != nil {
		setCostResponseHeaders(cfg.CostResponseHeaders)
	}
	proxy := &ModelProxy{
		endpoints:              endpoints,
		endpointStatus:         endpointStatus,
		exactModels:            buildExactModelsIndex(endpointStatus),
		stateManager:           stateManager,
		cleanup:                cleanup,
		retryInterval:          retryInterval,
		pingInterval:           pingInterval,
		requestTimeout:         requestTimeout,
		config:                 cfg,
		fallbackModels:         cloneFallbackModels(cfg.FallbackModels),
		modelAliases:           routing.NewModelAliasResolver(cfg.ModelAliases),
		presets:                routing.NewPresetRegistry(presetDefs),
		residencyGroups:        residencyGroups,
		usageCallback:          usageCallback,
		alertMonitor:           alertMonitor,
		vertexBatch:            vertexBatch,
		passthrough:            passthroughRouterInst,
		bgCancel:               bgCancel,
		logger:                 logger,
		debugLog:               logger != nil && logger.Desugar().Core().Enabled(zap.DebugLevel),
		authManager:            authManager,
		authGate:               authGate,
		oidcAuth:               oidcAuth,
		jwtManager:             jwtManager,
		imageDownloader:        imageDownloader,
		router:                 router,
		hedgeExecutor:          hedgeExecutor,
		circuitBreakers:        circuitBreakers,
		guardrails:             guardrailPipeline,
		guardrailsCloser:       guardrailCloser,
		mcpGateway:             mcpGateway,
		responseStore:          responseStore,
		tenantManager:          tenantManager,
		monitor:                monitor,
		securityManager:        securityManager,
		piiMasker:              piiMasker,
		rateLimiter:            rateLimiter,
		tokenRateLimiter:       tokenRateLimiter,
		activeTokenRateLimiter: tokenRateLimiter,
		cacheManager:           cacheManager,
		pingUnhealthy:          make(map[string]bool),
		tpmTracker:             newEndpointTPMTracker(),
		fileManager:            fileManager,
		activity:               newActivityRing(defaultActivityRingCapacity),
		sqlStore:               sqlStore,
		rbacPolicy:             auth.NewDefaultRBACPolicy(),
		auditLogger:            auditLogger,
		contentFilter:          contentFilter,
		encryptor:              encryptor,
		fallbackPolicy:         fallbackPolicy,
		errorClassifier:        errorClassifier,
		cooldownTracker:        cooldownTracker,
		payloadEngine:          payloadEngine,
		requestSpool:           requestSpool,
		remotePricingSyncer:    remotePricingSyncer,
		gcpBillingSyncer:       gcpBillingSyncer,
		oauthPool:              oauthPool,
		oauthEndpoints:         oauthEndpoints,
		startedAt:              time.Now(),
	}

	if cfg.Routing != nil && cfg.Routing.SharedMetrics != nil && cfg.Routing.SharedMetrics.Enabled {
		// Stopped cleanly via s.router.Close() in Shutdown() so hot-reloads never strand the sync loop.
		proxy.router.StartSharedMetricsSync(context.Background())
	}
	if alertMonitor != nil && cfg.Alerting != nil && len(cfg.Alerting.BalanceChecks) > 0 {
		alertMonitor.StartBalanceLoop(bgCtx)
	}
	if remotePricingSyncer != nil {
		remotePricingSyncer.Start(bgCtx)
	}
	if gcpBillingSyncer != nil {
		gcpBillingSyncer.Start(bgCtx)
	}
	if sqlStore != nil {
		proxy.startSpendLogWriter()
		proxy.startBudgetResetLoop(bgCtx)
	}

	// Initialize Wave 1/2 enterprise subsystems (SCIM, SAML, Secret Manager mirror,
	// Enterprise MCP & OAuth 2.1, A2A, Guardrails PolicyRouter, Cloud Passthroughs, Specialized APIs).
	if entErr := proxy.initEnterpriseSubsystems(bgCtx, cfg, secProvider); entErr != nil {
		if proxy.policyRouter != nil {
			_ = proxy.policyRouter.Close()
		}
		if proxy.fallbackSessionMgr != nil {
			_ = proxy.fallbackSessionMgr.Close()
		}
		if proxy.mcpGateway != nil && proxy.mcpGateway != mcpGateway {
			_ = proxy.mcpGateway.Close()
		}
		proxy.stopSpendLogWriter()
		return nil, entErr
	}

	if cacheManager != nil {
		cacheManager.SetEmbedder(&proxyCacheEmbedder{proxy: proxy})
		cacheManager.SetPolicyVersion(proxy.policyVersion())
	}
	if cfg.EnableRealtime {
		proxy.realtimeProxy = proxy.buildRealtimeProxy(cfg)
	}
	if cfg.EnableResponsesWS || strings.TrimSpace(cfg.ResponsesWSUpstreamURL) != "" {
		proxy.responsesWSProxy = proxy.buildResponsesWSProxy(cfg)
	}

	proxy.jobOwners = newJobOwnerStore(proxy.ownerStorePath("fine_tuning_owners.json"))
	proxy.batchOwners = newJobOwnerStore(proxy.ownerStorePath("batch_owners.json"))
	proxy.upstreamFiles = newUpstreamFileMappingStore(proxy.ownerStorePath("upstream_file_mappings.json"))

	// Commit custom pricing catalog atomically only after full proxy initialization succeeded.
	if candidatePricingCatalog != nil {
		cost.SwapDefaultCatalog(candidatePricingCatalog)
	}

	// Dynamic master guard delegates to current authGate so hot-reloads update master auth immediately.
	dynamicMasterGuard := proxy.MasterGuard()
	adminServer := admin.NewAdminServer(authManager, dynamicMasterGuard)
	adminServer.SetStatsProvider(proxy)
	adminServer.SetReloader(proxy)
	adminServer.SetProviderCatalog(proxy)
	adminServer.SetAccountStatusProvider(proxy)
	adminServer.SetAuditFunc(proxy.emitControlPlaneAudit)
	proxy.adminServer = adminServer

	// Publish lock-free routing and runtime snapshots after all subsystems finish initializing.
	// When no endpoints were built from config (common in tests attaching mock endpoints
	// immediately after NewProxyServer), leave routingSnap nil for lazy initialization.
	if len(proxy.endpoints) > 0 {
		proxy.rebuildRoutingSnapshotLocked()
	}
	proxy.runtimeSnap.Store(proxy.buildRuntimeSnapshotLocked(false))

	committed = true
	return proxy, nil
}

// AdminServer returns the proxy's attached AdminServer instance.
func (s *ModelProxy) AdminServer() *admin.AdminServer {
	if s == nil {
		return nil
	}
	return s.adminServer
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
	currentSQLStore := s.sqlStore
	prevPricingFile := ""
	if s.config != nil {
		prevPricingFile = strings.TrimSpace(s.config.PricingFile)
	}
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

	if _, err := parseCredentialStrategy(newCfg); err != nil {
		return err
	}

	newHedgePolicy, err := parseHedgePolicy(newCfg.HedgeConfig)
	if err != nil {
		return err
	}

	newBreakerCfg, err := parseCircuitBreakerConfig(newCfg)
	if err != nil {
		return err
	}

	newPresetDefs, err := buildPresetDefinitions(newCfg.Presets)
	if err != nil {
		return err
	}

	newResidencyGroups, err := buildResidencyRegistry(newCfg.ResidencyGroups)
	if err != nil {
		return err
	}

	newEncryptor, err := buildFieldEncryptor(newCfg)
	if err != nil {
		return err
	}

	var (
		newUsageCallback       *billing.CallbackDispatcher
		newAlertMonitor        *alerting.Monitor
		newPassthrough         *passthroughRouter
		newGuardrailsCloser    io.Closer
		newMCPGateway          *mcp.Gateway
		newRateLimiter         *security.AdvancedRateLimiter
		newTokenRateLimiter    *security.AdvancedRateLimiter
		newCacheManager        *cache.CacheManager
		newContentFilter       *security.ContentFilter
		newSecurityManager     *security.SecurityManager
		newRemotePricingSyncer *cost.RemotePricingSyncer
		newGCPBillingSyncer    *cost.GCPBillingSyncer
		newEndpoints           []provider.AiEndpoint
	)

	reloadCommitted := false
	defer func() {
		if reloadCommitted {
			return
		}
		shutdownEndpoints(newEndpoints, s.logger)
		if newSecurityManager != nil {
			_ = newSecurityManager.Close()
		}
		if newContentFilter != nil {
			_ = newContentFilter.Close()
		}
		if newCacheManager != nil {
			newCacheManager.Stop()
		}
		if newRemotePricingSyncer != nil {
			newRemotePricingSyncer.Stop()
		}
		if newGCPBillingSyncer != nil {
			newGCPBillingSyncer.Stop()
		}
		if newRateLimiter != nil {
			_ = newRateLimiter.Close()
		}
		if newTokenRateLimiter != nil {
			_ = newTokenRateLimiter.Close()
		}
		if newMCPGateway != nil {
			_ = newMCPGateway.Close()
		}
		if newGuardrailsCloser != nil {
			_ = newGuardrailsCloser.Close()
		}
		newPassthrough.Close()
		closeAlertMonitorWithTimeout(newAlertMonitor)
		closeCallbackWithTimeout(newUsageCallback)
	}()

	newUsageCallback, err = buildUsageCallback(newCfg.UsageCallback, s.logger)
	if err != nil {
		return fmt.Errorf("failed to reload usage callback: %w", err)
	}

	newAlertMonitor, err = buildAlertMonitor(newCfg.Alerting, s.stateManager, s.logger)
	if err != nil {
		return fmt.Errorf("failed to reload alert monitor: %w", err)
	}

	newVertexBatch, err := buildVertexBatchClient(newCfg, newUsageCallback)
	if err != nil {
		return fmt.Errorf("failed to reload vertex batch client: %w", err)
	}

	newPassthrough, err = newPassthroughRouter(newCfg.PassthroughRoutes)
	if err != nil {
		return fmt.Errorf("failed to reload passthrough routes: %w", err)
	}

	newDownloader, err := buildImageDownloader(s.stateManager, newCfg)
	if err != nil {
		return err
	}
	if newDownloader == nil {
		newDownloader = currentDownloader
	}

	var newGuardrails *guardrails.Pipeline
	newGuardrails, newGuardrailsCloser, err = buildGuardrailsPipeline(newCfg.Guardrails, s.logger)
	if err != nil {
		return err
	}

	newMCPGateway, err = buildMCPGateway(newCfg, s.logger)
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

	var candidatePricingCatalog *cost.PricingCatalog
	newPricingFile := strings.TrimSpace(newCfg.PricingFile)
	if newPricingFile != "" {
		candidatePricingCatalog, err = cost.BuildCatalogFromFile(newPricingFile)
		if err != nil {
			return fmt.Errorf("failed to reload pricing file: %w", err)
		}
	}

	var newPIIMasker *security.PIIMasker
	newPIIMasker, newRateLimiter, newTokenRateLimiter, err = buildSecuritySubsystems(newCfg, s.logger)
	if err != nil {
		return err
	}

	newContentFilter, err = buildContentFilter(newCfg, s.logger)
	if err != nil {
		return err
	}
	newGuardrails = attachContentFilterToGuardrails(newGuardrails, newContentFilter, s.logger)

	newCacheManager, err = buildCacheManager(newCfg, currentMonitor, s.logger)
	if err != nil {
		return err
	}
	if newCacheManager != nil {
		newCacheManager.SetEmbedder(&proxyCacheEmbedder{proxy: s})
		newCacheManager.SetPolicyVersion(computePolicyVersion(newCfg, newGuardrails != nil, s.policyEpoch.Load()))
	}

	var newRealtimeProxy *protocol.RealtimeProxy
	if newCfg.EnableRealtime {
		newRealtimeProxy = s.buildRealtimeProxy(newCfg)
	}

	var newResponsesWSProxy *protocol.ResponsesWSProxy
	if newCfg.EnableResponsesWS || strings.TrimSpace(newCfg.ResponsesWSUpstreamURL) != "" {
		newResponsesWSProxy = s.buildResponsesWSProxy(newCfg)
	}

	newSecurityManager, err = buildSecurityManager(newCfg, currentSQLStore, s.logger)
	if err != nil {
		return err
	}

	newPayloadEngine, err := buildPayloadEngine(newCfg)
	if err != nil {
		return err
	}

	newRequestSpool, err := buildRequestSpool(newCfg)
	if err != nil {
		return err
	}

	newRemotePricingSyncer, err = buildRemotePricingSyncer(newCfg)
	if err != nil {
		return err
	}

	newGCPBillingSyncer, err = buildGCPBillingSyncer(newCfg)
	if err != nil {
		return err
	}

	newFallbackPolicy := buildFallbackPolicy(newCfg)
	newErrorClassifier, err := buildErrorClassifier(newFallbackPolicy)
	if err != nil {
		return err
	}

	declaredEndpoints := countConfiguredEndpoints(newStatus)
	newEndpoints = buildEndpoints(newStatus, newCfg, newDownloader, s.logger)
	if declaredEndpoints > 0 && len(newEndpoints) == 0 && !s.hasCustomEndpointForStatus(newStatus) && len(s.getOAuthEndpoints()) == 0 {
		return fmt.Errorf("reload aborted: 0 of %d configured endpoints constructed successfully", declaredEndpoints)
	}

	newOIDCAuth, err := buildOIDCAuthenticator(newCfg)
	if err != nil {
		return fmt.Errorf("failed to reload OIDC authenticator: %w", err)
	}
	if newOIDCAuth != nil && newSecurityManager != nil && newSecurityManager.SessionManager() != nil {
		newOIDCAuth.SetSessionStore(oidcSessionStoreAdapter{sm: newSecurityManager.SessionManager()})
	}

	newJWTManager := buildJWTManager(newCfg, s.logger)
	var reloadCookieAuth func(r *http.Request) (auth.Identity, auth.Decision)
	if _, existingSigner := s.getSAMLServiceProvider(); existingSigner != nil {
		reloadCookieAuth = s.authenticateSAMLCookie
	}
	newAuthGate := buildAuthGateWithCookie(newCfg, currentAuthManager, newOIDCAuth, newJWTManager, reloadCookieAuth)
	newFallbacks := cloneFallbackModels(newCfg.FallbackModels)
	newBgCtx, newBgCancel := context.WithCancel(context.Background())

	if s.router != nil {
		s.router.SetResidencyRegistry(newResidencyGroups)
		s.router.SetCooldownTracker(s.cooldownTracker)
		s.router.SetCircuitBreakers(s.circuitBreakers)
		if newCfg.Routing != nil {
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
	}

	// Atomically swap live state under exclusive write lock.
	s.mutex.Lock()
	oldEndpoints := s.endpoints
	oldRateLimiter := s.rateLimiter
	oldTokenRateLimiter := s.activeTokenRateLimiter
	if oldTokenRateLimiter == nil {
		oldTokenRateLimiter = s.tokenRateLimiter
	}
	oldCacheManager := s.cacheManager
	oldGuardrailsCloser := s.guardrailsCloser
	oldMCPGateway := s.mcpGateway
	oldUsageCallback := s.usageCallback
	oldAlertMonitor := s.alertMonitor
	oldPassthrough := s.passthrough
	oldContentFilter := s.contentFilter
	oldSecurityManager := s.securityManager
	oldRemotePricingSyncer := s.remotePricingSyncer
	oldGCPBillingSyncer := s.gcpBillingSyncer
	oldBgCancel := s.bgCancel
	activeCacheAPI := s.cacheAPI
	activeSQLStore := s.sqlStore

	var replacedDuringReload []provider.AiEndpoint
	newEndpoints, replacedDuringReload = mergeCustomEndpointsLocked(newEndpoints, newStatus, s.customEndpoints, newDownloader)
	if len(s.oauthEndpoints) > 0 {
		newEndpoints = append(newEndpoints, s.oauthEndpoints...)
	}
	retireEndpoints := filterRetirableEndpoints(oldEndpoints, s.customEndpoints)
	if len(s.oauthEndpoints) > 0 {
		filtered := make([]provider.AiEndpoint, 0, len(retireEndpoints))
		for _, ep := range retireEndpoints {
			keep := false
			for _, oep := range s.oauthEndpoints {
				if sameEndpoint(ep, oep) {
					keep = true
					break
				}
			}
			if !keep {
				filtered = append(filtered, ep)
			}
		}
		retireEndpoints = filtered
	}
	retireEndpoints = append(retireEndpoints, replacedDuringReload...)

	s.endpoints = newEndpoints
	s.endpointStatus = newStatus
	s.exactModels = buildExactModelsIndex(newStatus)
	finalEndpointCount := len(newEndpoints)
	s.config = newCfg
	setCostResponseHeaders(newCfg.CostResponseHeaders)
	s.retryInterval = retryInterval
	s.pingInterval = pingInterval
	s.requestTimeout = requestTimeout
	s.authGate = newAuthGate
	s.oidcAuth = newOIDCAuth
	s.jwtManager = newJWTManager
	s.fallbackModels = newFallbacks
	s.fallbackPolicy = newFallbackPolicy
	s.errorClassifier = newErrorClassifier
	s.residencyGroups = newResidencyGroups
	s.usageCallback = newUsageCallback
	s.alertMonitor = newAlertMonitor
	s.vertexBatch = newVertexBatch
	s.passthrough = newPassthrough
	s.bgCancel = newBgCancel
	s.imageDownloader = newDownloader
	s.piiMasker = newPIIMasker
	s.rateLimiter = newRateLimiter
	s.activeTokenRateLimiter = newTokenRateLimiter
	s.cacheManager = newCacheManager
	s.guardrails = newGuardrails
	s.guardrailsCloser = newGuardrailsCloser
	s.mcpGateway = newMCPGateway
	s.realtimeProxy = newRealtimeProxy
	s.responsesWSProxy = newResponsesWSProxy
	s.contentFilter = newContentFilter
	s.securityManager = newSecurityManager
	s.encryptor = newEncryptor
	if activeSQLStore != nil {
		activeSQLStore.SetFieldCipher(resolveSQLFieldCipher(newSecurityManager, newEncryptor))
	}
	s.payloadEngine = newPayloadEngine
	s.requestSpool = newRequestSpool
	s.remotePricingSyncer = newRemotePricingSyncer
	s.gcpBillingSyncer = newGCPBillingSyncer
	s.pingUnhealthy = make(map[string]bool)
	if s.modelAliases == nil {
		s.modelAliases = routing.NewModelAliasResolver(newCfg.ModelAliases)
	} else {
		s.modelAliases.Update(newCfg.ModelAliases)
	}
	if s.presets == nil {
		s.presets = routing.NewPresetRegistry(newPresetDefs)
	} else {
		s.presets.Update(newPresetDefs)
	}
	s.rebuildRoutingSnapshotLocked()
	s.runtimeSnap.Store(s.buildRuntimeSnapshotLocked(true))
	reloadCommitted = true
	s.mutex.Unlock()

	if newAlertMonitor != nil && newCfg.Alerting != nil && len(newCfg.Alerting.BalanceChecks) > 0 {
		newAlertMonitor.StartBalanceLoop(newBgCtx)
	}
	if newRemotePricingSyncer != nil {
		newRemotePricingSyncer.Start(newBgCtx)
	}
	if newGCPBillingSyncer != nil {
		newGCPBillingSyncer.Start(newBgCtx)
	}
	if activeSQLStore != nil {
		s.startBudgetResetLoop(newBgCtx)
	}

	// Commit pricing catalog and live CacheAPI target only after atomic state swap.
	if candidatePricingCatalog != nil {
		cost.SwapDefaultCatalog(candidatePricingCatalog)
	} else if prevPricingFile != "" {
		cost.ResetDefaultCatalog()
	}
	if activeCacheAPI != nil {
		activeCacheAPI.SetManager(newCacheManager)
	}

	if s.hedgeExecutor != nil {
		s.hedgeExecutor.UpdatePolicy(newHedgePolicy)
	}
	if s.circuitBreakers != nil {
		s.circuitBreakers.UpdateConfig(newBreakerCfg)
	}

	// Cleanly retire replaced resources outside the lock.
	if oldBgCancel != nil {
		oldBgCancel()
	}
	if oldRemotePricingSyncer != nil {
		oldRemotePricingSyncer.Stop()
	}
	if oldGCPBillingSyncer != nil {
		oldGCPBillingSyncer.Stop()
	}
	shutdownEndpoints(retireEndpoints, s.logger)
	if oldSecurityManager != nil {
		_ = oldSecurityManager.Close()
	}
	if oldContentFilter != nil {
		_ = oldContentFilter.Close()
	}
	if oldRateLimiter != nil {
		_ = oldRateLimiter.Close()
	}
	if oldTokenRateLimiter != nil {
		_ = oldTokenRateLimiter.Close()
	}
	if oldCacheManager != nil {
		oldCacheManager.Stop()
	}
	if oldGuardrailsCloser != nil {
		_ = oldGuardrailsCloser.Close()
	}
	if oldMCPGateway != nil {
		_ = oldMCPGateway.Close()
	}
	oldPassthrough.Close()
	closeAlertMonitorWithTimeout(oldAlertMonitor)
	closeCallbackWithTimeout(oldUsageCallback)

	if s.logger != nil {
		s.logger.Infow("Configuration reloaded successfully", "endpoints", finalEndpointCount)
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

// buildExactModelsIndex precomputes an immutable O(1) lookup set for all four
// (provider, region, model) filter combinations used by hasExactConfiguredModel.
func buildExactModelsIndex(status ogem.ProvidersStatus) map[string]struct{} {
	idx := make(map[string]struct{})
	if status == nil {
		return idx
	}
	addModel := func(prov, reg, name string) {
		if name == "" {
			return
		}
		idx["\x00\x00"+name] = struct{}{}
		idx[prov+"\x00\x00"+name] = struct{}{}
		idx["\x00"+reg+"\x00"+name] = struct{}{}
		idx[prov+"\x00"+reg+"\x00"+name] = struct{}{}
	}
	status.ForEach(func(providerName string, _ ogem.ProviderStatus, region string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		for _, m := range models {
			if m == nil {
				continue
			}
			addModel(providerName, region, m.Name)
			for _, other := range m.OtherNames {
				addModel(providerName, region, other)
			}
		}
		return false
	})
	return idx
}

// AccountStatuses implements admin.AccountStatusProvider, returning non-sensitive
// healthy vs total key pool counts across both compat KeyPool endpoints and native
// single/multi-account pools. Raw API keys are NEVER exposed.
func (s *ModelProxy) AccountStatuses() []admin.AccountPoolStatus {
	if s == nil {
		return []admin.AccountPoolStatus{}
	}

	s.mutex.RLock()
	activeEndpoints := make([]provider.AiEndpoint, len(s.endpoints))
	copy(activeEndpoints, s.endpoints)
	unhealthy := make(map[string]bool, len(s.pingUnhealthy))
	for k, v := range s.pingUnhealthy {
		unhealthy[k] = v
	}
	s.mutex.RUnlock()

	cooldowns := make(map[string]time.Time)
	if ct := s.CooldownTracker(); ct != nil {
		for _, snap := range ct.Snapshot() {
			if snap.Provider == "" || snap.Region == "" {
				continue
			}
			key := snap.Provider + "/" + snap.Region
			if prev, exists := cooldowns[key]; !exists || snap.Until.After(prev) {
				cooldowns[key] = snap.Until
			}
		}
	}

	var breakerSnaps map[string]routing.CircuitSnapshot
	if s.circuitBreakers != nil {
		breakerSnaps = s.circuitBreakers.Snapshot()
	}

	now := time.Now()
	isEndpointHealthy := func(prov, reg string) bool {
		if unhealthy[prov+"/"+reg] {
			return false
		}
		if until, ok := cooldowns[prov+"/"+reg]; ok && now.Before(until) {
			return false
		}
		cbKey := prov
		if reg != "" {
			cbKey = prov + ":" + reg
		}
		if snap, ok := breakerSnaps[cbKey]; ok && snap.State == routing.BreakerOpen {
			if snap.OpenedUntil == nil || now.Before(*snap.OpenedUntil) {
				return false
			}
		}
		return true
	}

	type poolKey struct {
		provider string
		region   string
	}
	pools := make(map[poolKey]*admin.AccountPoolStatus)
	getOrCreate := func(prov, reg string) *admin.AccountPoolStatus {
		k := poolKey{provider: prov, region: reg}
		st, ok := pools[k]
		if !ok {
			st = &admin.AccountPoolStatus{
				Provider: prov,
				Region:   reg,
			}
			pools[k] = st
		}
		return st
	}

	for _, ep := range activeEndpoints {
		if ep == nil {
			continue
		}
		prov := ep.Provider()
		reg := ep.Region()
		baseReg := baseRegionName(reg)

		if compatEP, ok := unwrapEndpoint(ep).(*compat.Endpoint); ok {
			snap := compatEP.KeyPoolSnapshot()
			if len(snap) == 0 {
				continue
			}
			healthy := 0
			for _, entry := range snap {
				if entry.Healthy {
					healthy++
				}
			}
			st := getOrCreate(prov, baseReg)
			st.TotalKeys += len(snap)
			st.HealthyKeys += healthy
			continue
		}

		if poolEP, ok := unwrapEndpoint(ep).(*provider.CredentialPoolEndpoint); ok {
			snaps := poolEP.Snapshot()
			if len(snaps) == 0 {
				continue
			}
			healthy := 0
			for _, entry := range snaps {
				if entry.Enabled && !entry.AccountCooledDown {
					healthy++
				}
			}
			st := getOrCreate(prov, baseReg)
			st.TotalKeys += len(snaps)
			st.HealthyKeys += healthy
			continue
		}

		st := getOrCreate(prov, baseReg)
		st.TotalKeys++
		if isEndpointHealthy(prov, reg) {
			st.HealthyKeys++
		}
	}

	out := make([]admin.AccountPoolStatus, 0, len(pools))
	for _, st := range pools {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Region < out[j].Region
	})
	return out
}

func (s *ModelProxy) getModelAliases() *routing.ModelAliasResolver {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.modelAliases
	}
	s.mutex.RLock()
	r := s.modelAliases
	s.mutex.RUnlock()
	return r
}

func (s *ModelProxy) getPresets() *routing.PresetRegistry {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.presets
	}
	s.mutex.RLock()
	p := s.presets
	s.mutex.RUnlock()
	return p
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
		auditLog := s.auditLogger
		cf := s.contentFilter
		rl := s.rateLimiter
		trl := s.activeTokenRateLimiter
		if trl == nil {
			trl = s.tokenRateLimiter
		}
		origTRL := s.tokenRateLimiter
		cm := s.cacheManager
		gCloser := s.guardrailsCloser
		mcpGW := s.mcpGateway
		tm := s.tenantManager
		bgCancel := s.bgCancel
		usageCB := s.usageCallback
		alertMon := s.alertMonitor
		pt := s.passthrough
		pricingSyncer := s.remotePricingSyncer
		gcpSyncer := s.gcpBillingSyncer
		oPool := s.oauthPool
		sqlSt := s.sqlStore
		policyRouter := s.policyRouter
		fallbackSM := s.fallbackSessionMgr
		secProv := s.secretProvider
		s.mutex.RUnlock()

		if bgCancel != nil {
			bgCancel()
		}
		if pricingSyncer != nil {
			pricingSyncer.Stop()
		}
		if gcpSyncer != nil {
			gcpSyncer.Stop()
		}
		// Drain pending async spend logs and audit events BEFORE closing sqlStore.
		s.stopSpendLogWriter()
		if auditLog != nil {
			if err := auditLog.Close(); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to close audit logger", "error", err)
			}
		}
		if s.router != nil {
			_ = s.router.Close()
		}
		closeCallbackWithTimeout(usageCB)
		closeAlertMonitorWithTimeout(alertMon)
		pt.Close()
		if monitor != nil {
			mCtx, mCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := monitor.Shutdown(mCtx); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to shut down monitoring manager", "error", err)
			}
			mCancel()
		}
		if cf != nil {
			_ = cf.Close()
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
		if origTRL != nil && origTRL != trl {
			_ = origTRL.Close()
		}
		if cm != nil {
			cm.Stop()
		}
		if gCloser != nil {
			_ = gCloser.Close()
		}
		if policyRouter != nil {
			_ = policyRouter.Close()
		}
		if fallbackSM != nil {
			_ = fallbackSM.Close()
		}
		if secProv != nil {
			if err := secProv.Close(); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to close secret manager provider", "error", err)
			}
		}
		if mcpGW != nil {
			_ = mcpGW.Close()
		}
		if tm != nil {
			tm.Stop()
		}
		if oPool != nil {
			if err := oPool.Close(); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to close oauth pool", "error", err)
			}
		}
		if sqlSt != nil {
			if err := sqlSt.Close(); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to close SQL store", "error", err)
			}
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

// MasterGuard returns a dynamic auth.Guard delegating to the active authGate so
// hot-reloaded master keys take effect immediately across all control-plane APIs.
func (s *ModelProxy) MasterGuard() auth.Guard {
	return auth.GuardFunc(func(r *http.Request) auth.Decision {
		return s.getAuthGate().AuthorizeMaster(r)
	})
}

func (s *ModelProxy) hasBackofficeUI() bool {
	if s == nil {
		return false
	}
	s.mutex.RLock()
	cfg := s.config
	s.mutex.RUnlock()
	return cfg != nil && strings.TrimSpace(cfg.UIDir) != ""
}

// HandleLegacyAdminCreateKey serves POST /admin/api/keys/create through unified RBAC
// (PermKeysWrite) and control-plane audit logging while preserving the legacy response shape.
func (s *ModelProxy) HandleLegacyAdminCreateKey(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if !auth.Enforce(s.RequirePermission(auth.PermKeysWrite), w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	authMgr := s.getAuthManager()
	if authMgr == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "virtual key manager not configured")
		return
	}

	bodyBytes, err := readBoundedBody(w, r, maxControlBodyBytes)
	if err != nil {
		writeBodyReadError(w, err)
		return
	}

	var req struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Budget      *float64 `json:"budget"`
		MaxRequests *int64   `json:"max_requests"`
		Models      []string `json:"models"`
		Permissions []string `json:"permissions"`
	}
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Budget != nil && (math.IsNaN(*req.Budget) || math.IsInf(*req.Budget, 0) || *req.Budget < 0) {
		http.Error(w, "Budget must be non-negative", http.StatusBadRequest)
		return
	}
	if req.MaxRequests != nil && *req.MaxRequests < 0 {
		http.Error(w, "Max requests must be non-negative", http.StatusBadRequest)
		return
	}

	name := req.Name
	if name == "" {
		name = "API Key"
	}
	description := req.Description
	if description == "" {
		description = "Generated via admin UI"
	}
	var allowedModels []string
	if len(req.Models) > 0 {
		allowedModels = append([]string(nil), req.Models...)
	}

	virtualKey, err := authMgr.CreateKey(r.Context(), &auth.KeyRequest{
		Name:        name,
		Description: description,
		Models:      allowedModels,
		MaxRequests: req.MaxRequests,
		Budget:      req.Budget,
	})
	if err != nil {
		http.Error(w, "Failed to create key", http.StatusInternalServerError)
		return
	}

	s.mirrorVirtualKeyCreate(r.Context(), virtualKey.ID, virtualKey.Key)
	s.emitControlPlaneAudit(r, "create", "virtual_key", virtualKey.ID, "success", map[string]any{
		"name": virtualKey.Name,
	})

	if err := writeJSON(w, map[string]any{
		"id":           virtualKey.ID,
		"name":         virtualKey.Name,
		"virtual_key":  virtualKey.Key,
		"budget":       virtualKey.Budget,
		"max_requests": virtualKey.MaxRequests,
		"models":       virtualKey.Models,
		"created_at":   virtualKey.CreatedAt,
	}); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode legacy admin create key response", "error", err)
	}
}

// HandleLegacyAdminDeleteKey serves DELETE /admin/api/keys/delete?key=<id> through unified RBAC
// (PermKeysWrite) and control-plane audit logging while preserving the legacy response shape.
func (s *ModelProxy) HandleLegacyAdminDeleteKey(w http.ResponseWriter, r *http.Request) {
	setControlPlaneSecurityHeaders(w)
	if !auth.Enforce(s.RequirePermission(auth.PermKeysWrite), w, r) {
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	authMgr := s.getAuthManager()
	if authMgr == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "virtual_keys_disabled", "virtual key manager not configured")
		return
	}

	keyID := strings.TrimSpace(r.URL.Query().Get("key"))
	if keyID == "" {
		http.Error(w, "Missing 'key' parameter", http.StatusBadRequest)
		return
	}
	if err := authMgr.DeleteKey(r.Context(), keyID); err != nil {
		http.Error(w, "Failed to delete key", http.StatusInternalServerError)
		return
	}

	s.mirrorVirtualKeyDelete(r.Context(), keyID)
	s.emitControlPlaneAudit(r, "delete", "virtual_key", keyID, "success", nil)

	if err := writeJSON(w, map[string]string{"status": "deleted"}); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode legacy admin delete key response", "error", err)
	}
}

// RegisterAdminRoutes registers admin UI and reload API routes guarded by RBAC/master auth
// (routing legacy /admin/api/keys/create & /admin/api/keys/delete through PermKeysWrite + audit,
// and redirecting GET /admin(/) to /#/admin when the modern backoffice UI is served).
func (s *ModelProxy) RegisterAdminRoutes(m *http.ServeMux) {
	if s == nil || m == nil || s.adminServer == nil {
		return
	}
	adminMux := http.NewServeMux()
	s.adminServer.RegisterRoutes(adminMux)

	handleAdminRoot := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && (r.URL.Path == "/admin" || r.URL.Path == "/admin/") && s.hasBackofficeUI() {
			setControlPlaneSecurityHeaders(w)
			http.Redirect(w, r, "/#/admin", http.StatusFound)
			return
		}
		adminMux.ServeHTTP(w, r)
	}
	m.HandleFunc("/admin", handleAdminRoot)
	m.HandleFunc("/admin/", handleAdminRoot)

	for _, pattern := range []string{
		"/admin/api/stats",
		"/admin/api/reload",
		"/admin/api/providers",
		"/admin/api/accounts",
	} {
		m.Handle(pattern, adminMux)
	}
	m.HandleFunc("/admin/api/keys/create", s.HandleLegacyAdminCreateKey)
	m.HandleFunc("/admin/api/keys/delete", s.HandleLegacyAdminDeleteKey)
	if !muxHasExactPattern(m, "/admin/api/keys") {
		m.HandleFunc("/admin/api/keys", s.HandleAdminKeysCollection)
	}
}

// RegisterRoutingRoutes registers routing API routes guarded by the master key
// and wired to the proxy's live dispatch CircuitBreakerRegistry.
func (s *ModelProxy) RegisterRoutingRoutes(mux *http.ServeMux) {
	if s.router != nil {
		apiHandler := routing.NewAPIHandler(s.router, s.MasterGuard(), s.logger)
		apiHandler.SetCircuitBreakers(s.circuitBreakers)
		apiHandler.RegisterRoutes(mux)
	}
}

// RegisterTenancyRoutes mounts the master-guarded multi-tenant control-plane API
// on controlMux when tenantManager is initialized (config.EnableTenancyAPI).
func (s *ModelProxy) RegisterTenancyRoutes(controlMux *http.ServeMux) {
	if s == nil || controlMux == nil {
		return
	}
	tm := s.getTenantManager()
	if tm == nil {
		return
	}
	router := mux.NewRouter()
	api := tenancy.NewTenantAPI(tm, s.MasterGuard(), s.logger)
	api.RegisterRoutes(router)
	controlMux.Handle("/tenants", router)
	controlMux.Handle("/tenants/", router)
}

// SetCacheAPI binds api so hot-reloads atomically swap its active CacheManager.
func (s *ModelProxy) SetCacheAPI(api *cache.CacheAPI) {
	s.mutex.Lock()
	s.cacheAPI = api
	cm := s.cacheManager
	s.mutex.Unlock()
	if api != nil {
		api.SetManager(cm)
	}
}

// RegisterCacheRoutes mounts the master-guarded cache management control-plane API
// on controlMux and registers it for live hot-reload CacheManager swaps.
func (s *ModelProxy) RegisterCacheRoutes(controlMux *http.ServeMux) {
	if s == nil || controlMux == nil {
		return
	}
	cm := s.getCacheManager()
	router := mux.NewRouter()
	api := cache.NewCacheAPI(cm, s.MasterGuard(), s.logger)
	s.SetCacheAPI(api)
	api.RegisterRoutes(router)
	controlMux.Handle("/cache/", router)
}

// TenantManager returns the active multi-tenant manager, or nil when disabled.
func (s *ModelProxy) TenantManager() *tenancy.TenantManager {
	return s.getTenantManager()
}

// SetTenantManager replaces the active multi-tenant manager atomically.
func (s *ModelProxy) SetTenantManager(tm *tenancy.TenantManager) {
	s.mutex.Lock()
	s.tenantManager = tm
	s.refreshRuntimeSnapshotLocked()
	s.mutex.Unlock()
}

func (s *ModelProxy) getTenantManager() *tenancy.TenantManager {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.tenantManager
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.tenantManager
}

// SetGuardrails replaces the active guardrails pipeline atomically and bumps
// the cache policy version so prior cached entries are cleanly invalidated.
func (s *ModelProxy) SetGuardrails(pipeline *guardrails.Pipeline) {
	epoch := s.policyEpoch.Add(1)
	s.mutex.Lock()
	s.guardrails = pipeline
	cm := s.cacheManager
	cfg := s.config
	s.refreshRuntimeSnapshotLocked()
	s.mutex.Unlock()
	if cm != nil {
		cm.SetPolicyVersion(computePolicyVersion(cfg, pipeline != nil, epoch))
	}
}

func (s *ModelProxy) policyVersion() string {
	if snap := s.runtimeSnap.Load(); snap != nil {
		hasPipeline := snap.guardrails != nil || snap.hasGuardrailPolicies
		return computePolicyVersion(snap.cfg, hasPipeline, s.policyEpoch.Load())
	}
	s.mutex.RLock()
	cfg := s.config
	hasPipeline := s.guardrails != nil || (s.policyRouter != nil && len(s.policyRouter.Policies()) > 0)
	s.mutex.RUnlock()
	return computePolicyVersion(cfg, hasPipeline, s.policyEpoch.Load())
}

func (s *ModelProxy) isCacheEnabled() bool {
	if s == nil {
		return false
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.cacheEnabled
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	if s.cacheManager != nil {
		return true
	}
	return s.config != nil && s.config.EnableCache
}

// CircuitBreakers returns the active 3-state circuit breaker registry.
func (s *ModelProxy) CircuitBreakers() *routing.CircuitBreakerRegistry {
	return s.circuitBreakers
}

func (s *ModelProxy) getGuardrails() *guardrails.Pipeline {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.guardrails
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.guardrails
}

func (s *ModelProxy) getMCPGateway() *mcp.Gateway {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.mcpGateway
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.mcpGateway
}

func (s *ModelProxy) getRealtimeProxy() *protocol.RealtimeProxy {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.realtimeProxy
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.realtimeProxy
}

func (s *ModelProxy) getResponseStore() protocol.ResponseStorage {
	s.responseStoreOnce.Do(func() {
		if s.responseStore == nil {
			if isSharedStateManager(s.stateManager) {
				s.responseStore = protocol.NewStateResponseStore(s.stateManager, 24*time.Hour)
			} else {
				s.responseStore = protocol.NewResponseStore(0, 0)
			}
		}
	})
	return s.responseStore
}

func (s *ModelProxy) getAutoRouterConfig() routing.AutoRouterConfig {
	var cfg *config.Config
	if snap := s.runtimeSnap.Load(); snap != nil {
		cfg = snap.cfg
	} else {
		s.mutex.RLock()
		cfg = s.config
		s.mutex.RUnlock()
	}
	if cfg == nil || cfg.AutoRouter == nil {
		return routing.DefaultAutoRouterConfig()
	}
	return routing.AutoRouterConfig{
		FastModels:     append([]string(nil), cfg.AutoRouter.FastModels...),
		BalancedModels: append([]string(nil), cfg.AutoRouter.BalancedModels...),
		FrontierModels: append([]string(nil), cfg.AutoRouter.FrontierModels...),
	}
}

func (s *ModelProxy) getRateLimiter() *security.AdvancedRateLimiter {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.rateLimiter
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.rateLimiter
}

func (s *ModelProxy) getTokenRateLimiter() *security.AdvancedRateLimiter {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil && snap.reloaded {
		return snap.tokenRateLimiter
	}
	return s.tokenRateLimiter
}

func (s *ModelProxy) getPIIMasker() (*security.PIIMasker, bool, bool) {
	if s == nil {
		return nil, false, false
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.piiMasker, snap.enablePIIMasking, snap.enableStreamPIIRedaction
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	if s.config == nil {
		return s.piiMasker, false, false
	}
	return s.piiMasker, s.config.EnablePIIMasking, s.config.EnableStreamPIIRedaction
}

func (s *ModelProxy) getCacheManager() *cache.CacheManager {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.cacheManager
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.cacheManager
}

func (s *ModelProxy) getResidencyGroups() *routing.ResidencyRegistry {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.residencyGroups
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.residencyGroups
}

func (s *ModelProxy) getUsageCallback() *billing.CallbackDispatcher {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.usageCallback
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.usageCallback
}

func (s *ModelProxy) getAlertMonitor() *alerting.Monitor {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.alertMonitor
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.alertMonitor
}

func (s *ModelProxy) getVertexBatch() *vertex.VertexBatchClient {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.vertexBatch
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.vertexBatch
}

func (s *ModelProxy) getPassthrough() *passthroughRouter {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.passthrough
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.passthrough
}

// UsageCallback returns the active async billing callback dispatcher, or nil when disabled.
func (s *ModelProxy) UsageCallback() *billing.CallbackDispatcher {
	return s.getUsageCallback()
}

// AlertMonitor returns the active proactive operational alerting monitor, or nil when disabled.
func (s *ModelProxy) AlertMonitor() *alerting.Monitor {
	return s.getAlertMonitor()
}

// VertexBatchClient returns the active Vertex AI Message Batches client, or nil when disabled.
func (s *ModelProxy) VertexBatchClient() *vertex.VertexBatchClient {
	return s.getVertexBatch()
}

// SetVertexBatchClient atomically replaces the active Vertex AI Message Batches client.
func (s *ModelProxy) SetVertexBatchClient(client *vertex.VertexBatchClient) {
	if s == nil {
		return
	}
	s.mutex.Lock()
	s.vertexBatch = client
	s.refreshRuntimeSnapshotLocked()
	s.mutex.Unlock()
}

// SyncRoutingMetrics performs a synchronous cross-pod shared routing metrics round-trip.
func (s *ModelProxy) SyncRoutingMetrics(ctx context.Context) error {
	if s == nil || s.router == nil {
		return nil
	}
	return s.router.SyncSharedMetrics(ctx)
}

func (s *ModelProxy) getRequestTimeout() time.Duration {
	if s == nil {
		return 0
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.requestTimeout
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.requestTimeout
}

func (s *ModelProxy) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := s.getRequestTimeout()
	if timeout <= 0 {
		return ctx, noopDeadlineRestore
	}
	if parentDeadline, hasDeadline := ctx.Deadline(); hasDeadline && time.Until(parentDeadline) <= timeout {
		return ctx, noopDeadlineRestore
	}
	return context.WithTimeout(ctx, timeout)
}

// SQLStore returns the active SQL persistence store, or nil when not configured.
func (s *ModelProxy) SQLStore() *store.Store {
	if s == nil {
		return nil
	}
	return s.sqlStore
}

// AuthManager returns the active virtual key manager, or nil when disabled.
func (s *ModelProxy) AuthManager() auth.Manager {
	return s.getAuthManager()
}

func (s *ModelProxy) getAuthManager() auth.Manager {
	if s == nil {
		return nil
	}
	return s.authManager
}

func (s *ModelProxy) getMonitor() *monitoring.MonitoringManager {
	if s == nil {
		return nil
	}
	return s.monitor
}

func (s *ModelProxy) getRBACPolicy() *auth.RBACPolicy {
	if s == nil {
		return auth.NewDefaultRBACPolicy()
	}
	if p := s.rbacPolicy; p != nil {
		return p
	}
	return auth.NewDefaultRBACPolicy()
}

// AuditLogger returns the active security audit logger, or nil when disabled.
func (s *ModelProxy) AuditLogger() *security.AuditLogger {
	if s == nil {
		return nil
	}
	var (
		al     *security.AuditLogger
		secMgr *security.SecurityManager
	)
	if snap := s.runtimeSnap.Load(); snap != nil {
		al = snap.auditLogger
		secMgr = snap.securityManager
	} else {
		s.mutex.RLock()
		al = s.auditLogger
		secMgr = s.securityManager
		s.mutex.RUnlock()
	}
	if al != nil {
		return al
	}
	if secMgr != nil {
		return secMgr.AuditLogger()
	}
	return nil
}

// JWTManager returns the active JWT bearer token manager, or nil when cfg.JWT is not configured.
func (s *ModelProxy) JWTManager() *auth.JWTManager {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.jwtManager
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.jwtManager
}

// SecurityManager returns the active security manager, or nil when cfg.Security is not configured.
func (s *ModelProxy) SecurityManager() *security.SecurityManager {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.securityManager
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.securityManager
}

// KMSProvider returns the active KMS provider managed by SecurityManager, or nil when not configured.
func (s *ModelProxy) KMSProvider() security.KMSProvider {
	if mgr := s.SecurityManager(); mgr != nil {
		return mgr.KMSProvider()
	}
	return nil
}

// SessionManager returns the active session manager managed by SecurityManager, or nil when not configured.
func (s *ModelProxy) SessionManager() *security.SessionManager {
	if mgr := s.SecurityManager(); mgr != nil {
		return mgr.SessionManager()
	}
	return nil
}

// FieldEncryptor returns the active AES-256-GCM field encryptor, or nil when disabled.
func (s *ModelProxy) FieldEncryptor() *security.FieldEncryptor {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.encryptor
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.encryptor
}

func (s *ModelProxy) getFallbackPolicy() *routing.FallbackPolicy {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.fallbackPolicy
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.fallbackPolicy
}

func (s *ModelProxy) getErrorClassifier() *routing.ErrorClassifier {
	if s == nil {
		return nil
	}
	var c *routing.ErrorClassifier
	if snap := s.runtimeSnap.Load(); snap != nil {
		c = snap.errorClassifier
	} else {
		s.mutex.RLock()
		c = s.errorClassifier
		s.mutex.RUnlock()
	}
	if c == nil {
		fallback, _ := routing.NewErrorClassifier(nil)
		return fallback
	}
	return c
}

// CooldownTracker returns the model-scoped & account-level cooldown tracker.
func (s *ModelProxy) CooldownTracker() *routing.ModelCooldownTracker {
	if s == nil {
		return nil
	}
	return s.cooldownTracker
}

// PayloadEngine returns the active declarative JSON-path payload rules engine, or nil.
func (s *ModelProxy) PayloadEngine() *payload.Engine {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.payloadEngine
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.payloadEngine
}

// RequestSpool returns the active diagnostics wire spool, or nil when disabled.
func (s *ModelProxy) RequestSpool() *diagnostics.RequestSpool {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.requestSpool
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.requestSpool
}

// RemotePricingSyncer returns the active remote pricing syncer, or nil when disabled.
func (s *ModelProxy) RemotePricingSyncer() *cost.RemotePricingSyncer {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.remotePricingSyncer
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.remotePricingSyncer
}

// GCPBillingSyncer returns the active GCP Cloud Billing pricing syncer, or nil when disabled.
func (s *ModelProxy) GCPBillingSyncer() *cost.GCPBillingSyncer {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.gcpBillingSyncer
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.gcpBillingSyncer
}

// OAuthPool returns the opt-in consumer OAuth pool, or nil when disabled.
func (s *ModelProxy) OAuthPool() *oauthpool.Pool {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.oauthPool
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.oauthPool
}

func (s *ModelProxy) getOAuthEndpoints() []provider.AiEndpoint {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.oauthEndpoints
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.oauthEndpoints
}

func (s *ModelProxy) getResponsesWSProxy() *protocol.ResponsesWSProxy {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.responsesWSProxy
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.responsesWSProxy
}

func (s *ModelProxy) getKeepaliveConfig() *protocol.KeepaliveConfig {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.keepaliveCfg
	}
	s.mutex.RLock()
	cfg := s.config
	s.mutex.RUnlock()
	if cfg == nil || cfg.Keepalive == nil {
		return nil
	}
	cp := *cfg.Keepalive
	return &cp
}

func (s *ModelProxy) getStreamBootstrapConfig() (protocol.BootstrapBufferConfig, bool) {
	if s == nil {
		return protocol.BootstrapBufferConfig{}, false
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.streamBootstrapCfg, snap.streamBootstrapEnabled
	}
	s.mutex.RLock()
	cfg := s.config
	s.mutex.RUnlock()
	if cfg != nil && cfg.StreamBootstrap != nil {
		if cfg.StreamBootstrap.MaxFrames < 0 {
			return protocol.BootstrapBufferConfig{}, false
		}
		return *cfg.StreamBootstrap, true
	}
	return protocol.BootstrapBufferConfig{MaxFrames: protocol.DefaultBootstrapMaxFrames}, true
}

const (
	spendLogBatchSize     = 128
	spendLogFlushInterval = 75 * time.Millisecond
)

func (s *ModelProxy) startSpendLogWriter() {
	if s == nil || s.sqlStore == nil {
		return
	}
	s.spendLogMu.Lock()
	if s.spendLogCh != nil || s.spendLogClosed {
		s.spendLogMu.Unlock()
		return
	}
	ch := make(chan *store.SpendLog, spendLogQueueCapacity)
	done := make(chan struct{})
	s.spendLogCh = ch
	s.spendLogDone = done
	st := s.sqlStore
	s.spendLogMu.Unlock()

	go func() {
		defer close(done)

		batch := make([]*store.SpendLog, 0, spendLogBatchSize)
		flush := func() {
			if len(batch) == 0 {
				return
			}
			var (
				orgDeltas  map[string]float64
				teamDeltas map[string]float64
				userDeltas map[string]float64
			)
			for _, rec := range batch {
				if rec.CostUSD <= 0 {
					continue
				}
				if rec.OrgID != "" {
					if orgDeltas == nil {
						orgDeltas = make(map[string]float64)
					}
					orgDeltas[rec.OrgID] += rec.CostUSD
				}
				if rec.TeamID != "" {
					if teamDeltas == nil {
						teamDeltas = make(map[string]float64)
					}
					teamDeltas[rec.TeamID] += rec.CostUSD
				}
				if rec.UserID != "" {
					if userDeltas == nil {
						userDeltas = make(map[string]float64)
					}
					userDeltas[rec.UserID] += rec.CostUSD
				}
			}
			wCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := st.ApplySpendBatch(wCtx, batch, orgDeltas, teamDeltas, userDeltas); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to persist async spend log batch", "count", len(batch), "error", err)
			}
			cancel()
			clear(batch)
			batch = batch[:0]
		}

		var (
			timer  *time.Timer
			timerC <-chan time.Time
		)
		stopTimer := func() {
			if timer != nil {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timerC = nil
			}
		}
		startTimer := func() {
			if timer == nil {
				timer = time.NewTimer(spendLogFlushInterval)
			} else {
				timer.Reset(spendLogFlushInterval)
			}
			timerC = timer.C
		}
		defer stopTimer()

		for {
			select {
			case rec, ok := <-ch:
				if !ok {
					flush()
					return
				}
				if rec == nil {
					continue
				}
				if len(batch) == 0 {
					startTimer()
				}
				batch = append(batch, rec)
				if len(batch) >= spendLogBatchSize {
					stopTimer()
					flush()
				}
			case <-timerC:
				timerC = nil
				flush()
			}
		}
	}()
}

// enqueueSpendLog pushes a spend log record onto the bounded async SQL writer
// without ever blocking the inference hot path.
func (s *ModelProxy) enqueueSpendLog(rec *store.SpendLog) {
	if s == nil || rec == nil {
		return
	}
	s.spendLogMu.RLock()
	defer s.spendLogMu.RUnlock()
	if s.spendLogClosed || s.spendLogCh == nil {
		return
	}
	select {
	case s.spendLogCh <- rec:
	default:
		if s.logger != nil {
			s.logger.Warnw("Async spend log queue full; dropping record", "request_id", rec.RequestID)
		}
	}
}

func (s *ModelProxy) stopSpendLogWriter() {
	if s == nil {
		return
	}
	s.spendLogMu.Lock()
	if s.spendLogClosed {
		done := s.spendLogDone
		s.spendLogMu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	s.spendLogClosed = true
	ch := s.spendLogCh
	done := s.spendLogDone
	s.spendLogCh = nil
	s.spendLogMu.Unlock()

	if ch != nil {
		close(ch)
	}
	if done != nil {
		<-done
	}
}

func (s *ModelProxy) startBudgetResetLoop(ctx context.Context) {
	if s == nil || s.sqlStore == nil {
		return
	}
	st := s.sqlStore
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				rCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				n, err := st.CheckAndResetBudgets(rCtx, now.UTC())
				cancel()
				if err != nil && ctx.Err() == nil && s.logger != nil {
					s.logger.Warnw("Periodic budget reset check failed", "error", err)
				} else if n > 0 && s.logger != nil {
					s.logger.Infow("Periodic budget reset completed", "reset_count", n)
				}
			}
		}
	}()
}

// emitControlPlaneAudit emits a structured security audit event (persisted into the
// tamper-evident SQL audit_logs hash chain when a SQL store is configured).
func (s *ModelProxy) emitControlPlaneAudit(
	r *http.Request,
	action string,
	resourceType string,
	resourceID string,
	result string,
	details map[string]any,
) {
	al := s.AuditLogger()
	if al == nil {
		return
	}
	var actorID, actorEmail, actorRole, orgID, teamID, ipAddr, ua, endpoint, method, reqID string
	if r != nil {
		endpoint = r.URL.Path
		method = r.Method
		ipAddr = clientIPFromRequest(r)
		ua = r.UserAgent()
		reqID = RequestIDFromContext(r.Context())
		if reqID == "" {
			reqID = strings.TrimSpace(r.Header.Get("X-Request-Id"))
		}
		principal := s.resolveCallerPrincipal(r)
		actorID = principal.Subject
		actorEmail = principal.Email
		actorRole = string(principal.Role)
		orgID = principal.OrgID
		teamID = principal.TeamID
	}
	if result == "" {
		result = "success"
	}
	meta := map[string]string{
		"actor_email": actorEmail,
		"actor_role":  actorRole,
		"org_id":      orgID,
		"team_id":     teamID,
		"resource_id": resourceID,
	}
	al.LogEventSync(security.AuditEvent{
		Timestamp: time.Now().UTC(),
		Type:      security.AuditEventConfiguration,
		Severity:  security.AuditSeverityInfo,
		UserID:    actorID,
		IPAddress: ipAddr,
		UserAgent: ua,
		Endpoint:  endpoint,
		Method:    method,
		Message:   fmt.Sprintf("%s %s %s (%s)", action, resourceType, resourceID, result),
		Details:   details,
		RequestID: reqID,
		Resource:  resourceType,
		Action:    action,
		Result:    result,
		Metadata:  meta,
	})
}
