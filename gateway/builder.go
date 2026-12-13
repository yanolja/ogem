package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/secrets"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
	deepcopy "github.com/yanolja/ogem/utils/copy"
)

const (
	defaultShutdownTimeout = 30 * time.Second
	autoDiscoverTimeout    = 2 * time.Second
)

type endpointRegistration struct {
	endpoint provider.AiEndpoint
	models   []string
}

// Builder constructs an embeddable ogem [Service] using immutable-style fluent
// configuration methods. Each With* method returns a new Builder copy without
// mutating the receiver, and all inputs are validated fail-closed in [Builder.Build].
type Builder struct {
	cfg             *config.Config
	configPath      string
	autoDiscover    bool
	detectLocal     bool
	listenAddr      string
	port            int
	portSet         bool
	logger          *zap.SugaredLogger
	stateManager    state.Manager
	endpoints       []endpointRegistration
	middlewares     []func(http.Handler) http.Handler
	disablePingLoop bool
	disableTracing  bool
}

// NewBuilder returns a new Builder with fail-closed defaults.
func NewBuilder() *Builder {
	return &Builder{}
}

func (b *Builder) clone() *Builder {
	if b == nil {
		return &Builder{}
	}
	cp := *b
	if len(b.endpoints) > 0 {
		cp.endpoints = append([]endpointRegistration(nil), b.endpoints...)
	}
	if len(b.middlewares) > 0 {
		cp.middlewares = append([]func(http.Handler) http.Handler(nil), b.middlewares...)
	}
	return &cp
}

// WithConfig supplies an in-memory *config.Config directly, bypassing file
// loading and auto-discovery. Build clones cfg so the caller's struct is never
// mutated.
func (b *Builder) WithConfig(cfg *config.Config) *Builder {
	cp := b.clone()
	cp.cfg = cfg
	return cp
}

// WithConfigPath sets the YAML config file path or remote CONFIG_SOURCE URL to
// load when WithConfig is not provided.
func (b *Builder) WithConfigPath(path string) *Builder {
	cp := b.clone()
	cp.configPath = path
	return cp
}

// WithAutoDiscover enables or disables zero-config environment auto-discovery
// via config.DiscoverConfig when WithConfig is not provided.
func (b *Builder) WithAutoDiscover(enabled bool) *Builder {
	cp := b.clone()
	cp.autoDiscover = enabled
	return cp
}

// WithDetectLocal enables or disables probing local inference servers (Ollama,
// LM Studio, vLLM, SGLang) during auto-discovery.
func (b *Builder) WithDetectLocal(enabled bool) *Builder {
	cp := b.clone()
	cp.detectLocal = enabled
	return cp
}

// WithListenAddr sets the explicit TCP listen address used by [Service.Start]
// and [Service.Run] (for example "127.0.0.1:0" or ":8080").
func (b *Builder) WithListenAddr(addr string) *Builder {
	cp := b.clone()
	cp.listenAddr = addr
	return cp
}

// WithPort overrides the resolved Config.Port when port > 0. Port values outside
// 0..65535 fail validation in [Builder.Build].
func (b *Builder) WithPort(port int) *Builder {
	cp := b.clone()
	cp.port = port
	cp.portSet = true
	return cp
}

// WithLogger sets the structured logger used by the gateway and proxy runtime.
// When omitted or nil, a no-op logger is used.
func (b *Builder) WithLogger(logger *zap.SugaredLogger) *Builder {
	cp := b.clone()
	cp.logger = logger
	return cp
}

// WithStateManager injects a caller-managed state.Manager instead of creating
// one via SetupStateManager.
func (b *Builder) WithStateManager(sm state.Manager) *Builder {
	cp := b.clone()
	cp.stateManager = sm
	return cp
}

// WithEndpoint registers a custom in-process provider.AiEndpoint (and optional
// supported model IDs) on the constructed Service. Nil endpoints or blank
// provider/region names fail validation in [Builder.Build].
func (b *Builder) WithEndpoint(ep provider.AiEndpoint, models ...string) *Builder {
	cp := b.clone()
	cp.endpoints = append(cp.endpoints, endpointRegistration{
		endpoint: ep,
		models:   append([]string(nil), models...),
	})
	return cp
}

// WithMiddleware appends an HTTP middleware to the gateway handler chain.
// Middlewares wrap outside ogem's standard middleware stack in registration
// order (first registered is outermost). Nil middlewares are ignored.
func (b *Builder) WithMiddleware(mw func(http.Handler) http.Handler) *Builder {
	cp := b.clone()
	if mw != nil {
		cp.middlewares = append(cp.middlewares, mw)
	}
	return cp
}

// WithDisablePingLoop suppresses starting the background endpoint ping loop
// when [Service.Start] or [Service.Run] is called.
func (b *Builder) WithDisablePingLoop(disabled bool) *Builder {
	cp := b.clone()
	cp.disablePingLoop = disabled
	return cp
}

// WithDisableTracing suppresses OpenTelemetry tracer provider initialization
// and HTTP tracing middleware even if Config.EnableOTelTracing is true.
func (b *Builder) WithDisableTracing(disabled bool) *Builder {
	cp := b.clone()
	cp.disableTracing = disabled
	return cp
}

// Build validates all builder options, resolves configuration, initializes the
// state manager, auth manager, proxy server, custom endpoints, optional OTel
// tracer, and HTTP handler stack, and returns a [Service] ready for immediate
// zero-socket use or networked startup via [Service.Start] / [Service.Run].
func (b *Builder) Build(ctx context.Context) (*Service, error) {
	if b == nil {
		b = NewBuilder()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if b.portSet && (b.port < 0 || b.port > 65535) {
		return nil, fmt.Errorf("gateway: invalid port %d: must be in 0..65535", b.port)
	}
	for i, reg := range b.endpoints {
		if reg.endpoint == nil {
			return nil, fmt.Errorf("gateway: endpoint at index %d must not be nil", i)
		}
		if strings.TrimSpace(reg.endpoint.Provider()) == "" {
			return nil, fmt.Errorf("gateway: endpoint at index %d provider must not be empty", i)
		}
		if strings.TrimSpace(reg.endpoint.Region()) == "" {
			return nil, fmt.Errorf("gateway: endpoint at index %d region must not be empty", i)
		}
	}

	logger := b.logger
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	cfg, reloadPath, err := b.resolveConfig(ctx, logger)
	if err != nil {
		return nil, err
	}
	if cfg.Port < 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("gateway: invalid config port %d: must be in 0..65535", cfg.Port)
	}

	var secProvider secrets.Provider
	if cfg.SecretManager != nil && strings.TrimSpace(cfg.SecretManager.Provider) != "" {
		prov, secErr := secrets.NewProvider(ctx, *cfg.SecretManager)
		if secErr != nil {
			return nil, fmt.Errorf("gateway: failed to initialize secret manager: %w", secErr)
		}
		if resErr := config.ResolveConfigSecrets(ctx, cfg, prov); resErr != nil {
			_ = prov.Close()
			return nil, fmt.Errorf("gateway: failed to resolve config secrets: %w", resErr)
		}
		secProvider = prov
	}

	var (
		sm          state.Manager
		memCleanup  func()
		valkeyClose func()
	)
	if b.stateManager != nil {
		sm = b.stateManager
	} else {
		sm, memCleanup, valkeyClose, err = SetupStateManager(cfg.ValkeyEndpoint)
		if err != nil {
			if secProvider != nil {
				_ = secProvider.Close()
			}
			return nil, fmt.Errorf("gateway: failed to setup state manager: %w", err)
		}
	}

	cleanupState := func() {
		if secProvider != nil {
			_ = secProvider.Close()
		}
		if memCleanup != nil {
			memCleanup()
		}
		if valkeyClose != nil {
			valkeyClose()
		}
	}

	logger.Infow("Loaded config", "config", cfg.Redacted())

	useSQLKeyMgr := cfg.EnableVirtualKeys &&
		cfg.Database != nil &&
		(strings.TrimSpace(cfg.Database.Driver) != "" || strings.TrimSpace(cfg.Database.DSN) != "") &&
		strings.TrimSpace(cfg.KeyStorePath) == ""

	var authManager auth.Manager
	if !useSQLKeyMgr {
		authManager, err = server.NewAuthManager(cfg, sm, logger)
		if err != nil {
			cleanupState()
			return nil, fmt.Errorf("gateway: failed to setup auth manager: %w", err)
		}
	}
	if cfg.EnableVirtualKeys {
		logger.Infow("Virtual keys authentication enabled")
	}

	proxy, err := server.NewProxyServerWithSecrets(sm, memCleanup, cfg, authManager, secProvider, logger)
	if err != nil {
		cleanupState()
		return nil, fmt.Errorf("gateway: failed to create proxy server: %w", err)
	}

	cleanupRuntime := func() {
		proxy.Shutdown()
		if valkeyClose != nil {
			valkeyClose()
		}
	}

	proxy.SetConfigPath(reloadPath)
	if adminServer := proxy.AdminServer(); adminServer != nil {
		adminServer.SetProviderCatalog(proxy)
		adminServer.SetAccountStatusProvider(proxy)
	}

	for _, reg := range b.endpoints {
		if err := proxy.RegisterEndpoint(reg.endpoint, reg.models...); err != nil {
			cleanupRuntime()
			return nil, fmt.Errorf("gateway: failed to register endpoint %s/%s: %w", reg.endpoint.Provider(), reg.endpoint.Region(), err)
		}
	}

	var traceShutdown func(context.Context) error
	if !b.disableTracing && cfg.EnableOTelTracing {
		shutdownFn, traceErr := monitoring.InitTracerProvider(ctx, monitoring.TracingConfig{
			Enabled:     true,
			Endpoint:    cfg.OTelEndpoint,
			ServiceName: cfg.OTelServiceName,
			Insecure:    cfg.OTelInsecure,
		})
		if traceErr != nil {
			logger.Warnw("Failed to initialize OpenTelemetry tracing", "error", traceErr)
		} else {
			logger.Infow("OpenTelemetry tracing enabled", "service", cfg.OTelServiceName)
			traceShutdown = shutdownFn
		}
	}

	handlerCfg := cfg
	if b.disableTracing && cfg.EnableOTelTracing {
		cfgCopy := *cfg
		cfgCopy.EnableOTelTracing = false
		handlerCfg = &cfgCopy
	}

	handler := BuildHTTPHandler(proxy, handlerCfg, b.middlewares...)
	rt := NewInProcessRoundTripper(handler)

	return &Service{
		cfg:             cloneConfig(cfg),
		proxy:           proxy,
		handler:         handler,
		roundTripper:    rt,
		logger:          logger,
		listenAddr:      strings.TrimSpace(b.listenAddr),
		disablePingLoop: b.disablePingLoop,
		shutdownTimeout: parseShutdownTimeout(cfg.ShutdownTimeout),
		traceShutdown:   traceShutdown,
		valkeyClose:     valkeyClose,
	}, nil
}

func (b *Builder) resolveConfig(ctx context.Context, logger *zap.SugaredLogger) (*config.Config, string, error) {
	// Precedence 1: explicit in-memory config (cloned so caller struct is never mutated).
	if b.cfg != nil {
		cloned := cloneConfig(b.cfg)
		if b.port > 0 {
			cloned.Port = b.port
		}
		return cloned, "", nil
	}

	effectivePath := strings.TrimSpace(b.configPath)
	if effectivePath == "" {
		effectivePath = "config.yaml"
	}

	envAuto := strings.EqualFold(strings.TrimSpace(os.Getenv("AUTO_DISCOVER")), "true")
	envDetectLocal := strings.EqualFold(strings.TrimSpace(os.Getenv("DETECT_LOCAL")), "true")
	effectiveDetectLocal := b.detectLocal || envDetectLocal

	missingDefaultConfig := false
	if effectivePath == "config.yaml" && strings.TrimSpace(os.Getenv("CONFIG_SOURCE")) == "" {
		if _, statErr := os.Stat(effectivePath); errors.Is(statErr, os.ErrNotExist) {
			missingDefaultConfig = true
		}
	}

	// Precedence 2: zero-config auto-discovery.
	if b.autoDiscover || envAuto || missingDefaultConfig {
		discoverCtx, cancel := context.WithTimeout(ctx, autoDiscoverTimeout)
		defer cancel()

		cfg, detected := config.DiscoverConfig(discoverCtx, config.AutoDiscoverOptions{
			DetectLocal: effectiveDetectLocal,
		})
		cfg.AutoDiscover = true
		cfg.DetectLocal = effectiveDetectLocal
		if b.port > 0 {
			cfg.Port = b.port
		}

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
		return cfg, "", nil
	}

	// Precedence 3: load YAML/remote configuration from disk or CONFIG_SOURCE.
	cfg, err := config.LoadConfig(effectivePath, logger)
	if err != nil {
		return nil, "", fmt.Errorf("gateway: failed to load config: %w", err)
	}
	if b.port > 0 {
		cfg.Port = b.port
	}
	return cfg, effectivePath, nil
}

func cloneConfig(cfg *config.Config) *config.Config {
	if cfg == nil {
		return nil
	}
	cloned, err := deepcopy.Deep(cfg)
	if err != nil || cloned == nil {
		cp := *cfg
		return &cp
	}
	// Preserve json:"-" secret fields stripped by JSON-based deep copy.
	if cfg.UsageCallback != nil && cloned.UsageCallback != nil {
		cloned.UsageCallback.APIKey = cfg.UsageCallback.APIKey
	}
	if cfg.Alerting != nil && cloned.Alerting != nil {
		for i := range cfg.Alerting.BalanceChecks {
			if i < len(cloned.Alerting.BalanceChecks) {
				cloned.Alerting.BalanceChecks[i].APIKey = cfg.Alerting.BalanceChecks[i].APIKey
			}
		}
	}
	for i := range cfg.PassthroughRoutes {
		if i < len(cloned.PassthroughRoutes) {
			cloned.PassthroughRoutes[i].APIKey = cfg.PassthroughRoutes[i].APIKey
		}
	}
	if cfg.OIDC != nil && cloned.OIDC != nil {
		cloned.OIDC.ClientSecret = cfg.OIDC.ClientSecret
		cloned.OIDC.SessionSecret = cfg.OIDC.SessionSecret
	}
	if cfg.SCIM != nil && cloned.SCIM != nil {
		cloned.SCIM.StaticTokens = append([]string(nil), cfg.SCIM.StaticTokens...)
	}
	if cfg.SAML != nil && cloned.SAML != nil {
		cloned.SAML.IdPCertPEM = cfg.SAML.IdPCertPEM
		cloned.SAML.SessionSecret = cfg.SAML.SessionSecret
		cloned.SAML.Now = cfg.SAML.Now
	}
	if cfg.SecretManager != nil && cloned.SecretManager != nil {
		cloned.SecretManager.Vault.Token = cfg.SecretManager.Vault.Token
		cloned.SecretManager.Vault.SecretID = cfg.SecretManager.Vault.SecretID
		cloned.SecretManager.AWS.SecretAccessKey = cfg.SecretManager.AWS.SecretAccessKey
		cloned.SecretManager.AWS.SessionToken = cfg.SecretManager.AWS.SessionToken
		cloned.SecretManager.GCP.BearerToken = cfg.SecretManager.GCP.BearerToken
		cloned.SecretManager.GCP.TokenSource = cfg.SecretManager.GCP.TokenSource
		cloned.SecretManager.Azure.ClientSecret = cfg.SecretManager.Azure.ClientSecret
		cloned.SecretManager.Azure.BearerToken = cfg.SecretManager.Azure.BearerToken
		cloned.SecretManager.Conjur.APIKey = cfg.SecretManager.Conjur.APIKey
	}
	if cfg.MCPOAuth != nil && cloned.MCPOAuth != nil {
		if len(cfg.MCPOAuth.SigningKey) > 0 {
			cloned.MCPOAuth.SigningKey = append([]byte(nil), cfg.MCPOAuth.SigningKey...)
		}
		cloned.MCPOAuth.SigningKeySecret = cfg.MCPOAuth.SigningKeySecret
		cloned.MCPOAuth.AuthorizeHook = cfg.MCPOAuth.AuthorizeHook
		cloned.MCPOAuth.Now = cfg.MCPOAuth.Now
	}
	if cfg.MCPEnterprise != nil && cloned.MCPEnterprise != nil {
		cloned.MCPEnterprise.MeteringHook = cfg.MCPEnterprise.MeteringHook
		cloned.MCPEnterprise.PreGuardrails = cfg.MCPEnterprise.PreGuardrails
		cloned.MCPEnterprise.PostGuardrails = cfg.MCPEnterprise.PostGuardrails
	}
	if cfg.Monitoring != nil && cloned.Monitoring != nil {
		if cfg.Monitoring.GCS != nil && cloned.Monitoring.GCS != nil {
			cloned.Monitoring.GCS.BearerToken = cfg.Monitoring.GCS.BearerToken
			cloned.Monitoring.GCS.CredentialsJSON = cfg.Monitoring.GCS.CredentialsJSON
			cloned.Monitoring.GCS.TokenSource = cfg.Monitoring.GCS.TokenSource
		}
		if cfg.Monitoring.FOCUS != nil && cloned.Monitoring.FOCUS != nil {
			cloned.Monitoring.FOCUS.WebhookSecret = cfg.Monitoring.FOCUS.WebhookSecret
			cloned.Monitoring.FOCUS.BearerToken = cfg.Monitoring.FOCUS.BearerToken
			if cfg.Monitoring.FOCUS.S3 != nil && cloned.Monitoring.FOCUS.S3 != nil {
				cloned.Monitoring.FOCUS.S3.SecretAccessKey = cfg.Monitoring.FOCUS.S3.SecretAccessKey
				cloned.Monitoring.FOCUS.S3.SessionToken = cfg.Monitoring.FOCUS.S3.SessionToken
				cloned.Monitoring.FOCUS.S3.BearerToken = cfg.Monitoring.FOCUS.S3.BearerToken
			}
			if cfg.Monitoring.FOCUS.GCS != nil && cloned.Monitoring.FOCUS.GCS != nil {
				cloned.Monitoring.FOCUS.GCS.BearerToken = cfg.Monitoring.FOCUS.GCS.BearerToken
				cloned.Monitoring.FOCUS.GCS.CredentialsJSON = cfg.Monitoring.FOCUS.GCS.CredentialsJSON
				cloned.Monitoring.FOCUS.GCS.TokenSource = cfg.Monitoring.FOCUS.GCS.TokenSource
			}
		}
		if cfg.Monitoring.WebhookFanout != nil && cloned.Monitoring.WebhookFanout != nil {
			for i := range cfg.Monitoring.WebhookFanout.Subscribers {
				if i < len(cloned.Monitoring.WebhookFanout.Subscribers) {
					cloned.Monitoring.WebhookFanout.Subscribers[i].Secret = cfg.Monitoring.WebhookFanout.Subscribers[i].Secret
				}
			}
		}
		if cfg.Monitoring.Braintrust != nil && cloned.Monitoring.Braintrust != nil {
			cloned.Monitoring.Braintrust.APIKey = cfg.Monitoring.Braintrust.APIKey
		}
		if cfg.Monitoring.Helicone != nil && cloned.Monitoring.Helicone != nil {
			cloned.Monitoring.Helicone.APIKey = cfg.Monitoring.Helicone.APIKey
		}
		if cfg.Monitoring.PostHog != nil && cloned.Monitoring.PostHog != nil {
			cloned.Monitoring.PostHog.APIKey = cfg.Monitoring.PostHog.APIKey
		}
		if cfg.Monitoring.ArizePhoenix != nil && cloned.Monitoring.ArizePhoenix != nil {
			cloned.Monitoring.ArizePhoenix.APIKey = cfg.Monitoring.ArizePhoenix.APIKey
		}
	}
	if cfg.CloudPassthrough != nil && cloned.CloudPassthrough != nil {
		if cfg.CloudPassthrough.Bedrock != nil && cloned.CloudPassthrough.Bedrock != nil {
			cloned.CloudPassthrough.Bedrock.SecretAccessKey = cfg.CloudPassthrough.Bedrock.SecretAccessKey
			cloned.CloudPassthrough.Bedrock.SessionToken = cfg.CloudPassthrough.Bedrock.SessionToken
			cloned.CloudPassthrough.Bedrock.CredentialsProvider = cfg.CloudPassthrough.Bedrock.CredentialsProvider
		}
		if cfg.CloudPassthrough.Vertex != nil && cloned.CloudPassthrough.Vertex != nil {
			cloned.CloudPassthrough.Vertex.TokenSource = cfg.CloudPassthrough.Vertex.TokenSource
		}
		if cfg.CloudPassthrough.LiveWS != nil && cloned.CloudPassthrough.LiveWS != nil {
			cloned.CloudPassthrough.LiveWS.StudioAPIKey = cfg.CloudPassthrough.LiveWS.StudioAPIKey
			cloned.CloudPassthrough.LiveWS.TokenSource = cfg.CloudPassthrough.LiveWS.TokenSource
		}
	}
	if cfg.Videos != nil && cloned.Videos != nil {
		cloned.Videos.OpenAI.APIKey = cfg.Videos.OpenAI.APIKey
		cloned.Videos.Vertex.TokenSource = cfg.Videos.Vertex.TokenSource
		cloned.Videos.Runway.APIKey = cfg.Videos.Runway.APIKey
		cloned.Videos.Fal.APIKey = cfg.Videos.Fal.APIKey
	}
	if cfg.OCR != nil && cloned.OCR != nil {
		cloned.OCR.MistralAPIKey = cfg.OCR.MistralAPIKey
	}
	if cfg.Search != nil && cloned.Search != nil {
		cloned.Search.Perplexity.APIKey = cfg.Search.Perplexity.APIKey
		cloned.Search.Tavily.APIKey = cfg.Search.Tavily.APIKey
		cloned.Search.Exa.APIKey = cfg.Search.Exa.APIKey
		cloned.Search.Brave.APIKey = cfg.Search.Brave.APIKey
		cloned.Search.Gemini.APIKey = cfg.Search.Gemini.APIKey
	}
	return cloned
}

func parseShutdownTimeout(raw string) time.Duration {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		if d, err := time.ParseDuration(trimmed); err == nil && d > 0 {
			return d
		}
	}
	return defaultShutdownTimeout
}
