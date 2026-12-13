// Package app runs the Ogem HTTP gateway: config loading, proxy runtime,
// signals, graceful shutdown. The ogem binary and distributions that embed
// Ogem with their own integrations (see package extension) share it.
package app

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

	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/extension"
	"github.com/yanolja/ogem/gateway"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/secrets"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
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
	Watch        bool
	Port         int
}

// ServeOptions selects the config and overrides for Serve.
type ServeOptions = serveOptions

// Serve loads the config, starts the gateway and blocks until it shuts down.
func Serve(opts ServeOptions, sugar *zap.SugaredLogger) error {
	return runServe(opts, sugar)
}

// LoadOrDiscoverConfig loads configPath, or discovers a zero-config setup when it is absent.
func LoadOrDiscoverConfig(configPath string, autoDiscover, detectLocal bool, portOverride int, logger *zap.SugaredLogger) (*config.Config, bool, []config.DetectedProvider, error) {
	return loadOrDiscoverConfig(configPath, autoDiscover, detectLocal, portOverride, logger)
}

// BuildHandler is the gateway's HTTP handler with the registered extension hooks applied.
func BuildHandler(proxy *server.ModelProxy, cfg *config.Config) http.Handler {
	return buildHandler(proxy, cfg)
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

	var configWatcher *config.ConfigWatcher
	if (opts.Watch || cfg.WatchConfig) && reloadPath != "" &&
		!strings.HasPrefix(reloadPath, "http://") && !strings.HasPrefix(reloadPath, "https://") {
		var debounce time.Duration
		if rawDeb := strings.TrimSpace(cfg.WatchDebounce); rawDeb != "" {
			if parsed, parseErr := time.ParseDuration(rawDeb); parseErr == nil && parsed > 0 {
				debounce = parsed
			}
		}
		w, wErr := config.NewConfigWatcher(config.WatcherConfig{
			ConfigPath: reloadPath,
			Debounce:   debounce,
			Logger:     sugar,
			OnReload: func(ctx context.Context) error {
				rCtx, cancel := context.WithTimeout(ctx, reloadTimeout)
				defer cancel()
				return proxy.Reload(rCtx)
			},
		})
		if wErr != nil {
			pingCancel()
			pingWG.Wait()
			proxy.Shutdown()
			if valkeyClose != nil {
				valkeyClose()
			}
			return fmt.Errorf("failed to initialize config watcher: %w", wErr)
		}
		if startErr := w.Start(pingCtx); startErr != nil {
			pingCancel()
			pingWG.Wait()
			proxy.Shutdown()
			if valkeyClose != nil {
				valkeyClose()
			}
			return fmt.Errorf("failed to start config watcher: %w", startErr)
		}
		configWatcher = w
		defer func() {
			if stopErr := configWatcher.Stop(); stopErr != nil && sugar != nil {
				sugar.Warnw("Failed to stop config watcher", "error", stopErr)
			}
		}()
		if sugar != nil {
			sugar.Infow("Config file watcher enabled", "path", reloadPath)
		}
	}

	shutdownTimeout := parseShutdownTimeout(cfg.ShutdownTimeout)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	stopBackground := func() {
		if configWatcher != nil {
			if stopErr := configWatcher.Stop(); stopErr != nil && sugar != nil {
				sugar.Warnw("Failed to stop config watcher", "error", stopErr)
			}
		}
		pingCancel()
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		handleSignals(sigCh, httpServer, shutdownTimeout, stopBackground, &pingWG, proxy, valkeyClose, sugar)
	}()

	sugar.Infow("Starting server", "address", httpServer.Addr)
	if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		// Server failed to start; clean up background resources cleanly before exiting.
		stopBackground()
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
	var secProvider secrets.Provider
	if cfg != nil && cfg.SecretManager != nil && strings.TrimSpace(cfg.SecretManager.Provider) != "" {
		prov, secErr := secrets.NewProvider(context.Background(), *cfg.SecretManager)
		if secErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize secret manager: %w", secErr)
		}
		if resErr := config.ResolveConfigSecrets(context.Background(), cfg, prov); resErr != nil {
			_ = prov.Close()
			return nil, nil, fmt.Errorf("failed to resolve config secrets: %w", resErr)
		}
		secProvider = prov
		if sugar != nil {
			sugar.Infow("External secret manager initialized", "provider", prov.Name(), "read_only", cfg.SecretManager.ReadOnly, "store_virtual_keys", cfg.SecretManager.StoreVirtualKeys)
		}
	}

	stateManager, memCleanup, valkeyClose, err := setupStateManager(cfg.ValkeyEndpoint)
	if err != nil {
		if secProvider != nil {
			_ = secProvider.Close()
		}
		return nil, nil, fmt.Errorf("failed to setup state manager: %w", err)
	}

	if sugar != nil {
		sugar.Infow("Loaded config", "config", cfg.Redacted())
	}

	// Setup durable or in-memory virtual key manager according to config.
	// When a SQL database is configured (without explicit FileKeyStore), let NewProxyServer
	// attach auth.NewSQLKeyManager on its shared *store.Store.
	useSQLKeyMgr := cfg.EnableVirtualKeys &&
		cfg.Database != nil &&
		(strings.TrimSpace(cfg.Database.Driver) != "" || strings.TrimSpace(cfg.Database.DSN) != "") &&
		strings.TrimSpace(cfg.KeyStorePath) == ""

	var authManager auth.Manager
	if !useSQLKeyMgr {
		authManager, err = server.NewAuthManager(cfg, stateManager, sugar)
		if err != nil {
			if secProvider != nil {
				_ = secProvider.Close()
			}
			if memCleanup != nil {
				memCleanup()
			}
			if valkeyClose != nil {
				valkeyClose()
			}
			return nil, nil, fmt.Errorf("failed to setup auth manager: %w", err)
		}
	}
	if cfg.EnableVirtualKeys && sugar != nil {
		sugar.Infow("Virtual keys authentication enabled")
	}

	proxy, err := server.NewProxyServerWithSecrets(stateManager, memCleanup, cfg, authManager, secProvider, sugar)
	if err != nil {
		if secProvider != nil {
			_ = secProvider.Close()
		}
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

// buildHandler delegates canonical data-plane, control-plane, CORS, OpenRouter
// /api/v1/* aliasing, operational probes, and middleware wiring to gateway.BuildHTTPHandler.
func buildHandler(proxy *server.ModelProxy, cfg *config.Config) http.Handler {
	h := gateway.BuildHTTPHandler(proxy, cfg)
	if wrap := extension.Current().Handler; wrap != nil {
		h = wrap(h, cfg)
	}
	return h
}

func setupStateManager(valkeyEndpoint string) (state.Manager, func(), func(), error) {
	return gateway.SetupStateManager(valkeyEndpoint)
}

func setupServer(port int, handler http.Handler) *http.Server {
	return gateway.NewHTTPServer(fmt.Sprintf(":%d", port), handler)
}
