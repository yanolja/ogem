package main

import (
	"context"
	"errors"
	"flag"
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
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/utils"
)

const (
	defaultShutdownTimeout = 30 * time.Second
	reloadTimeout          = 30 * time.Second
)

func main() {
	logger := utils.Must(zap.NewProduction())
	defer func() { _ = logger.Sync() }()
	sugar := logger.Sugar()

	configPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()
	cfg, err := config.LoadConfig(*configPath, sugar)
	if err != nil {
		sugar.Fatalw("Failed to load config", "error", err)
	}

	stateManager, memCleanup, valkeyClose, err := setupStateManager(cfg.ValkeyEndpoint)
	if err != nil {
		sugar.Fatalw("Failed to setup state manager", "error", err)
	}

	sugar.Infow("Loaded config", "config", cfg.Redacted())

	// Setup durable or in-memory virtual key manager according to config.
	authManager, err := server.NewAuthManager(cfg, stateManager, sugar)
	if err != nil {
		sugar.Fatalw("Failed to setup auth manager", "error", err)
	}
	if cfg.EnableVirtualKeys {
		sugar.Infow("Virtual keys authentication enabled")
	}

	proxy, err := server.NewProxyServer(stateManager, memCleanup, cfg, authManager, sugar)
	if err != nil {
		sugar.Fatalw("Failed to create proxy server", "error", err)
	}
	proxy.SetConfigPath(*configPath)

	handler := buildHandler(proxy, cfg)
	httpServer := setupServer(cfg.Port, handler)

	pingCtx, pingCancel := context.WithCancel(context.Background())
	var pingWG sync.WaitGroup
	if pingInterval := proxy.PingInterval(); pingInterval > 0 {
		sugar.Infow("Starting ping loop", "interval", pingInterval)
		pingWG.Add(1)
		go func() {
			defer pingWG.Done()
			proxy.StartPingLoop(pingCtx)
		}()
	} else {
		sugar.Infow("Ping loop disabled")
	}

	shutdownTimeout := parseShutdownTimeout(cfg.ShutdownTimeout)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		for sig := range sigCh {
			if sig == syscall.SIGHUP {
				sugar.Infow("Received SIGHUP, reloading configuration")
				reloadCtx, reloadCancel := context.WithTimeout(context.Background(), reloadTimeout)
				if reloadErr := proxy.Reload(reloadCtx); reloadErr != nil {
					sugar.Errorw("Configuration reload failed; keeping active configuration", "error", reloadErr)
				}
				reloadCancel()
				continue
			}

			sugar.Infow("Received shutdown signal, draining in-flight requests", "signal", sig.String(), "timeout", shutdownTimeout)
			gracefulShutdown(httpServer, shutdownTimeout, pingCancel, &pingWG, proxy.Shutdown, valkeyClose, sugar)
			return
		}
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
		sugar.Fatalw("Failed to start server", "error", serveErr)
	}

	// Wait for the graceful shutdown goroutine to finish draining and cleaning up.
	<-shutdownDone
	sugar.Infow("Server exited gracefully")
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

	// Model discovery (tenant-filtered)
	apiMux.HandleFunc("/v1/models", proxy.HandleAuthentication(proxy.HandleListModels))
	apiMux.HandleFunc("/v1/models/", proxy.HandleAuthentication(proxy.HandleGetModel))

	// Core inference & protocol-translation endpoints
	apiMux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	apiMux.HandleFunc("/v1/completions", proxy.HandleAuthentication(proxy.HandleCompletions))
	apiMux.HandleFunc("/v1/responses", proxy.HandleAuthentication(proxy.HandleResponses))
	apiMux.HandleFunc("/v1/messages", proxy.HandleAnthropicAuthentication(proxy.HandleMessages))
	apiMux.HandleFunc("/v1/messages/count_tokens", proxy.HandleAnthropicAuthentication(proxy.HandleMessagesCountTokens))
	apiMux.HandleFunc("/v1/embeddings", proxy.HandleAuthentication(proxy.HandleEmbeddings))
	apiMux.HandleFunc("/v1/rerank", proxy.HandleAuthentication(proxy.HandleRerank))
	apiMux.HandleFunc("/v1/tokens/count", proxy.HandleAuthentication(proxy.HandleCountTokens))
	apiMux.HandleFunc("/v1/images/generations", proxy.HandleAuthentication(proxy.HandleImages))
	apiMux.HandleFunc("/v1/audio/transcriptions", proxy.HandleAuthentication(proxy.HandleAudioTranscriptions))
	apiMux.HandleFunc("/v1/audio/translations", proxy.HandleAuthentication(proxy.HandleAudioTranslations))
	apiMux.HandleFunc("/v1/audio/speech", proxy.HandleAuthentication(proxy.HandleAudioSpeech))
	apiMux.HandleFunc("/v1/moderations", proxy.HandleAuthentication(proxy.HandleModerations))
	apiMux.HandleFunc("/v1/cost/estimate", proxy.HandleCostEstimate) // Unauthenticated cost estimator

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

	var apiHandler http.Handler = apiMux
	if cfg != nil && len(cfg.AllowedOrigins) > 0 {
		corsMiddleware := cors.New(cors.Options{
			AllowedOrigins: cfg.AllowedOrigins,
			AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
			AllowedHeaders: []string{"Authorization", "Content-Type", "x-api-key", "anthropic-version", "X-Request-ID"},
			Debug:          false,
		})
		apiHandler = corsMiddleware.Handler(apiMux)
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

	// Data-plane routes
	rootMux.Handle("/", apiHandler)

	return proxy.WrapHTTPHandler(rootMux)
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
