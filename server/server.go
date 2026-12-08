package server

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/admin"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/claude"
	"github.com/yanolja/ogem/provider/cohere"
	"github.com/yanolja/ogem/provider/groq"
	"github.com/yanolja/ogem/provider/mistral"
	openaiProvider "github.com/yanolja/ogem/provider/openai"
	"github.com/yanolja/ogem/provider/openrouter"
	"github.com/yanolja/ogem/provider/studio"
	"github.com/yanolja/ogem/provider/vclaude"
	"github.com/yanolja/ogem/provider/vertex"
	"github.com/yanolja/ogem/provider/xai"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/utils/copy"
	"github.com/yanolja/ogem/utils/env"
)

type (
	BadRequestError     struct{ error }
	InternalServerError struct{ error }
	RateLimitError      struct{ error }
	RequestTimeoutError struct{ error }
	UnavailableError    struct{ error }
)

type ModelProxy struct {
	// Endpoints to use for generating completions.
	endpoints []provider.AiEndpoint

	// Status of the endpoints. Used for latency checking and rate limiting.
	endpointStatus ogem.ProvidersStatus

	// Mutex to synchronize access to the endpoints and endpointStatus.
	mutex sync.RWMutex

	// State manager for rate limiting and caching
	stateManager state.Manager

	// Cleanup function from memory manager if using in-memory state
	cleanup func()

	// Interval to retry when no available endpoints are found.
	retryInterval time.Duration

	// Interval to update the status of the providers.
	pingInterval time.Duration

	// Configuration for the proxy server.
	config *config.Config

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

	// Monitoring manager for metrics and observability
	monitor *monitoring.MonitoringManager

	// File manager for uploads and fine-tuning support
	fileManager *files.Manager

	// Fine-tuning job ownership store for tenant isolation
	jobOwners     *jobOwnerStore
	jobOwnersOnce sync.Once
}

func newEndpoint(provider string, region string, config *config.Config) (provider.AiEndpoint, error) {
	switch provider {
	case "claude":
		if region != "claude" {
			return nil, fmt.Errorf("region is not supported for claude provider")
		}
		return claude.NewEndpoint(config.ClaudeApiKey)
	case "mistral":
		if region != "mistral" {
			return nil, fmt.Errorf("region is not supported for mistral provider")
		}
		return mistral.NewEndpoint(region, "", config.MistralApiKey)
	case "xai":
		if region != "xai" {
			return nil, fmt.Errorf("region is not supported for xai provider")
		}
		return xai.NewEndpoint(region, "", config.XAIApiKey)
	case "groq":
		if region != "groq" {
			return nil, fmt.Errorf("region is not supported for groq provider")
		}
		return groq.NewEndpoint(region, "", config.GroqApiKey)
	case "cohere":
		if region != "cohere" {
			return nil, fmt.Errorf("region is not supported for cohere provider")
		}
		return cohere.NewEndpoint(region, "", config.CohereApiKey)
	case "openrouter":
		if region != "openrouter" {
			return nil, fmt.Errorf("region is not supported for openrouter provider")
		}
		return openrouter.NewEndpoint(region, "", config.OpenRouterApiKey)
	case "vclaude":
		return vclaude.NewEndpoint(config.GoogleCloudProject, region)
	case "vertex":
		return vertex.NewEndpoint(config.GoogleCloudProject, region)
	case "studio":
		if region != "studio" {
			return nil, fmt.Errorf("region is not supported for studio provider")
		}
		return studio.NewEndpoint(config.GenaiStudioApiKey)
	case "openai":
		if region != "openai" {
			return nil, fmt.Errorf("region is not supported for openai provider")
		}
		return openaiProvider.NewEndpoint("openai", "openai", "https://api.openai.com/v1", config.OpenAiApiKey)
	default:
		return nil, fmt.Errorf("unsupported provider: %s", provider)
	}
}

func newCustomEndpoint(providerName string, protocol string, baseUrl string, apiKeyEnv string, region string) (provider.AiEndpoint, error) {
	switch protocol {
	case "openai":
		if region != providerName {
			return nil, fmt.Errorf("region is not supported for custom openai provider; region field must match provider name")
		}
		return openaiProvider.NewEndpoint(providerName, region, baseUrl, env.RequiredStringVariable(apiKeyEnv))
	default:
		return nil, fmt.Errorf("unsupported protocol: %s, only openai is supported", protocol)
	}
}

func NewProxyServer(stateManager state.Manager, cleanup func(), config *config.Config, authManager auth.Manager, logger *zap.SugaredLogger) (*ModelProxy, error) {
	retryInterval, err := time.ParseDuration(config.RetryInterval)
	if err != nil {
		return nil, fmt.Errorf("invalid retry interval: %w", err)
	}

	pingInterval, err := time.ParseDuration(config.PingInterval)
	if err != nil {
		return nil, fmt.Errorf("invalid ping interval: %w", err)
	}

	endpointStatus, err := copy.Deep(config.Providers)
	if err != nil {
		return nil, fmt.Errorf("failed to deep copy provider status: %w", err)
	}

	imageCache := image.NewStateCacheManager(stateManager)
	imageDownloader := image.NewDownloader(imageCache)

	endpoints := []provider.AiEndpoint{}
	endpointStatus.ForEach(func(
		providerName string,
		providerData ogem.ProviderStatus,
		region string,
		_ ogem.RegionStatus,
		models []*ogem.SupportedModel,
	) bool {
		var endpoint provider.AiEndpoint
		var err error
		if providerData.BaseUrl == "" {
			endpoint, err = newEndpoint(providerName, region, config)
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
			logger.Warnw("Failed to create endpoint", "provider", providerName, "region", region, "error", err)
			return false
		}

		// Set image downloader for vision support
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

		endpoints = append(endpoints, endpoint)
		return false
	})

	// Initialize monitoring system
	var monitor *monitoring.MonitoringManager
	if config.Routing != nil && config.Routing.EnableMetrics {
		monitoringConfig := monitoring.DefaultMonitoringConfig()
		var err error
		monitor, err = monitoring.NewMonitoringManager(monitoringConfig, logger)
		if err != nil {
			logger.Warnw("Failed to initialize monitoring manager", "error", err)
		}
	}

	// Initialize intelligent router
	var router *routing.Router
	if config.Routing != nil {
		router = routing.NewRouter(config.Routing, monitor, logger)
	} else {
		// Use default routing configuration
		defaultConfig := routing.DefaultRoutingConfig()
		router = routing.NewRouter(defaultConfig, monitor, logger)
	}

	// Initialize authentication gate
	authGate := auth.NewGate(auth.GateConfig{
		APIKey:            auth.NewSecret(config.OgemApiKey),
		MasterKey:         auth.NewSecret(config.MasterApiKey),
		VirtualKeys:       authManager,
		EnableVirtualKeys: config.EnableVirtualKeys,
	})

	// Initialize admin server with fail-closed master-key guard
	var adminServer *admin.AdminServer
	if authManager != nil {
		adminServer = admin.NewAdminServer(authManager, authGate.MasterGuard())
	}

	// Initialize file manager for fine-tuning support
	fileManager, err := files.NewManager(config.FileStorageDir, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize file manager: %w", err)
	}

	return &ModelProxy{
		endpoints:       endpoints,
		endpointStatus:  endpointStatus,
		stateManager:    stateManager,
		cleanup:         cleanup,
		retryInterval:   retryInterval,
		pingInterval:    pingInterval,
		config:          config,
		logger:          logger,
		authManager:     authManager,
		authGate:        authGate,
		imageDownloader: imageDownloader,
		adminServer:     adminServer,
		router:          router,
		monitor:         monitor,
		fileManager:     fileManager,
		jobOwners:       newJobOwnerStore(),
	}, nil
}

func (s *ModelProxy) PingInterval() time.Duration {
	return s.pingInterval
}

func (s *ModelProxy) StartPingLoop(ctx context.Context) {
	if s.pingInterval <= 0 {
		return
	}

	ticker := time.NewTicker(s.pingInterval)
	defer ticker.Stop()

	// This ensures we have initial data without waiting for the first tick,
	// which occurs after a full interval.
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

func (s *ModelProxy) Shutdown() {
	s.logger.Info("Shutting down ModelProxy")
	if s.cleanup != nil {
		s.cleanup()
	}
	for _, endpoint := range s.endpoints {
		if err := endpoint.Shutdown(); err != nil {
			s.logger.Warnw("Failed to shutdown endpoint", "error", err)
		}
	}
}

// RegisterAdminRoutes registers admin UI routes if admin server is available
func (s *ModelProxy) RegisterAdminRoutes(mux *http.ServeMux) {
	if s.adminServer != nil {
		s.adminServer.RegisterRoutes(mux)
	}
}

// RegisterRoutingRoutes registers routing API routes guarded by the master key.
func (s *ModelProxy) RegisterRoutingRoutes(mux *http.ServeMux) {
	if s.router != nil {
		apiHandler := routing.NewAPIHandler(s.router, s.getAuthGate().MasterGuard(), s.logger)
		apiHandler.RegisterRoutes(mux)
	}
}
