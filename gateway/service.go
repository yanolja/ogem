package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/server"
)

var (
	// ErrAlreadyStarted is returned when Start or Run is called on a Service
	// that is already running an HTTP listener.
	ErrAlreadyStarted = errors.New("gateway: service already started")

	// ErrClosed is returned when operations requiring an open Service are
	// invoked after Close has been called.
	ErrClosed = errors.New("gateway: service is closed")
)

// serviceState is the closed 3-state lifecycle machine for Service.
type serviceState uint8

const (
	stateIdle serviceState = iota
	stateRunning
	stateClosed
)

// Service is an embeddable ogem gateway runtime supporting zero-socket Go APIs
// (Mode A), zero-socket in-process HTTP (Mode B), and embedded TCP network
// serving (Mode C).
type Service struct {
	cfg             *config.Config
	proxy           *server.ModelProxy
	handler         http.Handler
	roundTripper    http.RoundTripper
	logger          *zap.SugaredLogger
	listenAddr      string
	disablePingLoop bool
	shutdownTimeout time.Duration
	traceShutdown   func(context.Context) error
	valkeyClose     func()

	mu         sync.Mutex
	state      serviceState
	httpServer *http.Server
	boundAddr  string
	boundURL   string
	pingCancel context.CancelFunc
	pingWG     sync.WaitGroup
	serveErrCh chan error
	serveDone  chan struct{}

	closeOnce sync.Once
	closeErr  error
}

func (s *Service) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	closed := s.state == stateClosed
	s.mu.Unlock()
	return closed
}

// ChatCompletion executes an OpenAI-compatible chat completion directly
// in-process through the full ogem routing, alias/preset, failover,
// circuit-breaker, hedging, guardrails, and caching pipeline without HTTP
// serialization or TCP sockets (Mode A).
func (s *Service) ChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	return s.proxy.ChatCompletion(ctx, req)
}

// ChatCompletionStream executes a streaming chat completion directly
// in-process, returning typed chunk and error channels without HTTP/SSE framing
// or TCP sockets (Mode A).
func (s *Service) ChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if s.isClosed() {
		chunkCh := make(chan *openai.ChatCompletionStreamResponse)
		close(chunkCh)
		errCh := make(chan error, 1)
		errCh <- ErrClosed
		close(errCh)
		return chunkCh, errCh
	}
	return s.proxy.ChatCompletionStream(ctx, req)
}

// RegisterEndpoint dynamically registers a custom in-process provider.AiEndpoint
// (and optional supported model IDs) on the service (Mode A).
func (s *Service) RegisterEndpoint(ep provider.AiEndpoint, models ...string) error {
	if s.isClosed() {
		return ErrClosed
	}
	return s.proxy.RegisterEndpoint(ep, models...)
}

// Reload atomically reloads configuration from the configured path on disk or
// CONFIG_SOURCE without interrupting live traffic (Mode A).
func (s *Service) Reload(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}
	return s.proxy.Reload(ctx)
}

// Proxy returns the underlying *server.ModelProxy for advanced integration.
func (s *Service) Proxy() *server.ModelProxy {
	if s == nil {
		return nil
	}
	return s.proxy
}

// Config returns a safe deep copy of the service's effective configuration.
func (s *Service) Config() *config.Config {
	if s == nil || s.cfg == nil {
		return nil
	}
	return cloneConfig(s.cfg)
}

// Handler returns the canonical ogem http.Handler with all data-plane,
// control-plane, probe, and user middleware routes wired (Mode B).
func (s *Service) Handler() http.Handler {
	if s == nil {
		return nil
	}
	return s.handler
}

// RoundTripper returns a streaming-safe, zero-socket http.RoundTripper backed
// directly by the service's HTTP handler (Mode B).
func (s *Service) RoundTripper() http.RoundTripper {
	if s == nil {
		return nil
	}
	return s.roundTripper
}

// HTTPClient returns a new *http.Client configured to execute all requests
// directly against the service in-process with zero TCP sockets (Mode B).
func (s *Service) HTTPClient() *http.Client {
	if s == nil {
		return nil
	}
	return &http.Client{
		Transport: s.roundTripper,
	}
}

func (s *Service) resolveListenAddr() string {
	if s.listenAddr != "" {
		return s.listenAddr
	}
	if s.cfg != nil && s.cfg.Port > 0 {
		return fmt.Sprintf(":%d", s.cfg.Port)
	}
	return "127.0.0.1:0"
}

func formatServiceURL(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	raw := addr.String()
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		return "http://" + raw
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func (s *Service) startInternal(ctx context.Context) (string, <-chan error, <-chan struct{}, error) {
	if s == nil {
		return "", nil, nil, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch s.state {
	case stateRunning:
		return "", nil, nil, ErrAlreadyStarted
	case stateClosed:
		return "", nil, nil, ErrClosed
	}

	targetAddr := s.resolveListenAddr()
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", targetAddr)
	if err != nil {
		return "", nil, nil, fmt.Errorf("gateway: failed to listen on %q: %w", targetAddr, err)
	}

	boundAddr := ln.Addr().String()
	baseURL := formatServiceURL(ln.Addr())
	httpSrv := NewHTTPServer(boundAddr, s.handler)
	serveErrCh := make(chan error, 1)
	serveDone := make(chan struct{})

	if s.proxy != nil && !s.disablePingLoop && s.proxy.PingInterval() > 0 {
		pingCtx, pingCancel := context.WithCancel(context.Background())
		s.pingCancel = pingCancel
		s.pingWG.Add(1)
		go func() {
			defer s.pingWG.Done()
			s.proxy.StartPingLoop(pingCtx)
		}()
		s.logger.Infow("Starting ping loop", "interval", s.proxy.PingInterval())
	}

	s.httpServer = httpSrv
	s.boundAddr = boundAddr
	s.boundURL = baseURL
	s.serveErrCh = serveErrCh
	s.serveDone = serveDone
	s.state = stateRunning

	go func() {
		defer close(serveDone)
		if serveErr := httpSrv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			select {
			case serveErrCh <- serveErr:
			default:
			}
		}
	}()

	s.logger.Infow("Gateway server listening", "address", boundAddr, "url", baseURL)
	return baseURL, serveErrCh, serveDone, nil
}

// Start binds a TCP listener, launches the optional ping loop and HTTP server
// in background goroutines, and returns the reachable base URL once the
// listener is bound and accepting connections (Mode C).
func (s *Service) Start(ctx context.Context) (string, error) {
	url, _, _, err := s.startInternal(ctx)
	return url, err
}

// Run starts the embedded HTTP server and blocks until ctx is canceled, the
// service is closed externally, or the HTTP server exits unexpectedly. Before
// returning, Run performs a graceful [Service.Close] bounded by the configured
// shutdown timeout (Mode C).
func (s *Service) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, serveErrCh, serveDone, err := s.startInternal(ctx)
	if err != nil {
		return err
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case err := <-serveErrCh:
		serveErr = err
	case <-serveDone:
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()

	closeErr := s.Close(shutdownCtx)
	if serveErr != nil {
		return serveErr
	}
	return closeErr
}

// URL returns the base HTTP URL (e.g. "http://127.0.0.1:54321") once Start or
// Run has bound a listener, or "" before startup. Wildcard bind addresses
// (0.0.0.0 / [::]) are normalized to 127.0.0.1.
func (s *Service) URL() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundURL
}

// Addr returns the raw bound listener address (ln.Addr().String()) once Start
// or Run has bound a listener, or "" before startup.
func (s *Service) Addr() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundAddr
}

// Close gracefully shuts down the service idempotently in strict order:
//  1. Drain in-flight HTTP requests via httpServer.Shutdown(ctx)
//  2. Cancel and wait for the background ping worker
//  3. Shut down ModelProxy subsystems and registered endpoints
//  4. Shut down the OpenTelemetry tracer provider (if initialized)
//  5. Close the Valkey client (if initialized)
//
// Close is safe to call multiple times and safe to call even if Start or Run
// was never invoked (socketless Modes A and B).
func (s *Service) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}

	s.closeOnce.Do(func() {
		shutdownCtx := ctx
		var cancel context.CancelFunc
		if shutdownCtx == nil {
			timeout := s.shutdownTimeout
			if timeout <= 0 {
				timeout = defaultShutdownTimeout
			}
			shutdownCtx, cancel = context.WithTimeout(context.Background(), timeout)
			defer cancel()
		}

		s.mu.Lock()
		httpServer := s.httpServer
		pingCancel := s.pingCancel
		serveDone := s.serveDone
		s.state = stateClosed
		s.mu.Unlock()

		var errs []error

		if httpServer != nil {
			if err := httpServer.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, fmt.Errorf("gateway: http server shutdown: %w", err))
				_ = httpServer.Close()
			}
			if serveDone != nil {
				<-serveDone
			}
		}

		if pingCancel != nil {
			pingCancel()
		}
		s.pingWG.Wait()

		if s.proxy != nil {
			s.proxy.Shutdown()
		}

		if s.traceShutdown != nil {
			if err := s.traceShutdown(shutdownCtx); err != nil {
				errs = append(errs, fmt.Errorf("gateway: tracing shutdown: %w", err))
			}
		}

		if s.valkeyClose != nil {
			s.valkeyClose()
		}

		s.closeErr = errors.Join(errs...)
	})

	return s.closeErr
}
