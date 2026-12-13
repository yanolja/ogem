package mcp

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/guardrails"
)

const (
	maxListConcurrency        = 8
	maxErrorMessageLen        = 256
	defaultMaxInboundSessions = 4096
	defaultInboundSessionTTL  = 30 * time.Minute
	defaultSSEKeepalive       = 15 * time.Second
	maxResourceRegistryItems  = 16384
)

type inboundSession struct {
	id              string
	ownerKey        string
	protocolVersion string
	lastUsed        time.Time
	closed          chan struct{}
	closeOnce       sync.Once
	elem            *list.Element
}

func (s *inboundSession) close() {
	if s != nil {
		s.closeOnce.Do(func() {
			close(s.closed)
		})
	}
}

type resourceTemplateEntry struct {
	uriTemplate string
	server      string
}

type inboundJSONRPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

// Gateway aggregates upstream Streamable-HTTP and stdio MCP servers behind a single namespaced,
// per-caller authorized JSON-RPC 2.0 endpoint (/v1/mcp) and REST catalog endpoint (/v1/mcp/tools).
type Gateway struct {
	mu             sync.RWMutex
	closed         bool
	clients        map[string]UpstreamClient
	serverConfigs  map[string]ServerConfig
	serverOrder    []string
	authz          ToolAuthorizer
	logger         *zap.SugaredLogger
	allowedOrigins []*url.URL

	closeCh   chan struct{}
	closeOnce sync.Once

	sessionMu            sync.Mutex
	inboundSessions      map[string]*inboundSession
	inboundSessionOrder  *list.List
	maxInboundSessions   int
	inboundSessionTTL    time.Duration
	sseKeepaliveInterval time.Duration
	nowFn                func() time.Time

	legacyMu           sync.Mutex
	legacySessions     map[string]*legacySSESession
	legacySessionOrder *list.List
	legacyMessagesPath string

	enterpriseMu     sync.RWMutex
	toolsets         map[string][]string
	toolCosts        map[string]float64
	meteringHook     ToolMeteringHook
	preGuardrails    *guardrails.Pipeline
	postGuardrails   *guardrails.Pipeline
	enableToolSearch bool

	resourceMu       sync.RWMutex
	resourceRegistry map[string]string
	templateRegistry []resourceTemplateEntry

	totalCalls  atomic.Int64
	deniedCalls atomic.Int64
	errorCalls  atomic.Int64
}

// NewGateway creates an MCP Gateway from enabled upstream ServerConfigs.
// If authz is nil, a fail-closed default ToolPolicy (Master-only unless VirtualKey metadata grants tools) is applied.
func NewGateway(servers []ServerConfig, authz ToolAuthorizer, logger *zap.SugaredLogger) (*Gateway, error) {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	if authz == nil {
		authz = NewToolPolicy(ToolPolicyConfig{})
	}

	clients := make(map[string]UpstreamClient, len(servers))
	serverConfigs := make(map[string]ServerConfig, len(servers))
	order := make([]string, 0, len(servers))

	closeCreated := func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}

	for _, cfg := range servers {
		if !cfg.Enabled {
			continue
		}
		if _, exists := clients[cfg.Name]; exists {
			closeCreated()
			return nil, fmt.Errorf("%w: duplicate MCP server name %q", ErrInvalidServerConfig, cfg.Name)
		}
		client, err := newUpstreamClient(cfg)
		if err != nil {
			closeCreated()
			return nil, err
		}
		clients[cfg.Name] = client
		serverConfigs[cfg.Name] = cloneServerConfig(cfg)
		order = append(order, cfg.Name)
	}

	return &Gateway{
		clients:              clients,
		serverConfigs:        serverConfigs,
		serverOrder:          order,
		authz:                authz,
		logger:               logger,
		closeCh:              make(chan struct{}),
		inboundSessions:      make(map[string]*inboundSession),
		inboundSessionOrder:  list.New(),
		legacySessions:       make(map[string]*legacySSESession),
		legacySessionOrder:   list.New(),
		legacyMessagesPath:   defaultLegacyMessagesPath,
		maxInboundSessions:   defaultMaxInboundSessions,
		inboundSessionTTL:    defaultInboundSessionTTL,
		sseKeepaliveInterval: defaultSSEKeepalive,
		nowFn:                time.Now,
		resourceRegistry:     make(map[string]string),
	}, nil
}

// SetAllowedOrigins configures explicit Origin header allowlist entries for HandleMCP.
// Entries must be valid http/https origins (scheme + host [+ port] with no path, query, or fragment).
// Passing an empty slice clears explicit origins and falls back to same-host (plus loopback equivalence
// when Host is loopback).
func (g *Gateway) SetAllowedOrigins(origins []string) {
	if g == nil {
		return
	}
	parsed := make([]*url.URL, 0, len(origins))
	for _, raw := range origins {
		if u, ok := parseOrigin(raw); ok {
			parsed = append(parsed, u)
		}
	}
	g.mu.Lock()
	g.allowedOrigins = parsed
	g.mu.Unlock()
}

func (g *Gateway) snapshotClients() ([]UpstreamClient, error) {
	if g == nil {
		return nil, ErrGatewayClosed
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.closed {
		return nil, ErrGatewayClosed
	}
	snapshot := make([]UpstreamClient, 0, len(g.serverOrder))
	for _, name := range g.serverOrder {
		if client, ok := g.clients[name]; ok {
			snapshot = append(snapshot, client)
		}
	}
	return snapshot, nil
}

// ListTools aggregates tools across all enabled upstream servers in parallel (bounded concurrency),
// namespaces them as "<server>.<tool>", preserves 2025-06-18 schema fields, and filters strictly
// through the caller's ToolAuthorizer and any active named toolset. When EnableToolSearch is true,
// the built-in virtual tool ogem_search_tools is included.
func (g *Gateway) ListTools(ctx context.Context) ([]ToolDefinition, error) {
	filtered, err := g.listUpstreamTools(ctx)
	if err != nil {
		return nil, err
	}
	if g.isToolSearchEnabled() {
		filtered = append(filtered, virtualToolSearchDefinition())
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].Server != filtered[j].Server {
				return filtered[i].Server < filtered[j].Server
			}
			return filtered[i].Name < filtered[j].Name
		})
	}
	return filtered, nil
}

func (g *Gateway) listUpstreamTools(ctx context.Context) ([]ToolDefinition, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	snapshot, err := g.snapshotClients()
	if err != nil {
		return nil, err
	}
	if len(snapshot) == 0 {
		return []ToolDefinition{}, nil
	}

	type serverResult struct {
		server string
		tools  []ToolDefinition
	}

	results := make([]serverResult, len(snapshot))
	sem := make(chan struct{}, maxListConcurrency)
	var wg sync.WaitGroup

	for i, client := range snapshot {
		wg.Add(1)
		go func(idx int, c UpstreamClient) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			tools, err := c.ListTools(ctx)
			if err != nil {
				g.errorCalls.Add(1)
				// Log only server name and error kind; never log auth headers or raw payloads.
				g.logger.Warnw("mcp upstream tools/list failed", "server", c.Name(), "error", sanitizeErrorMessage(err.Error()))
				return
			}
			results[idx] = serverResult{server: c.Name(), tools: tools}
		}(i, client)
	}
	wg.Wait()

	filtered := make([]ToolDefinition, 0)
	for _, res := range results {
		for _, tool := range res.tools {
			if strings.TrimSpace(tool.Name) == "" {
				continue
			}
			namespaced := NamespaceTool(res.server, tool.Name)
			if g.authz.AuthorizeTool(ctx, namespaced) != ToolAllowed {
				continue
			}
			if !g.isToolAllowedByToolset(ctx, namespaced) {
				continue
			}
			filtered = append(filtered, ToolDefinition{
				Name:         namespaced,
				Title:        tool.Title,
				Description:  tool.Description,
				InputSchema:  cloneRawMessage(tool.InputSchema),
				OutputSchema: cloneRawMessage(tool.OutputSchema),
				Annotations:  cloneRawMessage(tool.Annotations),
				Server:       res.server,
			})
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Server != filtered[j].Server {
			return filtered[i].Server < filtered[j].Server
		}
		return filtered[i].Name < filtered[j].Name
	})

	return filtered, nil
}

// CallTool validates "<server>.<tool>", enforces ToolAuthorizer, toolsets, and pre/post guardrails,
// dispatches the unprefixed tool call to the owning upstream MCP server, emits cost/latency metering,
// and updates atomic telemetry counters.
func (g *Gateway) CallTool(ctx context.Context, namespacedTool string, args json.RawMessage) (*ToolCallResult, error) {
	if g == nil {
		return nil, ErrGatewayClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	start := time.Now()
	g.totalCalls.Add(1)

	if strings.TrimSpace(namespacedTool) == VirtualToolSearchName && g.isToolSearchEnabled() {
		effectiveArgs, err := g.evaluatePreToolGuardrails(ctx, "ogem", VirtualToolSearchName, args)
		if err != nil {
			g.deniedCalls.Add(1)
			g.emitMetering(ctx, ToolInvocationEvent{
				ToolName: VirtualToolSearchName,
				Server:   "ogem",
				Duration: time.Since(start),
				Blocked:  true,
				Error:    sanitizeErrorMessage(err.Error()),
			})
			return nil, err
		}
		res, err := g.executeVirtualToolSearch(ctx, effectiveArgs)
		if err != nil {
			g.errorCalls.Add(1)
			g.emitMetering(ctx, ToolInvocationEvent{
				ToolName: VirtualToolSearchName,
				Server:   "ogem",
				Duration: time.Since(start),
				Error:    sanitizeErrorMessage(err.Error()),
			})
			return nil, err
		}
		res, err = g.evaluatePostToolGuardrails(ctx, "ogem", VirtualToolSearchName, res)
		if err != nil {
			g.deniedCalls.Add(1)
			g.emitMetering(ctx, ToolInvocationEvent{
				ToolName: VirtualToolSearchName,
				Server:   "ogem",
				Duration: time.Since(start),
				Blocked:  true,
				Error:    sanitizeErrorMessage(err.Error()),
			})
			return nil, err
		}
		g.emitMetering(ctx, ToolInvocationEvent{
			ToolName: VirtualToolSearchName,
			Server:   "ogem",
			Duration: time.Since(start),
			Success:  true,
			CostUSD:  g.ResolveToolCost(VirtualToolSearchName),
		})
		return res, nil
	}

	serverName, toolName, ok := SplitNamespacedTool(namespacedTool)
	if !ok {
		g.errorCalls.Add(1)
		g.emitMetering(ctx, ToolInvocationEvent{
			ToolName: namespacedTool,
			Duration: time.Since(start),
			Error:    "invalid tool name format",
		})
		return nil, fmt.Errorf("%w: expected <server>.<tool> format", ErrToolNotFound)
	}

	// Enforce authorization and toolset filter before server lookup so unauthorized callers
	// cannot probe configured server names.
	if g.authz.AuthorizeTool(ctx, namespacedTool) != ToolAllowed || !g.isToolAllowedByToolset(ctx, namespacedTool) {
		g.deniedCalls.Add(1)
		g.emitMetering(ctx, ToolInvocationEvent{
			ToolName: namespacedTool,
			Server:   serverName,
			Duration: time.Since(start),
			Denied:   true,
			Error:    "tool access denied",
		})
		return nil, ErrToolForbidden
	}

	g.mu.RLock()
	if g.closed {
		g.mu.RUnlock()
		g.errorCalls.Add(1)
		g.emitMetering(ctx, ToolInvocationEvent{
			ToolName: namespacedTool,
			Server:   serverName,
			Duration: time.Since(start),
			Error:    ErrGatewayClosed.Error(),
		})
		return nil, ErrGatewayClosed
	}
	client, exists := g.clients[serverName]
	g.mu.RUnlock()

	if !exists {
		g.errorCalls.Add(1)
		g.emitMetering(ctx, ToolInvocationEvent{
			ToolName: namespacedTool,
			Server:   serverName,
			Duration: time.Since(start),
			Error:    "unknown server",
		})
		return nil, fmt.Errorf("%w: unknown server %q", ErrToolNotFound, serverName)
	}

	effectiveArgs, err := g.evaluatePreToolGuardrails(ctx, serverName, namespacedTool, args)
	if err != nil {
		g.deniedCalls.Add(1)
		g.emitMetering(ctx, ToolInvocationEvent{
			ToolName: namespacedTool,
			Server:   serverName,
			Duration: time.Since(start),
			Blocked:  true,
			Error:    sanitizeErrorMessage(err.Error()),
		})
		return nil, err
	}

	res, err := client.CallTool(ctx, toolName, effectiveArgs)
	if err != nil {
		g.errorCalls.Add(1)
		// Never log raw tool arguments or custom upstream headers.
		g.logger.Warnw("mcp upstream tools/call failed", "server", serverName, "tool", toolName)
		g.emitMetering(ctx, ToolInvocationEvent{
			ToolName: namespacedTool,
			Server:   serverName,
			Duration: time.Since(start),
			Error:    sanitizeErrorMessage(err.Error()),
		})
		return nil, err
	}

	res, err = g.evaluatePostToolGuardrails(ctx, serverName, namespacedTool, res)
	if err != nil {
		g.deniedCalls.Add(1)
		g.emitMetering(ctx, ToolInvocationEvent{
			ToolName: namespacedTool,
			Server:   serverName,
			Duration: time.Since(start),
			Blocked:  true,
			Error:    sanitizeErrorMessage(err.Error()),
		})
		return nil, err
	}

	success := res == nil || !res.IsError
	cost := 0.0
	if success {
		cost = g.ResolveToolCost(namespacedTool)
	}
	g.emitMetering(ctx, ToolInvocationEvent{
		ToolName: namespacedTool,
		Server:   serverName,
		Duration: time.Since(start),
		Success:  success,
		CostUSD:  cost,
	})
	return res, nil
}

// ListResources aggregates readable resources across all enabled upstream servers in parallel,
// updates the internal URI-to-server registry, and filters strictly through the caller's ToolAuthorizer.
func (g *Gateway) ListResources(ctx context.Context) ([]ResourceDefinition, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	snapshot, err := g.snapshotClients()
	if err != nil {
		return nil, err
	}
	if len(snapshot) == 0 {
		return []ResourceDefinition{}, nil
	}

	results := g.fetchResourcesFromClients(ctx, snapshot)
	g.updateResourceRegistry(results)

	filtered := make([]ResourceDefinition, 0)
	for _, res := range results {
		for _, item := range res.resources {
			if strings.TrimSpace(item.URI) == "" {
				continue
			}
			if g.authz.AuthorizeTool(ctx, NamespaceTool(res.server, item.URI)) != ToolAllowed {
				continue
			}
			filtered = append(filtered, ResourceDefinition{
				URI:         item.URI,
				Name:        item.Name,
				Title:       item.Title,
				Description: item.Description,
				MimeType:    item.MimeType,
				Annotations: cloneRawMessage(item.Annotations),
				Server:      res.server,
			})
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Server != filtered[j].Server {
			return filtered[i].Server < filtered[j].Server
		}
		if filtered[i].URI != filtered[j].URI {
			return filtered[i].URI < filtered[j].URI
		}
		return filtered[i].Name < filtered[j].Name
	})

	return filtered, nil
}

// ListResourceTemplates aggregates resource URI templates across all enabled upstream servers
// in parallel, updates the template registry, and filters strictly through the caller's ToolAuthorizer.
func (g *Gateway) ListResourceTemplates(ctx context.Context) ([]ResourceTemplate, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	snapshot, err := g.snapshotClients()
	if err != nil {
		return nil, err
	}
	if len(snapshot) == 0 {
		return []ResourceTemplate{}, nil
	}

	results := g.fetchTemplatesFromClients(ctx, snapshot)
	g.updateTemplateRegistry(results)

	filtered := make([]ResourceTemplate, 0)
	for _, res := range results {
		for _, tmpl := range res.templates {
			if strings.TrimSpace(tmpl.URITemplate) == "" {
				continue
			}
			if g.authz.AuthorizeTool(ctx, NamespaceTool(res.server, tmpl.URITemplate)) != ToolAllowed {
				continue
			}
			filtered = append(filtered, ResourceTemplate{
				URITemplate: tmpl.URITemplate,
				Name:        tmpl.Name,
				Title:       tmpl.Title,
				Description: tmpl.Description,
				MimeType:    tmpl.MimeType,
				Annotations: cloneRawMessage(tmpl.Annotations),
				Server:      res.server,
			})
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Server != filtered[j].Server {
			return filtered[i].Server < filtered[j].Server
		}
		if filtered[i].URITemplate != filtered[j].URITemplate {
			return filtered[i].URITemplate < filtered[j].URITemplate
		}
		return filtered[i].Name < filtered[j].Name
	})

	return filtered, nil
}

// ReadResource resolves uri to its owning upstream MCP server, enforces ToolAuthorizer fail-closed,
// and fetches the resource contents via resources/read.
func (g *Gateway) ReadResource(ctx context.Context, uri string) (*ResourceReadResult, error) {
	if g == nil {
		return nil, ErrGatewayClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	g.totalCalls.Add(1)

	trimmedURI := strings.TrimSpace(uri)
	if trimmedURI == "" {
		g.errorCalls.Add(1)
		return nil, fmt.Errorf("%w: resource URI is required", ErrResourceNotFound)
	}

	snapshot, err := g.snapshotClients()
	if err != nil {
		g.errorCalls.Add(1)
		return nil, err
	}

	// Fast path: URI or matching URI template already indexed in registry.
	if owner, ok := g.lookupResourceOwner(trimmedURI); ok {
		if g.authz.AuthorizeTool(ctx, NamespaceTool(owner, trimmedURI)) != ToolAllowed {
			g.deniedCalls.Add(1)
			return nil, ErrToolForbidden
		}
		return g.dispatchReadResource(ctx, owner, trimmedURI)
	}

	// Restrict discovery strictly to upstream servers the caller is authorized to access for this URI.
	authorized := make([]UpstreamClient, 0, len(snapshot))
	for _, c := range snapshot {
		if g.authz.AuthorizeTool(ctx, NamespaceTool(c.Name(), trimmedURI)) == ToolAllowed {
			authorized = append(authorized, c)
		}
	}
	if len(authorized) == 0 {
		g.deniedCalls.Add(1)
		return nil, ErrToolForbidden
	}

	// Lazy refresh resources and templates from authorized servers to resolve ownership.
	resResults := g.fetchResourcesFromClients(ctx, authorized)
	g.updateResourceRegistry(resResults)
	if owner, ok := g.lookupResourceOwner(trimmedURI); ok {
		if g.authz.AuthorizeTool(ctx, NamespaceTool(owner, trimmedURI)) != ToolAllowed {
			g.deniedCalls.Add(1)
			return nil, ErrToolForbidden
		}
		return g.dispatchReadResource(ctx, owner, trimmedURI)
	}

	tmplResults := g.fetchTemplatesFromClients(ctx, authorized)
	g.updateTemplateRegistry(tmplResults)
	if owner, ok := g.lookupResourceOwner(trimmedURI); ok {
		if g.authz.AuthorizeTool(ctx, NamespaceTool(owner, trimmedURI)) != ToolAllowed {
			g.deniedCalls.Add(1)
			return nil, ErrToolForbidden
		}
		return g.dispatchReadResource(ctx, owner, trimmedURI)
	}

	// Fallback: if URI scheme exactly matches an authorized server's name (e.g. "docs://...").
	if parsed, parseErr := url.Parse(trimmedURI); parseErr == nil && parsed.Scheme != "" {
		for _, c := range authorized {
			if strings.EqualFold(c.Name(), parsed.Scheme) {
				return g.dispatchReadResource(ctx, c.Name(), trimmedURI)
			}
		}
	}

	g.errorCalls.Add(1)
	return nil, fmt.Errorf("%w: unknown resource %q", ErrResourceNotFound, trimmedURI)
}

func (g *Gateway) dispatchReadResource(ctx context.Context, serverName, uri string) (*ResourceReadResult, error) {
	g.mu.RLock()
	if g.closed {
		g.mu.RUnlock()
		g.errorCalls.Add(1)
		return nil, ErrGatewayClosed
	}
	client, exists := g.clients[serverName]
	g.mu.RUnlock()

	if !exists {
		g.errorCalls.Add(1)
		return nil, fmt.Errorf("%w: unknown server %q", ErrResourceNotFound, serverName)
	}

	res, err := client.ReadResource(ctx, uri)
	if err != nil {
		g.errorCalls.Add(1)
		g.logger.Warnw("mcp upstream resources/read failed", "server", serverName)
		return nil, err
	}
	return res, nil
}

// ListPrompts aggregates prompt templates across all enabled upstream servers in parallel,
// namespaces them as "<server>.<prompt>", and filters strictly through the caller's ToolAuthorizer.
func (g *Gateway) ListPrompts(ctx context.Context) ([]PromptDefinition, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	snapshot, err := g.snapshotClients()
	if err != nil {
		return nil, err
	}
	if len(snapshot) == 0 {
		return []PromptDefinition{}, nil
	}

	type serverResult struct {
		server  string
		prompts []PromptDefinition
	}

	results := make([]serverResult, len(snapshot))
	sem := make(chan struct{}, maxListConcurrency)
	var wg sync.WaitGroup

	for i, client := range snapshot {
		wg.Add(1)
		go func(idx int, c UpstreamClient) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			prompts, err := c.ListPrompts(ctx)
			if err != nil {
				if !isMethodNotFoundRPCError(err) {
					g.errorCalls.Add(1)
					g.logger.Warnw("mcp upstream prompts/list failed", "server", c.Name(), "error", sanitizeErrorMessage(err.Error()))
				}
				return
			}
			results[idx] = serverResult{server: c.Name(), prompts: prompts}
		}(i, client)
	}
	wg.Wait()

	filtered := make([]PromptDefinition, 0)
	for _, res := range results {
		for _, prompt := range res.prompts {
			if strings.TrimSpace(prompt.Name) == "" {
				continue
			}
			namespaced := NamespaceTool(res.server, prompt.Name)
			if g.authz.AuthorizeTool(ctx, namespaced) != ToolAllowed {
				continue
			}
			var argsCopy []PromptArgument
			if len(prompt.Arguments) > 0 {
				argsCopy = make([]PromptArgument, len(prompt.Arguments))
				copy(argsCopy, prompt.Arguments)
			}
			filtered = append(filtered, PromptDefinition{
				Name:        namespaced,
				Title:       prompt.Title,
				Description: prompt.Description,
				Arguments:   argsCopy,
				Server:      res.server,
			})
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Server != filtered[j].Server {
			return filtered[i].Server < filtered[j].Server
		}
		return filtered[i].Name < filtered[j].Name
	})

	return filtered, nil
}

// GetPrompt validates "<server>.<prompt>", enforces ToolAuthorizer fail-closed, and dispatches
// prompts/get to the owning upstream MCP server.
func (g *Gateway) GetPrompt(ctx context.Context, namespacedPrompt string, args map[string]string) (*PromptGetResult, error) {
	if g == nil {
		return nil, ErrGatewayClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	g.totalCalls.Add(1)

	serverName, promptName, ok := SplitNamespacedTool(namespacedPrompt)
	if !ok {
		g.errorCalls.Add(1)
		return nil, fmt.Errorf("%w: expected <server>.<prompt> format", ErrPromptNotFound)
	}

	// Enforce authorization before server lookup so unauthorized callers cannot probe configured server names.
	if g.authz.AuthorizeTool(ctx, namespacedPrompt) != ToolAllowed {
		g.deniedCalls.Add(1)
		return nil, ErrToolForbidden
	}

	g.mu.RLock()
	if g.closed {
		g.mu.RUnlock()
		g.errorCalls.Add(1)
		return nil, ErrGatewayClosed
	}
	client, exists := g.clients[serverName]
	g.mu.RUnlock()

	if !exists {
		g.errorCalls.Add(1)
		return nil, fmt.Errorf("%w: unknown server %q", ErrPromptNotFound, serverName)
	}

	res, err := client.GetPrompt(ctx, promptName, args)
	if err != nil {
		g.errorCalls.Add(1)
		g.logger.Warnw("mcp upstream prompts/get failed", "server", serverName, "prompt", promptName)
		return nil, err
	}
	return res, nil
}

type resourceServerResult struct {
	server    string
	resources []ResourceDefinition
}

func (g *Gateway) fetchResourcesFromClients(ctx context.Context, clients []UpstreamClient) []resourceServerResult {
	results := make([]resourceServerResult, len(clients))
	sem := make(chan struct{}, maxListConcurrency)
	var wg sync.WaitGroup

	for i, client := range clients {
		wg.Add(1)
		go func(idx int, c UpstreamClient) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			resources, err := c.ListResources(ctx)
			if err != nil {
				if !isMethodNotFoundRPCError(err) {
					g.errorCalls.Add(1)
					g.logger.Warnw("mcp upstream resources/list failed", "server", c.Name(), "error", sanitizeErrorMessage(err.Error()))
				}
				return
			}
			results[idx] = resourceServerResult{server: c.Name(), resources: resources}
		}(i, client)
	}
	wg.Wait()
	return results
}

type templateServerResult struct {
	server    string
	templates []ResourceTemplate
}

func (g *Gateway) fetchTemplatesFromClients(ctx context.Context, clients []UpstreamClient) []templateServerResult {
	results := make([]templateServerResult, len(clients))
	sem := make(chan struct{}, maxListConcurrency)
	var wg sync.WaitGroup

	for i, client := range clients {
		wg.Add(1)
		go func(idx int, c UpstreamClient) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			templates, err := c.ListResourceTemplates(ctx)
			if err != nil {
				if !isMethodNotFoundRPCError(err) {
					g.errorCalls.Add(1)
					g.logger.Warnw("mcp upstream resources/templates/list failed", "server", c.Name(), "error", sanitizeErrorMessage(err.Error()))
				}
				return
			}
			results[idx] = templateServerResult{server: c.Name(), templates: templates}
		}(i, client)
	}
	wg.Wait()
	return results
}

func (g *Gateway) updateResourceRegistry(results []resourceServerResult) {
	g.resourceMu.Lock()
	defer g.resourceMu.Unlock()
	if g.resourceRegistry == nil {
		g.resourceRegistry = make(map[string]string)
	}
	for _, res := range results {
		if res.server == "" {
			continue
		}
		for _, item := range res.resources {
			uri := strings.TrimSpace(item.URI)
			if uri == "" {
				continue
			}
			if _, exists := g.resourceRegistry[uri]; !exists && len(g.resourceRegistry) >= maxResourceRegistryItems {
				continue
			}
			g.resourceRegistry[uri] = res.server
		}
	}
}

func (g *Gateway) updateTemplateRegistry(results []templateServerResult) {
	g.resourceMu.Lock()
	defer g.resourceMu.Unlock()

	updatedServers := make(map[string]struct{}, len(results))
	for _, res := range results {
		if res.server != "" {
			updatedServers[res.server] = struct{}{}
		}
	}
	if len(updatedServers) == 0 {
		return
	}

	kept := make([]resourceTemplateEntry, 0, len(g.templateRegistry))
	for _, entry := range g.templateRegistry {
		if _, replaced := updatedServers[entry.server]; !replaced {
			kept = append(kept, entry)
		}
	}
	for _, res := range results {
		if res.server == "" {
			continue
		}
		for _, tmpl := range res.templates {
			pattern := strings.TrimSpace(tmpl.URITemplate)
			if pattern == "" || len(kept) >= maxResourceRegistryItems {
				continue
			}
			kept = append(kept, resourceTemplateEntry{
				uriTemplate: pattern,
				server:      res.server,
			})
		}
	}
	g.templateRegistry = kept
}

func (g *Gateway) lookupResourceOwner(uri string) (string, bool) {
	g.resourceMu.RLock()
	defer g.resourceMu.RUnlock()
	if server, ok := g.resourceRegistry[uri]; ok {
		return server, true
	}
	for _, entry := range g.templateRegistry {
		if matchURITemplate(entry.uriTemplate, uri) {
			return entry.server, true
		}
	}
	return "", false
}

// HandleMCP serves Streamable HTTP MCP requests (POST, GET, DELETE) on /v1/mcp
// in compliance with MCP 2025-06-18 and 2025-11-25 specifications.
func (g *Gateway) HandleMCP(w http.ResponseWriter, r *http.Request) {
	if g == nil || g.isClosed() {
		writeJSONRPCError(w, http.StatusServiceUnavailable, nil, ErrCodeInternalError, "mcp gateway unavailable")
		return
	}

	if !g.validateOrigin(r) {
		writeJSONRPCError(w, http.StatusForbidden, nil, ErrCodeInvalidRequest, "origin not allowed")
		return
	}

	headerVersion, ok := validateProtocolVersionHeader(r)
	if !ok {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeInvalidRequest, "unsupported MCP-Protocol-Version")
		return
	}

	switch r.Method {
	case http.MethodPost:
		g.handleMCPPost(w, r, headerVersion)
	case http.MethodGet:
		g.handleMCPGet(w, r, headerVersion)
	case http.MethodDelete:
		g.handleMCPDelete(w, r, headerVersion)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		writeJSONRPCError(w, http.StatusMethodNotAllowed, nil, ErrCodeInvalidRequest, "method not allowed")
	}
}

func (g *Gateway) handleMCPPost(w http.ResponseWriter, r *http.Request, headerVersion string) {
	if !validatePostContentType(r) {
		writeJSONRPCError(w, http.StatusUnsupportedMediaType, nil, ErrCodeInvalidRequest, "Content-Type must be application/json")
		return
	}

	if !validatePostAccept(r) {
		writeJSONRPCError(w, http.StatusNotAcceptable, nil, ErrCodeInvalidRequest, "Accept header must include application/json or text/event-stream")
		return
	}

	sess, statusCode, sessErrMsg := g.resolveOptionalInboundSession(r)
	if statusCode != 0 {
		writeJSONRPCError(w, statusCode, nil, ErrCodeInvalidRequest, sessErrMsg)
		return
	}

	rawBody, err := readBoundedBody(r.Body, MaxRequestBodyBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			writeJSONRPCError(w, http.StatusRequestEntityTooLarge, nil, ErrCodeInvalidRequest, "request body exceeds maximum allowed size")
			return
		}
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeParseError, "failed to read request body")
		return
	}

	var msg inboundJSONRPCMessage
	if err := json.Unmarshal(rawBody, &msg); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeParseError, "malformed JSON-RPC payload")
		return
	}

	if msg.JSONRPC != JSONRPCVersion {
		writeJSONRPCError(w, http.StatusBadRequest, msg.ID, ErrCodeInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	method := strings.TrimSpace(msg.Method)
	hasMethod := method != ""
	hasResultOrError := len(bytes.TrimSpace(msg.Result)) > 0 || msg.Error != nil
	trimmedID := bytes.TrimSpace(msg.ID)
	hasID := len(trimmedID) > 0 && !bytes.Equal(trimmedID, []byte("null"))

	if (hasMethod && hasResultOrError) || (!hasMethod && !hasResultOrError) {
		writeJSONRPCError(w, http.StatusBadRequest, msg.ID, ErrCodeInvalidRequest, "invalid JSON-RPC 2.0 message")
		return
	}

	respVersion := resolveResponseProtocolVersion(headerVersion, sess)

	// Client JSON-RPC response (method == "" && (result != nil || error != nil))
	// or JSON-RPC notification (method != "" && no ID) -> 202 Accepted with empty body.
	if !hasMethod || !hasID {
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	req := JSONRPCRequest{
		JSONRPC: msg.JSONRPC,
		ID:      msg.ID,
		Method:  method,
		Params:  msg.Params,
	}

	reqCtx := enrichRequestContext(r)
	rWithCtx := r.WithContext(reqCtx)

	switch req.Method {
	case "initialize":
		g.handleInitialize(w, rWithCtx, req, respVersion)
	case "notifications/initialized":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		writeJSONRPCResult(w, req.ID, map[string]any{})
	case "ping":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		writeJSONRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		tools, err := g.ListTools(reqCtx)
		if err != nil {
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "failed to list MCP tools")
			return
		}
		writeJSONRPCResult(w, req.ID, ToolsListResult{Tools: tools})
	case "tools/call":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		g.handleToolsCall(w, rWithCtx, req)
	case "resources/list":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		resources, err := g.ListResources(reqCtx)
		if err != nil {
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "failed to list MCP resources")
			return
		}
		writeJSONRPCResult(w, req.ID, ResourcesListResult{Resources: resources})
	case "resources/templates/list":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		templates, err := g.ListResourceTemplates(reqCtx)
		if err != nil {
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "failed to list MCP resource templates")
			return
		}
		writeJSONRPCResult(w, req.ID, ResourceTemplatesListResult{ResourceTemplates: templates})
	case "resources/read":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		g.handleResourcesRead(w, rWithCtx, req)
	case "prompts/list":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		prompts, err := g.ListPrompts(reqCtx)
		if err != nil {
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "failed to list MCP prompts")
			return
		}
		writeJSONRPCResult(w, req.ID, PromptsListResult{Prompts: prompts})
	case "prompts/get":
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		g.handlePromptsGet(w, rWithCtx, req)
	default:
		w.Header().Set(headerMCPProtocolVersion, respVersion)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeMethodNotFound, "method not found")
	}
}

func (g *Gateway) handleInitialize(w http.ResponseWriter, r *http.Request, req JSONRPCRequest, fallbackVersion string) {
	var params InitializeParams
	trimmedParams := bytes.TrimSpace(req.Params)
	if len(trimmedParams) > 0 && !bytes.Equal(trimmedParams, []byte("null")) {
		if err := json.Unmarshal(trimmedParams, &params); err != nil {
			w.Header().Set(headerMCPProtocolVersion, fallbackVersion)
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid initialize params")
			return
		}
	}

	negotiatedVersion := ProtocolVersion
	if requested := strings.TrimSpace(params.ProtocolVersion); IsSupportedProtocolVersion(requested) {
		negotiatedVersion = requested
	}

	sess, err := g.createInboundSession(callerSessionKey(r.Context()), negotiatedVersion)
	if err != nil {
		w.Header().Set(headerMCPProtocolVersion, negotiatedVersion)
		writeJSONRPCError(w, http.StatusInternalServerError, req.ID, ErrCodeInternalError, "failed to create MCP session")
		return
	}

	w.Header().Set(headerMCPProtocolVersion, negotiatedVersion)
	w.Header().Set(headerMCPSessionID, sess.id)
	writeJSONRPCResult(w, req.ID, InitializeResult{
		ProtocolVersion: negotiatedVersion,
		ServerInfo: ServerInfo{
			Name:    GatewayServerName,
			Version: GatewayServerVersion,
		},
		Capabilities: ServerCapabilities{
			Tools:     &ToolsCapability{},
			Resources: &ResourcesCapability{},
			Prompts:   &PromptsCapability{},
		},
	})
}

func (g *Gateway) handleMCPGet(w http.ResponseWriter, r *http.Request, headerVersion string) {
	if !acceptHeaderIncludes(r.Header.Values("Accept"), "text/event-stream", false) {
		writeJSONRPCError(w, http.StatusNotAcceptable, nil, ErrCodeInvalidRequest, "Accept header must include text/event-stream")
		return
	}

	sess, statusCode, sessErrMsg := g.resolveOptionalInboundSession(r)
	if statusCode != 0 {
		writeJSONRPCError(w, statusCode, nil, ErrCodeInvalidRequest, sessErrMsg)
		return
	}

	respVersion := resolveResponseProtocolVersion(headerVersion, sess)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set(headerMCPProtocolVersion, respVersion)
	if sess != nil {
		w.Header().Set(headerMCPSessionID, sess.id)
	}
	w.WriteHeader(http.StatusOK)

	flusher, hasFlusher := w.(http.Flusher)
	if _, err := io.WriteString(w, ": ok\n\n"); err != nil {
		return
	}
	if hasFlusher {
		flusher.Flush()
	}

	interval := g.sseKeepaliveInterval
	if interval <= 0 {
		interval = defaultSSEKeepalive
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var sessClosed <-chan struct{}
	if sess != nil {
		sessClosed = sess.closed
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-g.closeCh:
			return
		case <-sessClosed:
			return
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if hasFlusher {
				flusher.Flush()
			}
		}
	}
}

func (g *Gateway) handleMCPDelete(w http.ResponseWriter, r *http.Request, headerVersion string) {
	sidVals := r.Header.Values(headerMCPSessionID)
	if len(sidVals) == 0 {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeInvalidRequest, "Mcp-Session-Id header is required")
		return
	}
	if len(sidVals) > 1 {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeInvalidRequest, "multiple Mcp-Session-Id headers are not allowed")
		return
	}
	sid := strings.TrimSpace(sidVals[0])
	if sid == "" {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeInvalidRequest, "Mcp-Session-Id header is required")
		return
	}

	sess, deleted := g.deleteInboundSession(sid, callerSessionKey(r.Context()))
	if !deleted {
		writeJSONRPCError(w, http.StatusNotFound, nil, ErrCodeInvalidRequest, "unknown or expired MCP session")
		return
	}

	respVersion := resolveResponseProtocolVersion(headerVersion, sess)
	w.Header().Set(headerMCPProtocolVersion, respVersion)
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) handleToolsCall(w http.ResponseWriter, r *http.Request, req JSONRPCRequest) {
	if len(bytes.TrimSpace(req.Params)) == 0 {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "missing tools/call params")
		return
	}

	var params ToolCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid tools/call params")
		return
	}

	result, err := g.CallTool(r.Context(), params.Name, params.Arguments)
	if err != nil {
		switch {
		case errors.Is(err, ErrGuardrailBlocked):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeForbidden, sanitizeErrorMessage(err.Error()))
		case errors.Is(err, ErrToolForbidden):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeForbidden, "tool access denied")
		case errors.Is(err, ErrToolNotFound):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid or unknown tool")
		case errors.Is(err, ErrGatewayClosed):
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "mcp gateway unavailable")
		default:
			var rpcErr *JSONRPCError
			if errors.As(err, &rpcErr) {
				writeJSONRPCError(w, http.StatusOK, req.ID, rpcErr.Code, sanitizeErrorMessage(rpcErr.Message))
				return
			}
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeServerError, "upstream tool execution failed")
		}
		return
	}

	writeJSONRPCResult(w, req.ID, result)
}

func (g *Gateway) handleResourcesRead(w http.ResponseWriter, r *http.Request, req JSONRPCRequest) {
	if len(bytes.TrimSpace(req.Params)) == 0 {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "missing resources/read params")
		return
	}

	var params ResourceReadParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid resources/read params")
		return
	}

	if strings.TrimSpace(params.URI) == "" {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "resource uri is required")
		return
	}

	result, err := g.ReadResource(r.Context(), params.URI)
	if err != nil {
		switch {
		case errors.Is(err, ErrToolForbidden):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeForbidden, "resource access denied")
		case errors.Is(err, ErrResourceNotFound):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeResourceNotFound, "resource not found")
		case errors.Is(err, ErrGatewayClosed):
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "mcp gateway unavailable")
		default:
			var rpcErr *JSONRPCError
			if errors.As(err, &rpcErr) {
				writeJSONRPCError(w, http.StatusOK, req.ID, rpcErr.Code, sanitizeErrorMessage(rpcErr.Message))
				return
			}
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeServerError, "upstream resource read failed")
		}
		return
	}

	writeJSONRPCResult(w, req.ID, result)
}

func (g *Gateway) handlePromptsGet(w http.ResponseWriter, r *http.Request, req JSONRPCRequest) {
	if len(bytes.TrimSpace(req.Params)) == 0 {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "missing prompts/get params")
		return
	}

	var params PromptGetParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		g.totalCalls.Add(1)
		g.errorCalls.Add(1)
		writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid prompts/get params")
		return
	}

	result, err := g.GetPrompt(r.Context(), params.Name, params.Arguments)
	if err != nil {
		switch {
		case errors.Is(err, ErrToolForbidden):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeForbidden, "prompt access denied")
		case errors.Is(err, ErrPromptNotFound):
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeInvalidParams, "invalid or unknown prompt")
		case errors.Is(err, ErrGatewayClosed):
			writeJSONRPCError(w, http.StatusServiceUnavailable, req.ID, ErrCodeInternalError, "mcp gateway unavailable")
		default:
			var rpcErr *JSONRPCError
			if errors.As(err, &rpcErr) {
				writeJSONRPCError(w, http.StatusOK, req.ID, rpcErr.Code, sanitizeErrorMessage(rpcErr.Message))
				return
			}
			writeJSONRPCError(w, http.StatusOK, req.ID, ErrCodeServerError, "upstream prompt retrieval failed")
		}
		return
	}

	writeJSONRPCResult(w, req.ID, result)
}

// HandleListTools serves GET /v1/mcp/tools as a REST convenience endpoint returning the caller's authorized tool catalog.
func (g *Gateway) HandleListTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeRESTError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method must be GET")
		return
	}
	if g == nil || g.isClosed() {
		writeRESTError(w, http.StatusServiceUnavailable, "service_unavailable", "mcp gateway unavailable")
		return
	}

	tools, err := g.ListTools(enrichRequestContext(r))
	if err != nil {
		writeRESTError(w, http.StatusServiceUnavailable, "service_unavailable", "failed to list MCP tools")
		return
	}

	writeJSON(w, http.StatusOK, ToolsListResult{Tools: tools})
}

// Stats returns a point-in-time snapshot of atomic gateway telemetry counters.
func (g *Gateway) Stats() GatewayStats {
	if g == nil {
		return GatewayStats{}
	}
	g.mu.RLock()
	serverCount := len(g.clients)
	g.mu.RUnlock()

	return GatewayStats{
		TotalCalls:  g.totalCalls.Load(),
		DeniedCalls: g.deniedCalls.Load(),
		ErrorCalls:  g.errorCalls.Load(),
		ServerCount: serverCount,
	}
}

// Close closes all inbound SSE streams, evicts inbound sessions, closes all upstream
// clients, and marks the gateway closed. Safe to call multiple times.
func (g *Gateway) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	clients := make([]UpstreamClient, 0, len(g.clients))
	for _, c := range g.clients {
		clients = append(clients, c)
	}
	g.mu.Unlock()

	g.closeOnce.Do(func() {
		if g.closeCh != nil {
			close(g.closeCh)
		}
	})

	g.sessionMu.Lock()
	for _, sess := range g.inboundSessions {
		sess.close()
	}
	clear(g.inboundSessions)
	if g.inboundSessionOrder != nil {
		g.inboundSessionOrder.Init()
	}
	g.sessionMu.Unlock()

	g.closeAllLegacySessions()

	var firstErr error
	for _, c := range clients {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (g *Gateway) isClosed() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.closed
}

func (g *Gateway) now() time.Time {
	if g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
}

func (g *Gateway) sessionTTL() time.Duration {
	if g.inboundSessionTTL > 0 {
		return g.inboundSessionTTL
	}
	return defaultInboundSessionTTL
}

func (g *Gateway) maxSessions() int {
	if g.maxInboundSessions > 0 {
		return g.maxInboundSessions
	}
	return defaultMaxInboundSessions
}

func newInboundSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func (g *Gateway) createInboundSession(ownerKey, protocolVersion string) (*inboundSession, error) {
	sid, err := newInboundSessionID()
	if err != nil {
		return nil, err
	}
	now := g.now()
	ttl := g.sessionTTL()
	maxSess := g.maxSessions()

	g.sessionMu.Lock()
	defer g.sessionMu.Unlock()

	if g.inboundSessions == nil {
		g.inboundSessions = make(map[string]*inboundSession)
	}
	if g.inboundSessionOrder == nil {
		g.inboundSessionOrder = list.New()
	}

	g.pruneExpiredSessionsLocked(now, ttl)

	for len(g.inboundSessions) >= maxSess {
		back := g.inboundSessionOrder.Back()
		if back == nil {
			break
		}
		evicted, _ := back.Value.(*inboundSession)
		g.inboundSessionOrder.Remove(back)
		if evicted != nil {
			delete(g.inboundSessions, evicted.id)
			evicted.close()
		}
	}

	sess := &inboundSession{
		id:              sid,
		ownerKey:        ownerKey,
		protocolVersion: protocolVersion,
		lastUsed:        now,
		closed:          make(chan struct{}),
	}
	sess.elem = g.inboundSessionOrder.PushFront(sess)
	g.inboundSessions[sid] = sess
	return sess, nil
}

func (g *Gateway) pruneExpiredSessionsLocked(now time.Time, ttl time.Duration) {
	for {
		back := g.inboundSessionOrder.Back()
		if back == nil {
			return
		}
		oldest, _ := back.Value.(*inboundSession)
		if oldest == nil {
			g.inboundSessionOrder.Remove(back)
			continue
		}
		if now.Sub(oldest.lastUsed) <= ttl {
			return
		}
		g.inboundSessionOrder.Remove(back)
		delete(g.inboundSessions, oldest.id)
		oldest.close()
	}
}

func (g *Gateway) lookupInboundSession(sessionID, ownerKey string) (*inboundSession, bool) {
	now := g.now()
	ttl := g.sessionTTL()

	g.sessionMu.Lock()
	defer g.sessionMu.Unlock()

	sess, ok := g.inboundSessions[sessionID]
	if !ok {
		return nil, false
	}
	if now.Sub(sess.lastUsed) > ttl {
		if sess.elem != nil {
			g.inboundSessionOrder.Remove(sess.elem)
		}
		delete(g.inboundSessions, sessionID)
		sess.close()
		return nil, false
	}
	if sess.ownerKey != ownerKey {
		return nil, false
	}
	sess.lastUsed = now
	if sess.elem != nil {
		g.inboundSessionOrder.MoveToFront(sess.elem)
	}
	return sess, true
}

func (g *Gateway) deleteInboundSession(sessionID, ownerKey string) (*inboundSession, bool) {
	now := g.now()
	ttl := g.sessionTTL()

	g.sessionMu.Lock()
	defer g.sessionMu.Unlock()

	sess, ok := g.inboundSessions[sessionID]
	if !ok {
		return nil, false
	}
	if now.Sub(sess.lastUsed) > ttl {
		if sess.elem != nil {
			g.inboundSessionOrder.Remove(sess.elem)
		}
		delete(g.inboundSessions, sessionID)
		sess.close()
		return nil, false
	}
	if sess.ownerKey != ownerKey {
		return nil, false
	}
	if sess.elem != nil {
		g.inboundSessionOrder.Remove(sess.elem)
	}
	delete(g.inboundSessions, sessionID)
	sess.close()
	return sess, true
}

func (g *Gateway) resolveOptionalInboundSession(r *http.Request) (*inboundSession, int, string) {
	sidVals := r.Header.Values(headerMCPSessionID)
	if len(sidVals) == 0 {
		return nil, 0, ""
	}
	if len(sidVals) > 1 {
		return nil, http.StatusBadRequest, "multiple Mcp-Session-Id headers are not allowed"
	}
	sid := strings.TrimSpace(sidVals[0])
	if sid == "" {
		return nil, 0, ""
	}
	sess, ok := g.lookupInboundSession(sid, callerSessionKey(r.Context()))
	if !ok {
		return nil, http.StatusNotFound, "unknown or expired MCP session"
	}
	return sess, 0, ""
}

func resolveResponseProtocolVersion(headerVersion string, sess *inboundSession) string {
	if headerVersion != "" {
		return headerVersion
	}
	if sess != nil && sess.protocolVersion != "" {
		return sess.protocolVersion
	}
	return ProtocolVersion
}

func (g *Gateway) validateOrigin(r *http.Request) bool {
	vals := r.Header.Values("Origin")
	if len(vals) == 0 {
		return true
	}
	if len(vals) > 1 {
		return false
	}

	originURL, ok := parseOrigin(vals[0])
	if !ok {
		return false
	}

	g.mu.RLock()
	allowed := g.allowedOrigins
	g.mu.RUnlock()

	for _, candidate := range allowed {
		if sameOrigin(originURL, candidate) {
			return true
		}
	}

	if hostMatchesOrigin(originURL, r.Host) {
		return true
	}

	// Loopback equivalence applies only when Host is loopback and no explicit AllowedOrigins are configured.
	if len(allowed) == 0 {
		reqHostname, _, hostOK := splitHostMaybePort(strings.TrimSpace(r.Host))
		if hostOK && isLoopbackHost(reqHostname) && isLoopbackHost(originURL.Hostname()) {
			return true
		}
	}

	return false
}

func parseOrigin(raw string) (*url.URL, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "null") {
		return nil, false
	}
	if strings.ContainsAny(trimmed, " \t\r\n?#") {
		return nil, false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, false
	}
	if u.User != nil || u.Host == "" || u.Hostname() == "" {
		return nil, false
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, false
	}
	if p := u.Port(); p != "" {
		portNum, err := strconv.Atoi(p)
		if err != nil || portNum < 1 || portNum > 65535 {
			return nil, false
		}
	}
	return u, true
}

func splitHostMaybePort(hostport string) (host, port string, ok bool) {
	if hostport == "" {
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		if h == "" {
			return "", "", false
		}
		return h, p, true
	}
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		inner := hostport[1 : len(hostport)-1]
		if inner == "" {
			return "", "", false
		}
		return inner, "", true
	}
	if strings.Contains(hostport, ":") {
		// Unbracketed multi-colon or invalid host:port syntax.
		return "", "", false
	}
	return hostport, "", true
}

func hostMatchesOrigin(originURL *url.URL, reqHost string) bool {
	trimmedHost := strings.TrimSpace(reqHost)
	if originURL == nil || trimmedHost == "" {
		return false
	}
	if strings.EqualFold(originURL.Host, trimmedHost) {
		return true
	}
	reqHostname, reqPort, ok := splitHostMaybePort(trimmedHost)
	if !ok || !strings.EqualFold(originURL.Hostname(), reqHostname) {
		return false
	}
	if reqPort != "" {
		return effectivePort(originURL) == reqPort
	}
	return originURL.Port() == ""
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Unmap().IsLoopback()
	}
	return false
}

func validateProtocolVersionHeader(r *http.Request) (string, bool) {
	vals := r.Header.Values(headerMCPProtocolVersion)
	if len(vals) == 0 {
		return "", true
	}
	if len(vals) > 1 {
		return "", false
	}
	v := strings.TrimSpace(vals[0])
	if !IsSupportedProtocolVersion(v) {
		return "", false
	}
	return v, true
}

func validatePostContentType(r *http.Request) bool {
	vals := r.Header.Values("Content-Type")
	if len(vals) == 0 {
		// Allow missing Content-Type for backwards compatibility with internal/legacy callers.
		return true
	}
	if len(vals) > 1 {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(vals[0])
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
}

func validatePostAccept(r *http.Request) bool {
	vals := r.Header.Values("Accept")
	hasNonEmpty := false
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			hasNonEmpty = true
			break
		}
	}
	if !hasNonEmpty {
		return true
	}
	return acceptHeaderIncludes(vals, "application/json", true) ||
		acceptHeaderIncludes(vals, "text/event-stream", false)
}

func acceptHeaderIncludes(headers []string, targetMediaType string, allowWildcard bool) bool {
	targetLower := strings.ToLower(targetMediaType)
	for _, hdr := range headers {
		for _, part := range strings.Split(hdr, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			mediaType, params, err := mime.ParseMediaType(trimmed)
			if err != nil {
				continue
			}
			if qRaw, hasQ := params["q"]; hasQ {
				qVal, qErr := strconv.ParseFloat(strings.TrimSpace(qRaw), 64)
				if qErr != nil || qVal <= 0 {
					continue
				}
			}
			mt := strings.ToLower(mediaType)
			if mt == targetLower {
				return true
			}
			if allowWildcard {
				if mt == "*/*" {
					return true
				}
				if strings.HasSuffix(mt, "/*") && strings.HasPrefix(targetLower, strings.TrimSuffix(mt, "*")) {
					return true
				}
			}
		}
	}
	return false
}

// matchURITemplate performs linear-time matching of an RFC 6570-style URI template
// (e.g. "docs://articles/{category}/{slug}") against a concrete URI without regex backtracking.
func matchURITemplate(tmpl, uri string) bool {
	if tmpl == "" || uri == "" {
		return false
	}
	if !strings.Contains(tmpl, "{") {
		return tmpl == uri
	}

	var literals []string
	rest := tmpl
	for {
		openIdx := strings.IndexByte(rest, '{')
		if openIdx < 0 {
			literals = append(literals, rest)
			break
		}
		closeIdx := strings.IndexByte(rest[openIdx+1:], '}')
		if closeIdx < 0 {
			return false
		}
		literals = append(literals, rest[:openIdx])
		rest = rest[openIdx+1+closeIdx+1:]
	}

	prefix := literals[0]
	if !strings.HasPrefix(uri, prefix) {
		return false
	}
	pos := len(prefix)
	suffix := literals[len(literals)-1]
	if !strings.HasSuffix(uri[pos:], suffix) {
		return false
	}
	end := len(uri) - len(suffix)
	if end < pos {
		return false
	}
	// Each placeholder must match at least 1 character.
	mid := uri[pos:end]
	for i := 1; i < len(literals)-1; i++ {
		seg := literals[i]
		if seg == "" {
			if len(mid) == 0 {
				return false
			}
			mid = mid[1:]
			continue
		}
		idx := strings.Index(mid, seg)
		if idx <= 0 {
			return false
		}
		mid = mid[idx+len(seg):]
	}
	return len(mid) > 0
}

func isMethodNotFoundRPCError(err error) bool {
	var rpcErr *JSONRPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == ErrCodeMethodNotFound
}

func writeJSONRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      normalizeJSONRPCID(id),
		Result:  result,
	})
}

func writeJSONRPCError(w http.ResponseWriter, statusCode int, id json.RawMessage, code int, message string) {
	writeJSON(w, statusCode, JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      normalizeJSONRPCID(id),
		Error: &JSONRPCError{
			Code:    code,
			Message: message,
		},
	})
}

func writeRESTError(w http.ResponseWriter, statusCode int, errType, message string) {
	writeJSON(w, statusCode, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    errType,
		},
	})
}

func writeJSON(w http.ResponseWriter, statusCode int, payload any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal serialization error"}}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(statusCode)
	_, _ = w.Write(append(encoded, '\n'))
}

func normalizeJSONRPCID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return cloneRawMessage(id)
}

func cloneRawMessage(src json.RawMessage) json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	dst := make(json.RawMessage, len(src))
	copy(dst, src)
	return dst
}

var errorSanitizer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func sanitizeErrorMessage(msg string) string {
	cleaned := strings.TrimSpace(errorSanitizer.Replace(msg))
	if cleaned == "" {
		return "upstream error"
	}
	if len(cleaned) > maxErrorMessageLen {
		return cleaned[:maxErrorMessageLen] + "..."
	}
	return cleaned
}
