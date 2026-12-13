package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// JSONRPCVersion is the JSON-RPC protocol version required by A2A.
	JSONRPCVersion = "2.0"

	// A2AProtocolVersion advertises the supported Agent-to-Agent protocol version.
	A2AProtocolVersion = "0.2.5"

	// Supported upstream agent runtime adapters.
	AdapterA2A              = "a2a"
	AdapterVertexAgent      = "vertex_agent"
	AdapterBedrockAgentCore = "bedrock_agentcore"
	AdapterLangGraph        = "langgraph"
	AdapterAzureFoundry     = "azure_foundry"

	// Identity attribution headers forwarded to upstream agents.
	HeaderA2AUserID = "X-A2A-User-ID"
	HeaderA2AOrgID  = "X-A2A-Org-ID"
	HeaderA2ATeamID = "X-A2A-Team-ID"
	HeaderA2AKeyID  = "X-A2A-Key-ID"

	// Standard JSON-RPC 2.0 and A2A error codes.
	ErrCodeParseError     = -32700
	ErrCodeInvalidRequest = -32600
	ErrCodeMethodNotFound = -32601
	ErrCodeInvalidParams  = -32602
	ErrCodeInternalError  = -32603
	ErrCodeServerError    = -32000
	ErrCodeTaskNotFound   = -32001
	ErrCodeForbidden      = -32003
	ErrCodeAgentKilled    = -32004

	// MaxRequestBodyBytes caps inbound A2A HTTP request payloads (4 MiB).
	MaxRequestBodyBytes int64 = 4 << 20

	// MaxUpstreamResponseBytes caps non-streaming upstream agent response bodies (8 MiB).
	MaxUpstreamResponseBytes int64 = 8 << 20

	// DefaultUpstreamTimeout bounds upstream agent calls when TimeoutSeconds is unset.
	DefaultUpstreamTimeout = 60 * time.Second
)

var (
	// ErrAgentNotFound indicates the requested agent ID or name does not exist in the registry.
	ErrAgentNotFound = errors.New("a2a agent not found")

	// ErrAgentAlreadyExists indicates an agent with the same ID or name is already registered.
	ErrAgentAlreadyExists = errors.New("a2a agent already exists")

	// ErrAgentKilled indicates the target agent has been halted by the emergency kill-switch.
	ErrAgentKilled = errors.New("a2a agent killed")

	// ErrAgentDisabled indicates the target agent is disabled.
	ErrAgentDisabled = errors.New("a2a agent disabled")

	// ErrAgentForbidden indicates the caller failed RBAC checks for the target agent.
	ErrAgentForbidden = errors.New("a2a agent access forbidden")

	// ErrGuardrailBlocked indicates a pre-call or post-call guardrail blocked the agent message.
	ErrGuardrailBlocked = errors.New("a2a message blocked by guardrail")

	// ErrInvalidAgentConfig indicates malformed or incomplete agent registration configuration.
	ErrInvalidAgentConfig = errors.New("invalid a2a agent configuration")

	// ErrBlockedURL indicates an upstream agent endpoint URL violated SSRF policy.
	ErrBlockedURL = errors.New("a2a endpoint URL blocked by SSRF policy")

	// ErrUnsupportedAdapter indicates an unrecognized upstream agent adapter name.
	ErrUnsupportedAdapter = errors.New("unsupported a2a agent adapter")
)

// JSONRPCRequest represents an A2A JSON-RPC 2.0 request frame.
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// JSONRPCResponse represents an A2A JSON-RPC 2.0 response frame.
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

// JSONRPCError represents a structured JSON-RPC 2.0 error payload.
type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Error satisfies the error interface.
func (e *JSONRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("a2a jsonrpc error %d: %s", e.Code, e.Message)
}

// AgentProvider identifies the organization operating an A2A agent.
type AgentProvider struct {
	Organization string `yaml:"organization" json:"organization"`
	URL          string `yaml:"url,omitempty" json:"url,omitempty"`
}

// AgentCapabilities declares optional A2A protocol features supported by an agent.
type AgentCapabilities struct {
	Streaming              bool `yaml:"streaming,omitempty" json:"streaming,omitempty"`
	PushNotifications      bool `yaml:"push_notifications,omitempty" json:"pushNotifications,omitempty"`
	StateTransitionHistory bool `yaml:"state_transition_history,omitempty" json:"stateTransitionHistory,omitempty"`
}

// AgentSkill describes a discrete capability advertised in an AgentCard.
type AgentSkill struct {
	ID          string   `yaml:"id" json:"id"`
	Name        string   `yaml:"name" json:"name"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	Tags        []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	Examples    []string `yaml:"examples,omitempty" json:"examples,omitempty"`
	InputModes  []string `yaml:"input_modes,omitempty" json:"inputModes,omitempty"`
	OutputModes []string `yaml:"output_modes,omitempty" json:"outputModes,omitempty"`
}

// AgentCard is the A2A discovery document served at /.well-known/agent.json and /.well-known/agent-card.json.
type AgentCard struct {
	Name               string            `yaml:"name" json:"name"`
	Description        string            `yaml:"description,omitempty" json:"description,omitempty"`
	URL                string            `yaml:"url" json:"url"`
	Version            string            `yaml:"version,omitempty" json:"version,omitempty"`
	ProtocolVersion    string            `yaml:"protocol_version,omitempty" json:"protocolVersion,omitempty"`
	DocumentationURL   string            `yaml:"documentation_url,omitempty" json:"documentationUrl,omitempty"`
	Provider           *AgentProvider    `yaml:"provider,omitempty" json:"provider,omitempty"`
	Capabilities       AgentCapabilities `yaml:"capabilities" json:"capabilities"`
	DefaultInputModes  []string          `yaml:"default_input_modes,omitempty" json:"defaultInputModes,omitempty"`
	DefaultOutputModes []string          `yaml:"default_output_modes,omitempty" json:"defaultOutputModes,omitempty"`
	Skills             []AgentSkill      `yaml:"skills,omitempty" json:"skills,omitempty"`
	SecuritySchemes    map[string]any    `yaml:"security_schemes,omitempty" json:"securitySchemes,omitempty"`
}

// FilePart carries inline base64 bytes or a URI reference inside an A2A Part.
type FilePart struct {
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Bytes    string `json:"bytes,omitempty"`
	URI      string `json:"uri,omitempty"`
}

// Part is a single content unit inside an A2A Message or Artifact.
// Both Kind (A2A v0.2+) and Type (v0.1 compatibility) are supported.
type Part struct {
	Kind     string         `json:"kind,omitempty"`
	Type     string         `json:"type,omitempty"`
	Text     string         `json:"text,omitempty"`
	File     *FilePart      `json:"file,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// TextPart creates a standard A2A text Part.
func TextPart(text string) Part {
	return Part{
		Kind: "text",
		Text: text,
	}
}

// Message carries conversational content exchanged between a caller and an A2A agent.
type Message struct {
	MessageID string         `json:"messageId,omitempty"`
	Role      string         `json:"role"`
	Parts     []Part         `json:"parts"`
	ContextID string         `json:"contextId,omitempty"`
	TaskID    string         `json:"taskId,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// TaskState identifies the lifecycle state of an A2A Task.
type TaskState string

const (
	TaskStateSubmitted     TaskState = "submitted"
	TaskStateWorking       TaskState = "working"
	TaskStateInputRequired TaskState = "input-required"
	TaskStateCompleted     TaskState = "completed"
	TaskStateCanceled      TaskState = "canceled"
	TaskStateFailed        TaskState = "failed"
	TaskStateRejected      TaskState = "rejected"
	TaskStateUnknown       TaskState = "unknown"
)

// TaskStatus describes the current execution state of an A2A Task.
type TaskStatus struct {
	State     TaskState `json:"state"`
	Message   *Message  `json:"message,omitempty"`
	Timestamp string    `json:"timestamp,omitempty"`
}

// Artifact represents a structured output produced by an A2A agent task.
type Artifact struct {
	ArtifactID  string         `json:"artifactId,omitempty"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Parts       []Part         `json:"parts"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// Task represents an A2A task execution and its status, history, and artifacts.
type Task struct {
	ID        string         `json:"id"`
	ContextID string         `json:"contextId,omitempty"`
	Status    TaskStatus     `json:"status"`
	History   []Message      `json:"history,omitempty"`
	Artifacts []Artifact     `json:"artifacts,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// PushNotificationAuth specifies authentication credentials for push notification webhooks.
type PushNotificationAuth struct {
	Schemes     []string `json:"schemes,omitempty"`
	Credentials string   `json:"credentials,omitempty"`
}

// PushNotificationConfig configures asynchronous task status webhook delivery.
type PushNotificationConfig struct {
	URL            string                `json:"url"`
	Token          string                `json:"token,omitempty"`
	Authentication *PushNotificationAuth `json:"authentication,omitempty"`
}

// SendMessageConfiguration carries optional caller preferences for message/send and message/stream.
type SendMessageConfiguration struct {
	AcceptedOutputModes    []string                `json:"acceptedOutputModes,omitempty"`
	HistoryLength          *int                    `json:"historyLength,omitempty"`
	PushNotificationConfig *PushNotificationConfig `json:"pushNotificationConfig,omitempty"`
	Blocking               *bool                   `json:"blocking,omitempty"`
}

// SendMessageParams carries parameters for message/send and message/stream JSON-RPC calls.
type SendMessageParams struct {
	ID               string                    `json:"id,omitempty"`
	ContextID        string                    `json:"contextId,omitempty"`
	Message          Message                   `json:"message"`
	Configuration    *SendMessageConfiguration `json:"configuration,omitempty"`
	PushNotification *PushNotificationConfig   `json:"pushNotification,omitempty"`
	Metadata         map[string]any            `json:"metadata,omitempty"`
}

// TaskIDParams carries parameters for tasks/get and tasks/cancel JSON-RPC calls.
type TaskIDParams struct {
	ID            string         `json:"id"`
	HistoryLength *int           `json:"historyLength,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// TaskStatusUpdateEvent is emitted over SSE during message/stream for status transitions.
type TaskStatusUpdateEvent struct {
	Kind      string         `json:"kind"`
	TaskID    string         `json:"taskId"`
	ContextID string         `json:"contextId,omitempty"`
	Status    TaskStatus     `json:"status"`
	Final     bool           `json:"final"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// TaskArtifactUpdateEvent is emitted over SSE during message/stream for incremental artifact output.
type TaskArtifactUpdateEvent struct {
	Kind      string         `json:"kind"`
	TaskID    string         `json:"taskId"`
	ContextID string         `json:"contextId,omitempty"`
	Artifact  Artifact       `json:"artifact"`
	Append    bool           `json:"append,omitempty"`
	LastChunk bool           `json:"lastChunk,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// InvocationEvent records spend, latency, identity, and outcome telemetry for an A2A call.
type InvocationEvent struct {
	AgentID   string        `json:"agent_id"`
	AgentName string        `json:"agent_name"`
	Adapter   string        `json:"adapter"`
	Method    string        `json:"method"`
	Streaming bool          `json:"streaming,omitempty"`
	Duration  time.Duration `json:"duration"`
	Success   bool          `json:"success"`
	CostUSD   float64       `json:"cost_usd"`
	Blocked   bool          `json:"blocked,omitempty"`
	Denied    bool          `json:"denied,omitempty"`
	Killed    bool          `json:"killed,omitempty"`
	Error     string        `json:"error,omitempty"`
	UserID    string        `json:"user_id,omitempty"`
	OrgID     string        `json:"org_id,omitempty"`
	TeamID    string        `json:"team_id,omitempty"`
	KeyID     string        `json:"key_id,omitempty"`
	Timestamp time.Time     `json:"timestamp"`
}

// MeteringHook receives an InvocationEvent for every A2A agent invocation.
type MeteringHook func(ctx context.Context, event InvocationEvent)

// AdapterConfig holds upstream bridge credentials and runtime-specific settings.
// Persisted encrypted-at-rest via store.A2AAgentRecord.ConfigJSON.
type AdapterConfig struct {
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	APIKey               string            `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	BearerToken          string            `yaml:"bearer_token,omitempty" json:"bearer_token,omitempty"`
	TimeoutSeconds       int               `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	CostPerCallUSD       float64           `yaml:"cost_per_call_usd,omitempty" json:"cost_per_call_usd,omitempty"`

	// Vertex AI Agent Engine settings.
	ProjectID       string `yaml:"project_id,omitempty" json:"project_id,omitempty"`
	Location        string `yaml:"location,omitempty" json:"location,omitempty"`
	ReasoningEngine string `yaml:"reasoning_engine_id,omitempty" json:"reasoning_engine_id,omitempty"`
	ClassMethod     string `yaml:"class_method,omitempty" json:"class_method,omitempty"`

	// AWS Bedrock AgentCore / Agent Runtime settings.
	AWSRegion          string `yaml:"aws_region,omitempty" json:"aws_region,omitempty"`
	AWSService         string `yaml:"aws_service,omitempty" json:"aws_service,omitempty"`
	AWSAccessKeyID     string `yaml:"aws_access_key_id,omitempty" json:"aws_access_key_id,omitempty"`
	AWSSecretAccessKey string `yaml:"aws_secret_access_key,omitempty" json:"aws_secret_access_key,omitempty"`
	AWSSessionToken    string `yaml:"aws_session_token,omitempty" json:"aws_session_token,omitempty"`
	AgentRuntimeARN    string `yaml:"agent_runtime_arn,omitempty" json:"agent_runtime_arn,omitempty"`
	Qualifier          string `yaml:"qualifier,omitempty" json:"qualifier,omitempty"`

	// LangGraph Server settings.
	AssistantID string `yaml:"assistant_id,omitempty" json:"assistant_id,omitempty"`
	ThreadID    string `yaml:"thread_id,omitempty" json:"thread_id,omitempty"`

	// Azure AI Foundry Agents API settings.
	AgentID    string `yaml:"agent_id,omitempty" json:"agent_id,omitempty"`
	APIVersion string `yaml:"api_version,omitempty" json:"api_version,omitempty"`
}

// Agent represents a registered A2A agent in the Ogem registry and proxy.
type Agent struct {
	ID            string        `yaml:"id" json:"id"`
	Name          string        `yaml:"name" json:"name"`
	Description   string        `yaml:"description,omitempty" json:"description,omitempty"`
	Adapter       string        `yaml:"adapter" json:"adapter"`
	EndpointURL   string        `yaml:"endpoint_url" json:"endpoint_url"`
	AdapterConfig AdapterConfig `yaml:"adapter_config,omitempty" json:"adapter_config,omitempty"`
	Card          *AgentCard    `yaml:"card,omitempty" json:"card,omitempty"`
	AllowedOrgs   []string      `yaml:"allowed_orgs,omitempty" json:"allowed_orgs,omitempty"`
	AllowedTeams  []string      `yaml:"allowed_teams,omitempty" json:"allowed_teams,omitempty"`
	AllowedKeys   []string      `yaml:"allowed_keys,omitempty" json:"allowed_keys,omitempty"`
	Killed        bool          `yaml:"killed,omitempty" json:"killed"`
	KilledReason  string        `yaml:"killed_reason,omitempty" json:"killed_reason,omitempty"`
	Enabled       bool          `yaml:"enabled" json:"enabled"`
	CreatedAt     time.Time     `yaml:"created_at,omitempty" json:"created_at"`
	UpdatedAt     time.Time     `yaml:"updated_at,omitempty" json:"updated_at"`
}

// Clone returns a deep copy of a safe for concurrent reading and mutation.
func (a *Agent) Clone() *Agent {
	if a == nil {
		return nil
	}
	cp := *a
	if len(a.AllowedOrgs) > 0 {
		cp.AllowedOrgs = append([]string(nil), a.AllowedOrgs...)
	}
	if len(a.AllowedTeams) > 0 {
		cp.AllowedTeams = append([]string(nil), a.AllowedTeams...)
	}
	if len(a.AllowedKeys) > 0 {
		cp.AllowedKeys = append([]string(nil), a.AllowedKeys...)
	}
	if len(a.AdapterConfig.Headers) > 0 {
		cp.AdapterConfig.Headers = make(map[string]string, len(a.AdapterConfig.Headers))
		for k, v := range a.AdapterConfig.Headers {
			cp.AdapterConfig.Headers[k] = v
		}
	}
	if a.Card != nil {
		cardCopy := *a.Card
		if a.Card.Provider != nil {
			p := *a.Card.Provider
			cardCopy.Provider = &p
		}
		if len(a.Card.DefaultInputModes) > 0 {
			cardCopy.DefaultInputModes = append([]string(nil), a.Card.DefaultInputModes...)
		}
		if len(a.Card.DefaultOutputModes) > 0 {
			cardCopy.DefaultOutputModes = append([]string(nil), a.Card.DefaultOutputModes...)
		}
		if len(a.Card.Skills) > 0 {
			cardCopy.Skills = make([]AgentSkill, len(a.Card.Skills))
			for i, sk := range a.Card.Skills {
				skCopy := sk
				if len(sk.Tags) > 0 {
					skCopy.Tags = append([]string(nil), sk.Tags...)
				}
				if len(sk.Examples) > 0 {
					skCopy.Examples = append([]string(nil), sk.Examples...)
				}
				if len(sk.InputModes) > 0 {
					skCopy.InputModes = append([]string(nil), sk.InputModes...)
				}
				if len(sk.OutputModes) > 0 {
					skCopy.OutputModes = append([]string(nil), sk.OutputModes...)
				}
				cardCopy.Skills[i] = skCopy
			}
		}
		cp.Card = &cardCopy
	}
	return &cp
}

// Sanitized returns a deep copy of a with secret adapter credentials redacted
// for safe return over management HTTP APIs.
func (a *Agent) Sanitized() *Agent {
	cp := a.Clone()
	if cp == nil {
		return nil
	}
	if cp.AdapterConfig.APIKey != "" {
		cp.AdapterConfig.APIKey = "[REDACTED]"
	}
	if cp.AdapterConfig.BearerToken != "" {
		cp.AdapterConfig.BearerToken = "[REDACTED]"
	}
	if cp.AdapterConfig.AWSSecretAccessKey != "" {
		cp.AdapterConfig.AWSSecretAccessKey = "[REDACTED]"
	}
	if cp.AdapterConfig.AWSSessionToken != "" {
		cp.AdapterConfig.AWSSessionToken = "[REDACTED]"
	}
	for k := range cp.AdapterConfig.Headers {
		lower := strings.ToLower(strings.TrimSpace(k))
		if lower == "authorization" || lower == "x-api-key" || lower == "api-key" || strings.Contains(lower, "secret") || strings.Contains(lower, "token") {
			cp.AdapterConfig.Headers[k] = "[REDACTED]"
		}
	}
	return cp
}

// ExtractMessageText concatenates all text parts of msg separated by newlines.
func ExtractMessageText(msg Message) string {
	var parts []string
	for _, p := range msg.Parts {
		if p.Text != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// IsSupportedAdapter reports whether adapter is one of the 5 built-in A2A bridges.
func IsSupportedAdapter(adapter string) bool {
	switch strings.ToLower(strings.TrimSpace(adapter)) {
	case AdapterA2A, AdapterVertexAgent, AdapterBedrockAgentCore, AdapterLangGraph, AdapterAzureFoundry:
		return true
	default:
		return false
	}
}
