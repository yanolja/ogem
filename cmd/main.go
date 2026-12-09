package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/cors"
	"github.com/valkey-io/valkey-go"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
)

// Build-time metadata injected via ldflags (-X main.version=... -X main.commit=...).
var (
	version = "dev"
	commit  = "none"
)

const (
	defaultShutdownTimeout = 30 * time.Second
	reloadTimeout          = 30 * time.Second
	autoDiscoverTimeout    = 2 * time.Second
)

type serveOptions struct {
	ConfigPath   string
	AutoDiscover bool
	DetectLocal  bool
	Port         int
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func run(configPath string, sugar *zap.SugaredLogger) error {
	return runServe(serveOptions{ConfigPath: configPath}, sugar)
}

func loadOrDiscoverConfig(
	configPath string,
	autoDiscover, detectLocal bool,
	portOverride int,
	logger *zap.SugaredLogger,
) (*config.Config, bool, []config.DetectedProvider, error) {
	if portOverride < 0 || portOverride > 65535 {
		return nil, false, nil, fmt.Errorf("invalid port %d: must be in 0..65535", portOverride)
	}

	effectivePath := strings.TrimSpace(configPath)
	if effectivePath == "" {
		effectivePath = "config.yaml"
	}

	envAuto := strings.EqualFold(strings.TrimSpace(os.Getenv("AUTO_DISCOVER")), "true")
	envDetectLocal := strings.EqualFold(strings.TrimSpace(os.Getenv("DETECT_LOCAL")), "true")
	effectiveDetectLocal := detectLocal || envDetectLocal

	missingDefaultConfig := false
	if effectivePath == "config.yaml" && strings.TrimSpace(os.Getenv("CONFIG_SOURCE")) == "" {
		if _, statErr := os.Stat(effectivePath); errors.Is(statErr, os.ErrNotExist) {
			missingDefaultConfig = true
		}
	}

	if autoDiscover || envAuto || missingDefaultConfig {
		ctx, cancel := context.WithTimeout(context.Background(), autoDiscoverTimeout)
		defer cancel()

		cfg, detected := config.DiscoverConfig(ctx, config.AutoDiscoverOptions{
			DetectLocal: effectiveDetectLocal,
		})
		cfg.AutoDiscover = true
		cfg.DetectLocal = effectiveDetectLocal
		if portOverride > 0 {
			cfg.Port = portOverride
		}

		if logger != nil {
			names := make([]string, 0, len(detected))
			totalAccounts := 0
			for _, d := range detected {
				names = append(names, d.Name)
				totalAccounts += d.AccountCount
			}
			logger.Infow("Zero-config auto-discovery complete",
				"providers", len(detected),
				"accounts", totalAccounts,
				"detected", names,
				"detect_local", effectiveDetectLocal,
				"port", cfg.Port,
			)
		}
		return cfg, true, detected, nil
	}

	cfg, err := config.LoadConfig(effectivePath, logger)
	if err != nil {
		return nil, false, nil, err
	}
	if portOverride > 0 {
		cfg.Port = portOverride
	}
	return cfg, false, nil, nil
}

func runServe(opts serveOptions, sugar *zap.SugaredLogger) error {
	cfg, autoDiscovered, _, err := loadOrDiscoverConfig(opts.ConfigPath, opts.AutoDiscover, opts.DetectLocal, opts.Port, sugar)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	traceShutdown := initTracing(context.Background(), cfg, sugar)
	defer shutdownTracing(traceShutdown, parseShutdownTimeout(cfg.ShutdownTimeout), sugar)

	reloadPath := opts.ConfigPath
	if autoDiscovered {
		reloadPath = ""
	}
	proxy, valkeyClose, err := setupProxyRuntime(reloadPath, cfg, sugar)
	if err != nil {
		return err
	}

	handler := buildHandler(proxy, cfg)
	httpServer := setupServer(cfg.Port, handler)

	pingCtx, pingCancel := context.WithCancel(context.Background())
	var pingWG sync.WaitGroup
	startPingWorker(pingCtx, &pingWG, proxy, sugar)

	shutdownTimeout := parseShutdownTimeout(cfg.ShutdownTimeout)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		handleSignals(sigCh, httpServer, shutdownTimeout, pingCancel, &pingWG, proxy, valkeyClose, sugar)
	}()

	sugar.Infow("Starting server", "address", httpServer.Addr)
	if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		// Server failed to start; clean up background resources cleanly before exiting.
		pingCancel()
		pingWG.Wait()
		proxy.Shutdown()
		if valkeyClose != nil {
			valkeyClose()
		}
		return fmt.Errorf("failed to start server: %w", serveErr)
	}

	// Wait for the graceful shutdown goroutine to finish draining and cleaning up.
	<-shutdownDone
	sugar.Infow("Server exited gracefully")
	return nil
}

func initTracing(ctx context.Context, cfg *config.Config, logger *zap.SugaredLogger) func(context.Context) error {
	if cfg == nil || !cfg.EnableOTelTracing {
		return nil
	}
	shutdownFn, err := monitoring.InitTracerProvider(ctx, monitoring.TracingConfig{
		Enabled:     true,
		Endpoint:    cfg.OTelEndpoint,
		ServiceName: cfg.OTelServiceName,
		Insecure:    cfg.OTelInsecure,
	})
	if err != nil {
		if logger != nil {
			logger.Warnw("Failed to initialize OpenTelemetry tracing", "error", err)
		}
		return nil
	}
	if logger != nil {
		logger.Infow("OpenTelemetry tracing enabled", "service", cfg.OTelServiceName)
	}
	return shutdownFn
}

func shutdownTracing(traceShutdown func(context.Context) error, timeout time.Duration, logger *zap.SugaredLogger) {
	if traceShutdown == nil {
		return
	}
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := traceShutdown(ctx); err != nil && logger != nil {
		logger.Warnw("Failed to shutdown OpenTelemetry tracer provider", "error", err)
	}
}

func setupProxyRuntime(configPath string, cfg *config.Config, sugar *zap.SugaredLogger) (*server.ModelProxy, func(), error) {
	stateManager, memCleanup, valkeyClose, err := setupStateManager(cfg.ValkeyEndpoint)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to setup state manager: %w", err)
	}

	if sugar != nil {
		sugar.Infow("Loaded config", "config", cfg.Redacted())
	}

	// Setup durable or in-memory virtual key manager according to config.
	authManager, err := server.NewAuthManager(cfg, stateManager, sugar)
	if err != nil {
		if memCleanup != nil {
			memCleanup()
		}
		if valkeyClose != nil {
			valkeyClose()
		}
		return nil, nil, fmt.Errorf("failed to setup auth manager: %w", err)
	}
	if cfg.EnableVirtualKeys && sugar != nil {
		sugar.Infow("Virtual keys authentication enabled")
	}

	proxy, err := server.NewProxyServer(stateManager, memCleanup, cfg, authManager, sugar)
	if err != nil {
		if memCleanup != nil {
			memCleanup()
		}
		if valkeyClose != nil {
			valkeyClose()
		}
		return nil, nil, fmt.Errorf("failed to create proxy server: %w", err)
	}
	proxy.SetConfigPath(configPath)
	if adminServer := proxy.AdminServer(); adminServer != nil {
		adminServer.SetProviderCatalog(proxy)
		adminServer.SetAccountStatusProvider(proxy)
	}
	return proxy, valkeyClose, nil
}

func startPingWorker(ctx context.Context, wg *sync.WaitGroup, proxy *server.ModelProxy, sugar *zap.SugaredLogger) {
	if proxy == nil {
		return
	}
	if pingInterval := proxy.PingInterval(); pingInterval > 0 {
		if sugar != nil {
			sugar.Infow("Starting ping loop", "interval", pingInterval)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			proxy.StartPingLoop(ctx)
		}()
	} else if sugar != nil {
		sugar.Infow("Ping loop disabled")
	}
}

func handleSignals(
	sigCh <-chan os.Signal,
	httpServer *http.Server,
	shutdownTimeout time.Duration,
	pingCancel context.CancelFunc,
	pingWG *sync.WaitGroup,
	proxy *server.ModelProxy,
	valkeyClose func(),
	sugar *zap.SugaredLogger,
) {
	for sig := range sigCh {
		if sig == syscall.SIGHUP {
			if sugar != nil {
				sugar.Infow("Received SIGHUP, reloading configuration")
			}
			reloadCtx, reloadCancel := context.WithTimeout(context.Background(), reloadTimeout)
			if proxy != nil {
				if reloadErr := proxy.Reload(reloadCtx); reloadErr != nil && sugar != nil {
					sugar.Errorw("Configuration reload failed; keeping active configuration", "error", reloadErr)
				}
			}
			reloadCancel()
			continue
		}

		if sugar != nil {
			sugar.Infow("Received shutdown signal, draining in-flight requests", "signal", sig.String(), "timeout", shutdownTimeout)
		}
		var proxyShutdown func()
		if proxy != nil {
			proxyShutdown = proxy.Shutdown
		}
		gracefulShutdown(httpServer, shutdownTimeout, pingCancel, pingWG, proxyShutdown, valkeyClose, sugar)
		return
	}
}

func parseShutdownTimeout(raw string) time.Duration {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		if d, err := time.ParseDuration(trimmed); err == nil && d > 0 {
			return d
		}
	}
	return defaultShutdownTimeout
}

// gracefulShutdown drains in-flight HTTP requests and SSE streams FIRST, then cancels
// the ping loop, shuts down proxy subsystems/endpoints, and closes the Valkey client last.
func gracefulShutdown(
	httpServer *http.Server,
	timeout time.Duration,
	pingCancel context.CancelFunc,
	pingWG *sync.WaitGroup,
	proxyShutdown func(),
	valkeyClose func(),
	logger *zap.SugaredLogger,
) {
	if httpServer != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), timeout)
		if err := httpServer.Shutdown(shutdownCtx); err != nil && logger != nil {
			logger.Errorw("HTTP server forced to shutdown before full drain", "error", err)
		}
		shutdownCancel()
	}

	if pingCancel != nil {
		pingCancel()
	}
	if pingWG != nil {
		pingWG.Wait()
	}
	if proxyShutdown != nil {
		proxyShutdown()
	}
	if valkeyClose != nil {
		valkeyClose()
	}
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
}

// buildHandler cleanly separates data-plane routes (explicitly configured CORS only),
// control-plane routes (/admin/*, /v1/keys*, /v1/routing/* — master-key guarded, never CORS),
// and operational probes (/healthz, /readyz, /health, /metrics).
func buildHandler(proxy *server.ModelProxy, cfg *config.Config) http.Handler {
	apiMux := http.NewServeMux()

	// Model & provider discovery and caller key self-inspection (tenant-filtered)
	apiMux.HandleFunc("/v1/models", proxy.HandleAuthentication(proxy.HandleListModels))
	apiMux.HandleFunc("/v1/models/", proxy.HandleAuthentication(proxy.HandleGetModel))
	apiMux.HandleFunc("/v1/providers", proxy.HandleAuthentication(proxy.HandleListProviders))
	apiMux.HandleFunc("/v1/auth/key", proxy.HandleAuthentication(proxy.HandleAuthKeyInfo))
	apiMux.HandleFunc("/v1/credits", proxy.HandleAuthentication(proxy.HandleGetCredits))
	apiMux.HandleFunc("/v1/generation", proxy.HandleAuthentication(proxy.HandleGetGeneration))

	// Core inference & protocol-translation endpoints
	apiMux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	apiMux.HandleFunc("/v1/completions", proxy.HandleAuthentication(proxy.HandleCompletions))
	apiMux.HandleFunc("/v1/responses", proxy.HandleAuthentication(proxy.HandleResponses))
	apiMux.HandleFunc("/v1/responses/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleGetResponse)(w, r)
		case http.MethodDelete:
			proxy.HandleAuthentication(proxy.HandleDeleteResponse)(w, r)
		default:
			writeMethodNotAllowed(w)
		}
	})
	apiMux.HandleFunc("/v1/messages", proxy.HandleAnthropicAuthentication(proxy.HandleMessages))
	apiMux.HandleFunc("/v1/messages/count_tokens", proxy.HandleAnthropicAuthentication(proxy.HandleMessagesCountTokens))
	apiMux.HandleFunc("/v1/embeddings", proxy.HandleAuthentication(proxy.HandleEmbeddings))
	apiMux.HandleFunc("/v1/rerank", proxy.HandleAuthentication(proxy.HandleRerank))
	apiMux.HandleFunc("/v1/tokens/count", proxy.HandleAuthentication(proxy.HandleCountTokens))
	apiMux.HandleFunc("/v1/images/generations", proxy.HandleAuthentication(proxy.HandleImages))
	apiMux.HandleFunc("/v1/images/edits", proxy.HandleAuthentication(proxy.HandleImageEdits))
	apiMux.HandleFunc("/v1/audio/transcriptions", proxy.HandleAuthentication(proxy.HandleAudioTranscriptions))
	apiMux.HandleFunc("/v1/audio/translations", proxy.HandleAuthentication(proxy.HandleAudioTranslations))
	apiMux.HandleFunc("/v1/audio/speech", proxy.HandleAuthentication(proxy.HandleAudioSpeech))
	apiMux.HandleFunc("/v1/moderations", proxy.HandleAuthentication(proxy.HandleModerations))
	apiMux.Handle("/v1/cost/estimate", proxy.RateLimitMiddleware(http.HandlerFunc(proxy.HandleCostEstimate))) // Unauthenticated rate-limited cost estimator

	// Native Google Gemini v1beta inbound endpoints (x-goog-api-key, ?key=, or Bearer auth)
	apiMux.HandleFunc("/v1beta/models", proxy.HandleGeminiAuthentication(proxy.HandleGeminiListModels))
	apiMux.HandleFunc("/v1beta/models/", proxy.HandleGeminiAuthentication(proxy.HandleGeminiModelAction))

	// MCP Tool Gateway & WebSocket Realtime API proxy
	apiMux.HandleFunc("/v1/mcp", proxy.HandleAuthentication(proxy.HandleMCP))
	apiMux.HandleFunc("/v1/mcp/tools", proxy.HandleAuthentication(proxy.HandleMCPListTools))
	apiMux.HandleFunc("/v1/realtime", proxy.HandleAuthentication(proxy.HandleRealtime))

	// Files API endpoints (tenant-scoped)
	apiMux.HandleFunc("/v1/files", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAuthentication(proxy.HandleFilesUpload)(w, r)
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFilesList)(w, r)
		default:
			writeMethodNotAllowed(w)
		}
	})
	apiMux.HandleFunc("/v1/files/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/content") {
			if r.Method == http.MethodGet {
				proxy.HandleAuthentication(proxy.HandleFilesContent)(w, r)
			} else {
				writeMethodNotAllowed(w)
			}
			return
		}
		switch r.Method {
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFilesRetrieve)(w, r)
		case http.MethodDelete:
			proxy.HandleAuthentication(proxy.HandleFilesDelete)(w, r)
		default:
			writeMethodNotAllowed(w)
		}
	})

	// Fine-tuning API endpoints (tenant-scoped)
	apiMux.HandleFunc("/v1/fine_tuning/jobs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAuthentication(proxy.HandleFineTuningJobCreate)(w, r)
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFineTuningJobList)(w, r)
		default:
			writeMethodNotAllowed(w)
		}
	})
	apiMux.HandleFunc("/v1/fine_tuning/jobs/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			if r.Method == http.MethodPost {
				proxy.HandleAuthentication(proxy.HandleFineTuningJobCancel)(w, r)
			} else {
				writeMethodNotAllowed(w)
			}
			return
		}
		if r.Method == http.MethodGet {
			proxy.HandleAuthentication(proxy.HandleFineTuningJobGet)(w, r)
		} else {
			writeMethodNotAllowed(w)
		}
	})

	// Batch API endpoints (tenant-scoped)
	apiMux.HandleFunc("/v1/batches", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAuthentication(proxy.HandleBatchesCreate)(w, r)
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleBatchesList)(w, r)
		default:
			writeMethodNotAllowed(w)
		}
	})
	apiMux.HandleFunc("/v1/batches/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			if r.Method == http.MethodPost {
				proxy.HandleAuthentication(proxy.HandleBatchesCancel)(w, r)
			} else {
				writeMethodNotAllowed(w)
			}
			return
		}
		if r.Method == http.MethodGet {
			proxy.HandleAuthentication(proxy.HandleBatchesGet)(w, r)
		} else {
			writeMethodNotAllowed(w)
		}
	})

	apiHandler := rewriteOpenRouterAPIPrefix(apiMux)
	if cfg != nil && len(cfg.AllowedOrigins) > 0 {
		corsMiddleware := cors.New(cors.Options{
			AllowedOrigins: cfg.AllowedOrigins,
			AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
			AllowedHeaders: []string{"Authorization", "Content-Type", "x-api-key", "x-goog-api-key", "anthropic-version", "X-Request-ID", "traceparent", "HTTP-Referer", "X-Title"},
			Debug:          false,
		})
		apiHandler = corsMiddleware.Handler(apiHandler)
	}

	// Control-plane mux: master-key guarded, no CORS headers exposed to cross-origin browsers.
	controlMux := http.NewServeMux()
	if cfg != nil && cfg.EnableVirtualKeys {
		controlMux.HandleFunc("/v1/keys", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost:
				proxy.HandleCreateKey(w, r)
			case http.MethodGet:
				proxy.HandleListKeys(w, r)
			default:
				writeMethodNotAllowed(w)
			}
		})
		controlMux.HandleFunc("/v1/keys/", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				proxy.HandleGetKey(w, r)
			case http.MethodDelete:
				proxy.HandleDeleteKey(w, r)
			default:
				writeMethodNotAllowed(w)
			}
		})
	}
	proxy.RegisterAdminRoutes(controlMux)
	proxy.RegisterRoutingRoutes(controlMux)
	if cfg != nil && cfg.EnableTenancyAPI {
		proxy.RegisterTenancyRoutes(controlMux)
	}
	if cfg != nil && cfg.EnableCacheAPI {
		proxy.RegisterCacheRoutes(controlMux)
	}

	rootMux := http.NewServeMux()
	// Operational probes & Prometheus metrics (standard K8s/Prometheus scrape paths)
	rootMux.HandleFunc("/healthz", proxy.HandleHealthz)
	rootMux.HandleFunc("/readyz", proxy.HandleReadyz)
	rootMux.HandleFunc("/health", proxy.HandleHealth)
	rootMux.HandleFunc("/metrics", proxy.HandleMetrics)

	// Control-plane routes
	rootMux.Handle("/admin", controlMux)
	rootMux.Handle("/admin/", controlMux)
	rootMux.Handle("/v1/keys", controlMux)
	rootMux.Handle("/v1/keys/", controlMux)
	rootMux.Handle("/v1/routing/", controlMux)
	if cfg != nil && cfg.EnableTenancyAPI {
		rootMux.Handle("/tenants", controlMux)
		rootMux.Handle("/tenants/", controlMux)
	}
	if cfg != nil && cfg.EnableCacheAPI {
		rootMux.Handle("/cache/", controlMux)
	}

	// Data-plane routes
	rootMux.Handle("/", apiHandler)

	wrapped := proxy.WrapHTTPHandler(rootMux)
	if cfg != nil && cfg.EnableOTelTracing {
		wrapped = monitoring.TracingMiddleware(cfg.OTelServiceName)(wrapped)
	}
	return wrapped
}

// rewriteOpenRouterAPIPrefix transparently maps OpenRouter drop-in /api/v1/*
// data-plane requests onto the canonical /v1/* handlers without route duplication
// and without exposing control-plane routes (/admin/*, /v1/keys*, /v1/routing/*).
func rewriteOpenRouterAPIPrefix(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			cloned := r.Clone(r.Context())
			urlCopy := *r.URL
			urlCopy.Path = strings.TrimPrefix(r.URL.Path, "/api")
			if urlCopy.RawPath != "" && strings.HasPrefix(urlCopy.RawPath, "/api/v1/") {
				urlCopy.RawPath = strings.TrimPrefix(urlCopy.RawPath, "/api")
			}
			cloned.URL = &urlCopy
			next.ServeHTTP(w, cloned)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func setupStateManager(valkeyEndpoint string) (state.Manager, func(), func(), error) {
	if valkeyEndpoint == "" {
		// Maximum memory usage of 2GB.
		memoryManager, cleanup := state.NewMemoryManager(2 * 1024 * 1024 * 1024)
		return memoryManager, cleanup, nil, nil
	}

	valkeyClient, err := valkey.NewClient(valkey.ClientOption{
		InitAddress: []string{valkeyEndpoint},
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create Valkey client: %w", err)
	}
	return state.NewValkeyManager(valkeyClient), nil, valkeyClient.Close, nil
}

func setupServer(port int, handler http.Handler) *http.Server {
	address := fmt.Sprintf(":%d", port)
	return &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}
