package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rs/cors"
	"github.com/valkey-io/valkey-go"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/utils"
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

	stateManager, cleanup, err := setupStateManager(cfg.ValkeyEndpoint)
	if err != nil {
		sugar.Fatalw("Failed to setup state manager", "error", err)
	}

	sugar.Infow("Loaded config", "config", cfg.Redacted())

	// Setup auth manager
	var authManager auth.Manager
	if cfg.EnableVirtualKeys {
		authManager = auth.NewMemoryManager()
		sugar.Infow("Virtual keys authentication enabled")
	}

	proxy, err := server.NewProxyServer(stateManager, cleanup, cfg, authManager, sugar)
	if err != nil {
		sugar.Fatalw("Failed to create proxy server", "error", err)
	}

	handler := buildHandler(proxy, cfg)
	httpServer := setupServer(cfg.Port, handler)

	shutdownSignal := make(chan os.Signal, 1)
	signal.Notify(shutdownSignal, os.Interrupt, syscall.SIGTERM)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if pingInterval := proxy.PingInterval(); pingInterval > 0 {
		sugar.Infow("Starting ping loop", "interval", pingInterval)
		go proxy.StartPingLoop(ctx)
	} else {
		sugar.Infow("Ping loop disabled")
	}

	go func() {
		<-shutdownSignal
		sugar.Infow("Shutting down server...")

		proxy.Shutdown()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := httpServer.Shutdown(ctx); err != nil {
			sugar.Fatalw("Server forced to shutdown", "error", err)
		}
	}()

	sugar.Infow("Starting server", "address", httpServer.Addr)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		sugar.Fatalw("Failed to start server", "error", err)
	}

	sugar.Infow("Server exited gracefully")
}

// buildHandler cleanly separates data-plane routes (explicitly configured CORS only)
// from control-plane routes (/admin/*, /v1/keys*, /v1/routing/* — never wrapped with CORS).
func buildHandler(proxy *server.ModelProxy, cfg *config.Config) http.Handler {
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	apiMux.HandleFunc("/v1/embeddings", proxy.HandleAuthentication(proxy.HandleEmbeddings))
	apiMux.HandleFunc("/v1/images/generations", proxy.HandleAuthentication(proxy.HandleImages))
	apiMux.HandleFunc("/v1/audio/transcriptions", proxy.HandleAuthentication(proxy.HandleAudioTranscriptions))
	apiMux.HandleFunc("/v1/audio/translations", proxy.HandleAuthentication(proxy.HandleAudioTranslations))
	apiMux.HandleFunc("/v1/audio/speech", proxy.HandleAuthentication(proxy.HandleAudioSpeech))
	apiMux.HandleFunc("/v1/moderations", proxy.HandleAuthentication(proxy.HandleModerations))
	apiMux.HandleFunc("/v1/cost/estimate", proxy.HandleCostEstimate) // No authentication required for cost estimation

	// Files API endpoints for fine-tuning support
	apiMux.HandleFunc("/v1/files", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAuthentication(proxy.HandleFilesUpload)(w, r)
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFilesList)(w, r)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
	apiMux.HandleFunc("/v1/files/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/content") {
			if r.Method == http.MethodGet {
				proxy.HandleAuthentication(proxy.HandleFilesContent)(w, r)
			} else {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}
		switch r.Method {
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFilesRetrieve)(w, r)
		case http.MethodDelete:
			proxy.HandleAuthentication(proxy.HandleFilesDelete)(w, r)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Fine-tuning API endpoints
	apiMux.HandleFunc("/v1/fine_tuning/jobs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAuthentication(proxy.HandleFineTuningJobCreate)(w, r)
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFineTuningJobList)(w, r)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
	apiMux.HandleFunc("/v1/fine_tuning/jobs/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			if r.Method == http.MethodPost {
				proxy.HandleAuthentication(proxy.HandleFineTuningJobCancel)(w, r)
			} else {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}
		switch r.Method {
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFineTuningJobGet)(w, r)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	var apiHandler http.Handler = apiMux
	if cfg != nil && len(cfg.AllowedOrigins) > 0 {
		corsMiddleware := cors.New(cors.Options{
			AllowedOrigins: cfg.AllowedOrigins,
			AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
			AllowedHeaders: []string{"Authorization", "Content-Type"},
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
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			}
		})
		controlMux.HandleFunc("/v1/keys/", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				proxy.HandleGetKey(w, r)
			case http.MethodDelete:
				proxy.HandleDeleteKey(w, r)
			default:
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			}
		})
		proxy.RegisterAdminRoutes(controlMux)
	}
	proxy.RegisterRoutingRoutes(controlMux)

	rootMux := http.NewServeMux()
	rootMux.Handle("/admin", controlMux)
	rootMux.Handle("/admin/", controlMux)
	rootMux.Handle("/v1/keys", controlMux)
	rootMux.Handle("/v1/keys/", controlMux)
	rootMux.Handle("/v1/routing/", controlMux)
	rootMux.Handle("/", apiHandler)

	return rootMux
}

func setupStateManager(valkeyEndpoint string) (state.Manager, func(), error) {
	if valkeyEndpoint == "" {
		// Maximum memory usage of 2GB.
		memoryManager, cleanup := state.NewMemoryManager(2 * 1024 * 1024 * 1024)
		return memoryManager, cleanup, nil
	}

	valkeyClient, err := valkey.NewClient(valkey.ClientOption{
		InitAddress: []string{valkeyEndpoint},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Valkey client: %w", err)
	}
	return state.NewValkeyManager(valkeyClient), nil, nil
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
