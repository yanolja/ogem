package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	// DefaultServerTimeout bounds upstream MCP JSON-RPC requests when Timeout is unset.
	DefaultServerTimeout = 30 * time.Second

	// MaxUpstreamResponseBytes caps upstream MCP HTTP response bodies (8 MiB) to prevent OOM DoS.
	MaxUpstreamResponseBytes int64 = 8 << 20

	// MaxRequestBodyBytes caps inbound /v1/mcp JSON-RPC request bodies (2 MiB).
	MaxRequestBodyBytes int64 = 2 << 20

	// DefaultMaxRedirects bounds HTTP redirect hops while re-validating every hop against SSRF policy.
	DefaultMaxRedirects = 3

	// MetadataAllowedToolsKey is the VirtualKey.Metadata key used for per-key tool allowlists.
	MetadataAllowedToolsKey = "allowed_tools"
)

var (
	// ErrBlockedURL indicates an upstream MCP URL violated scheme, host, or network SSRF policy.
	ErrBlockedURL = errors.New("mcp server URL blocked by SSRF policy")

	// ErrInvalidServerConfig indicates a malformed or incomplete ServerConfig.
	ErrInvalidServerConfig = errors.New("invalid mcp server configuration")

	// ErrResponseTooLarge indicates an upstream MCP response exceeded MaxUpstreamResponseBytes.
	ErrResponseTooLarge = errors.New("mcp upstream response exceeded maximum allowed size")

	// ErrToolNotFound indicates a requested server or tool does not exist.
	ErrToolNotFound = errors.New("mcp tool not found")

	// ErrResourceNotFound indicates a requested resource URI does not exist.
	ErrResourceNotFound = errors.New("mcp resource not found")

	// ErrPromptNotFound indicates a requested server or prompt does not exist.
	ErrPromptNotFound = errors.New("mcp prompt not found")

	// ErrToolForbidden indicates the caller is not authorized to access the requested tool.
	ErrToolForbidden = errors.New("mcp tool access denied")

	// ErrGatewayClosed indicates the gateway has been closed and no longer accepts calls.
	ErrGatewayClosed = errors.New("mcp gateway is closed")

	// ErrServerNotFound indicates a requested dynamically managed server does not exist.
	ErrServerNotFound = errors.New("mcp server not found")

	// ErrGuardrailBlocked indicates a tool call input or output was blocked by guardrails.
	ErrGuardrailBlocked = errors.New("mcp tool call blocked by guardrail")
)

// ServerConfig configures a single upstream Streamable-HTTP or stdio MCP server.
// Zero value is fail-closed: Enabled is false and AllowPrivateNetworks is false.
type ServerConfig struct {
	Name                 string              `json:"name" yaml:"name"`
	Transport            string              `json:"transport,omitempty" yaml:"transport,omitempty"`
	URL                  string              `json:"url,omitempty" yaml:"url,omitempty"`
	Command              string              `json:"command,omitempty" yaml:"command,omitempty"`
	Args                 []string            `json:"args,omitempty" yaml:"args,omitempty"`
	Env                  []string            `json:"env,omitempty" yaml:"env,omitempty"`
	Headers              map[string]string   `json:"headers,omitempty" yaml:"headers,omitempty"`
	Auth                 *UpstreamAuthConfig `json:"auth,omitempty" yaml:"auth,omitempty"`
	Timeout              time.Duration       `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	Enabled              bool                `json:"enabled" yaml:"enabled"`
	AllowPrivateNetworks bool                `json:"allow_private_networks,omitempty" yaml:"allow_private_networks,omitempty"`
}

// ToolDecision is the closed 2-state tool authorization outcome.
// Zero value is ToolDenied (fail-closed).
type ToolDecision uint8

const (
	ToolDenied ToolDecision = iota
	ToolAllowed
)

// IsAllowed reports whether d permits tool visibility and invocation.
func (d ToolDecision) IsAllowed() bool {
	return d == ToolAllowed
}

// String returns a stable label for telemetry and diagnostics.
func (d ToolDecision) String() string {
	switch d {
	case ToolAllowed:
		return "allowed"
	default:
		return "denied"
	}
}

// ToolAuthorizer is the minimal 1-method authorization boundary evaluated for every
// tool returned in tools/list and invoked via tools/call.
type ToolAuthorizer interface {
	AuthorizeTool(ctx context.Context, toolName string) ToolDecision
}

// ToolAuthorizerFunc adapts a function to ToolAuthorizer.
// A nil function fails closed (ToolDenied).
type ToolAuthorizerFunc func(ctx context.Context, toolName string) ToolDecision

// AuthorizeTool invokes f or fails closed when f is nil.
func (f ToolAuthorizerFunc) AuthorizeTool(ctx context.Context, toolName string) ToolDecision {
	if f == nil {
		return ToolDenied
	}
	return f(ctx, toolName)
}

// DenyAllAuthorizer returns a ToolAuthorizer that denies every tool.
func DenyAllAuthorizer() ToolAuthorizer {
	return ToolAuthorizerFunc(func(context.Context, string) ToolDecision {
		return ToolDenied
	})
}

// AllowAllAuthorizer returns a ToolAuthorizer that permits every non-empty tool name.
func AllowAllAuthorizer() ToolAuthorizer {
	return ToolAuthorizerFunc(func(_ context.Context, toolName string) ToolDecision {
		if strings.TrimSpace(toolName) == "" {
			return ToolDenied
		}
		return ToolAllowed
	})
}

// ToolPolicyConfig configures per-caller tool allowlists for ToolPolicy.
// Zero value is fail-closed: only Master identities are permitted unless patterns are explicitly granted.
type ToolPolicyConfig struct {
	// KeyAllowedTools maps a VirtualKey ID to its permitted tool patterns ("*", "github.*", "github.search_code").
	KeyAllowedTools map[string][]string

	// DefaultAllowedTools applies to VirtualKey identities without an explicit KeyAllowedTools entry
	// or allowed_tools metadata, and to anonymous callers only when AllowAnonymous is true.
	DefaultAllowedTools []string

	// AllowAnonymous permits RoleAnonymous callers strictly for tools matching DefaultAllowedTools.
	AllowAnonymous bool
}

// ToolPolicy evaluates caller identities from auth.IdentityFromContext against exact and prefix-glob patterns.
// It is immutable after construction and safe for concurrent use.
type ToolPolicy struct {
	keyAllowedTools     map[string][]string
	defaultAllowedTools []string
	allowAnonymous      bool
}

// NewToolPolicy creates an immutable ToolPolicy by deep-copying cfg.
func NewToolPolicy(cfg ToolPolicyConfig) *ToolPolicy {
	var keyMap map[string][]string
	if len(cfg.KeyAllowedTools) > 0 {
		keyMap = make(map[string][]string, len(cfg.KeyAllowedTools))
		for k, patterns := range cfg.KeyAllowedTools {
			cloned := make([]string, len(patterns))
			copy(cloned, patterns)
			keyMap[k] = cloned
		}
	}

	var defaults []string
	if len(cfg.DefaultAllowedTools) > 0 {
		defaults = make([]string, len(cfg.DefaultAllowedTools))
		copy(defaults, cfg.DefaultAllowedTools)
	}

	return &ToolPolicy{
		keyAllowedTools:     keyMap,
		defaultAllowedTools: defaults,
		allowAnonymous:      cfg.AllowAnonymous,
	}
}

// AuthorizeTool evaluates whether the verified caller in ctx may see or call toolName.
func (p *ToolPolicy) AuthorizeTool(ctx context.Context, toolName string) ToolDecision {
	if p == nil || strings.TrimSpace(toolName) == "" {
		return ToolDenied
	}

	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleMaster:
		return ToolAllowed
	case auth.RoleVirtualKey:
		vk, ok := id.VirtualKey()
		if !ok || vk == nil {
			return ToolDenied
		}
		if patterns, exists := p.keyAllowedTools[vk.ID]; exists {
			if MatchToolPattern(patterns, toolName) {
				return ToolAllowed
			}
			return ToolDenied
		}
		if vk.Metadata != nil {
			if raw, hasMeta := vk.Metadata[MetadataAllowedToolsKey]; hasMeta {
				if MatchToolPattern(parseAllowedToolsMetadata(raw), toolName) {
					return ToolAllowed
				}
				return ToolDenied
			}
		}
		if MatchToolPattern(p.defaultAllowedTools, toolName) {
			return ToolAllowed
		}
		return ToolDenied
	case auth.RoleAnonymous:
		if p.allowAnonymous && MatchToolPattern(p.defaultAllowedTools, toolName) {
			return ToolAllowed
		}
		return ToolDenied
	default:
		return ToolDenied
	}
}

func parseAllowedToolsMetadata(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var parsed []string
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			return parsed
		}
		// Malformed JSON metadata fails closed rather than falling back to loose splitting.
		return nil
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// MatchToolPattern reports whether toolName matches at least one pattern in patterns.
func MatchToolPattern(patterns []string, toolName string) bool {
	if strings.TrimSpace(toolName) == "" || len(patterns) == 0 {
		return false
	}
	for _, pattern := range patterns {
		if MatchPattern(pattern, toolName) {
			return true
		}
	}
	return false
}

// MatchPattern evaluates a single exact or prefix-glob tool pattern ("*", "github.*", "github.search_code").
func MatchPattern(pattern, toolName string) bool {
	p := strings.TrimSpace(pattern)
	t := strings.TrimSpace(toolName)
	if p == "" || t == "" {
		return false
	}
	if p == "*" {
		return true
	}
	if strings.HasSuffix(p, "*") {
		prefix := strings.TrimSuffix(p, "*")
		// Reject internal wildcards like "a*b*" so pattern matching remains unambiguous prefix-glob only.
		if strings.Contains(prefix, "*") {
			return false
		}
		if strings.HasSuffix(prefix, ".") {
			return strings.HasPrefix(t, prefix) && len(t) > len(prefix)
		}
		return strings.HasPrefix(t, prefix)
	}
	if strings.Contains(p, "*") {
		return false
	}
	return p == t
}

// ValidateServerName ensures a server name is non-empty and safe to use as the prefix in "<server>.<tool>".
func ValidateServerName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: server name is required", ErrInvalidServerConfig)
	}
	if len(name) > 64 {
		return fmt.Errorf("%w: server name exceeds 64 characters", ErrInvalidServerConfig)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return fmt.Errorf("%w: server name must contain only ASCII letters, digits, '-' or '_'", ErrInvalidServerConfig)
		}
	}
	return nil
}

// NamespaceTool qualifies an upstream tool name with its owning server prefix.
func NamespaceTool(server, tool string) string {
	return server + "." + tool
}

// SplitNamespacedTool parses "<server>.<tool>" into its owning server and original upstream tool name.
// Because server names cannot contain '.', splitting on the first '.' preserves dotted upstream tool names.
func SplitNamespacedTool(namespaced string) (server, tool string, ok bool) {
	idx := strings.IndexByte(namespaced, '.')
	if idx <= 0 || idx >= len(namespaced)-1 {
		return "", "", false
	}
	server = namespaced[:idx]
	tool = namespaced[idx+1:]
	if err := ValidateServerName(server); err != nil {
		return "", "", false
	}
	if strings.TrimSpace(tool) == "" || strings.ContainsAny(tool, "\r\n\t ") {
		return "", "", false
	}
	return server, tool, true
}

// isBlockedAddr returns true iff addr is non-public or unsafe to dial.
func isBlockedAddr(addr netip.Addr) bool {
	return safenet.IsBlockedAddr(addr)
}

// ValidateServerURL validates scheme, absence of embedded credentials, and SSRF host rules.
func ValidateServerURL(rawURL string, allowPrivate bool) (*url.URL, error) {
	parsed, err := safenet.ValidateHTTPURL(rawURL, allowPrivate)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}
	return parsed, nil
}

// safeDialControl validates the resolved socket IP immediately before connect(2),
// blocking DNS rebinding and redirect-to-private-IP SSRF attacks.
func safeDialControl(network, address string, c syscall.RawConn) error {
	if err := safenet.DialControl(false)(network, address, c); err != nil {
		return fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}
	return nil
}

// SafeTransport returns a hardened *http.Transport that enforces TLS >= 1.2, disables ambient HTTP proxies,
// and blocks private, loopback, link-local, unspecified, multicast, and metadata IPs at connect(2) time
// unless allowPrivate is explicitly true.
func SafeTransport(allowPrivate bool) *http.Transport {
	tr := safenet.SafeTransport(allowPrivate)
	if !allowPrivate {
		dialer := &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
			Control:   safeDialControl,
		}
		tr.DialContext = dialer.DialContext
	}
	return tr
}
