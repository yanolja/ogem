package a2a

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	maxDrainBytes         int64 = 16 << 10
	initialSSEScanBytes         = 64 << 10
	maxSSEScanBytes             = 4 << 20
	maxTotalSSEBytes      int64 = 32 << 20
	vertexCloudScope            = "https://www.googleapis.com/auth/cloud-platform"
	defaultAWSRegion            = "us-east-1"
	defaultAWSService           = "bedrock-agentcore"
	defaultAzureVersion         = "2025-05-01"
	defaultVertexMethod         = "query"
	defaultVertexStreamOp       = "stream_query"
)

// StreamCallback receives each encoded A2A JSON-RPC SSE event payload during streaming.
type StreamCallback func(eventJSON []byte) error

// Bridge adapts A2A protocol operations to an upstream agent runtime over SSRF-hardened HTTP/SSE.
type Bridge interface {
	Type() string
	SendMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header) (*Task, error)
	StreamMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header, emit StreamCallback) error
	GetTask(ctx context.Context, agent *Agent, params TaskIDParams, fwdHeaders http.Header) (*Task, error)
	CancelTask(ctx context.Context, agent *Agent, params TaskIDParams, fwdHeaders http.Header) (*Task, error)
}

// BridgeForAdapter returns the built-in upstream Bridge implementation for adapter.
func BridgeForAdapter(adapter string) (Bridge, error) {
	switch strings.ToLower(strings.TrimSpace(adapter)) {
	case "", AdapterA2A:
		return &A2ABridge{}, nil
	case AdapterVertexAgent:
		return &VertexAgentBridge{}, nil
	case AdapterBedrockAgentCore:
		return &BedrockAgentCoreBridge{}, nil
	case AdapterLangGraph:
		return &LangGraphBridge{}, nil
	case AdapterAzureFoundry:
		return &AzureFoundryBridge{}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedAdapter, adapter)
	}
}

func effectiveTimeout(cfg AdapterConfig) time.Duration {
	if cfg.TimeoutSeconds > 0 {
		return time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return DefaultUpstreamTimeout
}

func buildSafeClient(cfg AdapterConfig, streaming bool) *http.Client {
	timeout := effectiveTimeout(cfg)
	tr := safenet.SafeTransport(cfg.AllowPrivateNetworks)
	tr.ResponseHeaderTimeout = timeout
	clientTimeout := timeout
	if streaming {
		// Allow long-lived SSE streams while still enforcing ResponseHeaderTimeout and request context cancellation.
		clientTimeout = 0
	}
	return safenet.SafeHTTPClient(
		clientTimeout,
		cfg.AllowPrivateNetworks,
		safenet.WithTransport(tr),
		safenet.WithMaxRedirects(3),
		safenet.WithRejectCrossOriginRedirects(true),
	)
}

func applyForwardAndAdapterHeaders(req *http.Request, cfg AdapterConfig, fwdHeaders http.Header) error {
	for k, v := range cfg.Headers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("%w: adapter header contains control characters", ErrInvalidAgentConfig)
		}
		req.Header.Set(key, v)
	}
	for k, vals := range fwdHeaders {
		if strings.ContainsAny(k, "\r\n") {
			continue
		}
		for _, v := range vals {
			if strings.ContainsAny(v, "\r\n") {
				continue
			}
			req.Header.Set(k, v)
		}
	}
	return nil
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("response body is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxUpstreamResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("upstream response exceeded maximum allowed size (%d bytes)", maxBytes)
	}
	return data, nil
}

func isEventStream(contentType string) bool {
	trimmed := strings.TrimSpace(contentType)
	if trimmed == "" {
		return false
	}
	if mediaType, _, err := mime.ParseMediaType(trimmed); err == nil {
		return strings.EqualFold(mediaType, "text/event-stream")
	}
	return strings.HasPrefix(strings.ToLower(trimmed), "text/event-stream")
}

func generateRuntimeID(prefix string) string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(raw[:])
}

func buildCompletedTask(taskID, contextID, text string, meta map[string]any) *Task {
	if strings.TrimSpace(taskID) == "" {
		taskID = generateRuntimeID("task")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	msg := &Message{
		MessageID: generateRuntimeID("msg"),
		Role:      "agent",
		Parts:     []Part{TextPart(text)},
		ContextID: contextID,
		TaskID:    taskID,
	}
	return &Task{
		ID:        taskID,
		ContextID: contextID,
		Status: TaskStatus{
			State:     TaskStateCompleted,
			Message:   msg,
			Timestamp: now,
		},
		Artifacts: []Artifact{
			{
				ArtifactID: generateRuntimeID("art"),
				Name:       "response",
				Parts:      []Part{TextPart(text)},
			},
		},
		Metadata: meta,
	}
}

func emitStatusEvent(emit StreamCallback, taskID, contextID string, state TaskState, text string, final bool) error {
	var msg *Message
	if text != "" {
		msg = &Message{
			MessageID: generateRuntimeID("msg"),
			Role:      "agent",
			Parts:     []Part{TextPart(text)},
			ContextID: contextID,
			TaskID:    taskID,
		}
	}
	ev := TaskStatusUpdateEvent{
		Kind:      "status-update",
		TaskID:    taskID,
		ContextID: contextID,
		Status: TaskStatus{
			State:     state,
			Message:   msg,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		},
		Final: final,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return emit(raw)
}

func emitArtifactEvent(emit StreamCallback, taskID, contextID, artifactID, text string, appendChunk, lastChunk bool) error {
	ev := TaskArtifactUpdateEvent{
		Kind:      "artifact-update",
		TaskID:    taskID,
		ContextID: contextID,
		Artifact: Artifact{
			ArtifactID: artifactID,
			Name:       "response",
			Parts:      []Part{TextPart(text)},
		},
		Append:    appendChunk,
		LastChunk: lastChunk,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return emit(raw)
}

func resolveTaskAndContextIDs(params SendMessageParams) (taskID, contextID string) {
	taskID = strings.TrimSpace(params.ID)
	if taskID == "" {
		taskID = strings.TrimSpace(params.Message.TaskID)
	}
	if taskID == "" {
		taskID = generateRuntimeID("task")
	}
	contextID = strings.TrimSpace(params.ContextID)
	if contextID == "" {
		contextID = strings.TrimSpace(params.Message.ContextID)
	}
	return taskID, contextID
}

// =============================================================================
// 1. Standard A2A JSON-RPC 2.0 HTTP & SSE Passthrough Bridge ("a2a")
// =============================================================================

// A2ABridge proxies standard A2A JSON-RPC 2.0 calls (message/send, message/stream,
// tasks/get, tasks/cancel) directly to a remote A2A-compliant agent server.
type A2ABridge struct{}

// Type returns "a2a".
func (b *A2ABridge) Type() string { return AdapterA2A }

func (b *A2ABridge) doJSONRPC(
	ctx context.Context,
	agent *Agent,
	method string,
	params any,
	fwdHeaders http.Header,
) (*Task, error) {
	if _, err := safenet.ValidateHTTPURL(agent.EndpointURL, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}

	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2a: encode params: %w", err)
	}
	reqBody, err := json.Marshal(JSONRPCRequest{
		JSONRPC: JSONRPCVersion,
		ID:      json.RawMessage(`"1"`),
		Method:  method,
		Params:  paramsRaw,
	})
	if err != nil {
		return nil, fmt.Errorf("a2a: encode jsonrpc request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, agent.EndpointURL, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return nil, err
	}
	if tok := strings.TrimSpace(agent.AdapterConfig.BearerToken); tok != "" && httpReq.Header.Get("Authorization") == "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	if key := strings.TrimSpace(agent.AdapterConfig.APIKey); key != "" && httpReq.Header.Get("X-Api-Key") == "" {
		httpReq.Header.Set("X-Api-Key", key)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	client := buildSafeClient(agent.AdapterConfig, false)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("a2a upstream %q failed: %w", agent.Name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("a2a upstream %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	var wire struct {
		JSONRPC string          `json:"jsonrpc"`
		Result  json.RawMessage `json:"result"`
		Error   *JSONRPCError   `json:"error"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, fmt.Errorf("a2a upstream %q returned invalid JSON-RPC: %w", agent.Name, err)
	}
	if wire.Error != nil {
		return nil, wire.Error
	}

	return decodeTaskOrMessage(wire.Result)
}

func decodeTaskOrMessage(raw json.RawMessage) (*Task, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return buildCompletedTask("", "", "", nil), nil
	}

	var task Task
	if err := json.Unmarshal(trimmed, &task); err == nil && (task.ID != "" || task.Status.State != "" || len(task.Artifacts) > 0) {
		if task.ID == "" {
			task.ID = generateRuntimeID("task")
		}
		if task.Status.State == "" {
			task.Status.State = TaskStateCompleted
		}
		return &task, nil
	}

	// A2A v0.2 allows message/send to return a bare Message directly.
	var msg Message
	if err := json.Unmarshal(trimmed, &msg); err == nil && (len(msg.Parts) > 0 || msg.Role != "") {
		t := buildCompletedTask(msg.TaskID, msg.ContextID, ExtractMessageText(msg), msg.Metadata)
		t.Status.Message = &msg
		return t, nil
	}

	return nil, fmt.Errorf("a2a upstream returned unrecognized result shape")
}

// SendMessage sends an A2A message/send JSON-RPC 2.0 request.
func (b *A2ABridge) SendMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header) (*Task, error) {
	return b.doJSONRPC(ctx, agent, "message/send", params, fwdHeaders)
}

// StreamMessage sends an A2A message/stream JSON-RPC 2.0 request and proxies SSE frames.
func (b *A2ABridge) StreamMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header, emit StreamCallback) error {
	if _, err := safenet.ValidateHTTPURL(agent.EndpointURL, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}

	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("a2a: encode stream params: %w", err)
	}
	reqBody, err := json.Marshal(JSONRPCRequest{
		JSONRPC: JSONRPCVersion,
		ID:      json.RawMessage(`"1"`),
		Method:  "message/stream",
		Params:  paramsRaw,
	})
	if err != nil {
		return fmt.Errorf("a2a: encode stream request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, agent.EndpointURL, bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return err
	}
	if tok := strings.TrimSpace(agent.AdapterConfig.BearerToken); tok != "" && httpReq.Header.Get("Authorization") == "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	if key := strings.TrimSpace(agent.AdapterConfig.APIKey); key != "" && httpReq.Header.Get("X-Api-Key") == "" {
		httpReq.Header.Set("X-Api-Key", key)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")

	client := buildSafeClient(agent.AdapterConfig, true)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("a2a upstream stream %q failed: %w", agent.Name, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		return fmt.Errorf("a2a upstream %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	if !isEventStream(resp.Header.Get("Content-Type")) {
		body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
		if err != nil {
			return err
		}
		var wire struct {
			Result json.RawMessage `json:"result"`
			Error  *JSONRPCError   `json:"error"`
		}
		if err := json.Unmarshal(body, &wire); err == nil {
			if wire.Error != nil {
				return wire.Error
			}
			if len(bytes.TrimSpace(wire.Result)) > 0 {
				return emit(bytes.TrimSpace(wire.Result))
			}
		}
		return emit(bytes.TrimSpace(body))
	}

	return scanSSEStream(resp.Body, func(_ string, data []byte) error {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
			return nil
		}
		// Unwrap JSON-RPC envelope if upstream sent full JSON-RPC frames so gateway can re-wrap consistently.
		var wire struct {
			JSONRPC string          `json:"jsonrpc"`
			Result  json.RawMessage `json:"result"`
			Error   *JSONRPCError   `json:"error"`
		}
		if err := json.Unmarshal(trimmed, &wire); err == nil && wire.JSONRPC == JSONRPCVersion {
			if wire.Error != nil {
				return wire.Error
			}
			if len(bytes.TrimSpace(wire.Result)) > 0 {
				return emit(bytes.TrimSpace(wire.Result))
			}
		}
		return emit(trimmed)
	})
}

// GetTask fetches task state via tasks/get.
func (b *A2ABridge) GetTask(ctx context.Context, agent *Agent, params TaskIDParams, fwdHeaders http.Header) (*Task, error) {
	return b.doJSONRPC(ctx, agent, "tasks/get", params, fwdHeaders)
}

// CancelTask cancels a running task via tasks/cancel.
func (b *A2ABridge) CancelTask(ctx context.Context, agent *Agent, params TaskIDParams, fwdHeaders http.Header) (*Task, error) {
	return b.doJSONRPC(ctx, agent, "tasks/cancel", params, fwdHeaders)
}

// =============================================================================
// 2. Vertex AI Agent Engine Bridge ("vertex_agent")
// =============================================================================

// VertexAgentBridge adapts A2A requests to Vertex AI Agent Engine (:query / :streamQuery)
// using GCP Application Default Credentials or an explicit BearerToken override.
type VertexAgentBridge struct{}

// Type returns "vertex_agent".
func (b *VertexAgentBridge) Type() string { return AdapterVertexAgent }

func (b *VertexAgentBridge) resolveEndpoint(agent *Agent, streaming bool) (string, error) {
	suffix := ":query"
	if streaming {
		suffix = ":streamQuery"
	}

	raw := strings.TrimSpace(agent.EndpointURL)
	if raw != "" {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("%w: invalid vertex endpoint URL: %w", ErrInvalidAgentConfig, err)
		}
		switch {
		case strings.HasSuffix(u.Path, ":query"):
			u.Path = strings.TrimSuffix(u.Path, ":query") + suffix
		case strings.HasSuffix(u.Path, ":streamQuery"):
			u.Path = strings.TrimSuffix(u.Path, ":streamQuery") + suffix
		default:
			u.Path = strings.TrimRight(u.Path, "/") + suffix
		}
		if streaming {
			q := u.Query()
			if q.Get("alt") == "" {
				q.Set("alt", "sse")
				u.RawQuery = q.Encode()
			}
		}
		return u.String(), nil
	}

	cfg := agent.AdapterConfig
	project := strings.TrimSpace(cfg.ProjectID)
	location := strings.TrimSpace(cfg.Location)
	engine := strings.TrimSpace(cfg.ReasoningEngine)
	if project == "" || location == "" || engine == "" {
		return "", fmt.Errorf("%w: vertex_agent requires endpoint_url or project_id + location + reasoning_engine_id", ErrInvalidAgentConfig)
	}
	target := fmt.Sprintf("https://%s-aiplatform.googleapis.com/v1/projects/%s/locations/%s/reasoningEngines/%s%s",
		url.PathEscape(location), url.PathEscape(project), url.PathEscape(location), url.PathEscape(engine), suffix)
	if streaming {
		target += "?alt=sse"
	}
	return target, nil
}

func (b *VertexAgentBridge) resolveAuthToken(ctx context.Context, cfg AdapterConfig) (string, error) {
	if tok := strings.TrimSpace(cfg.BearerToken); tok != "" {
		return tok, nil
	}
	if tok := strings.TrimSpace(cfg.APIKey); tok != "" {
		return tok, nil
	}
	ts, err := google.DefaultTokenSource(ctx, vertexCloudScope)
	if err != nil {
		return "", fmt.Errorf("vertex_agent: failed to obtain GCP ADC credentials: %w", err)
	}
	token, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("vertex_agent: failed to mint GCP access token: %w", err)
	}
	return token.AccessToken, nil
}

func (b *VertexAgentBridge) buildPayload(agent *Agent, params SendMessageParams, fwdHeaders http.Header, streaming bool) ([]byte, error) {
	classMethod := strings.TrimSpace(agent.AdapterConfig.ClassMethod)
	if classMethod == "" {
		if streaming {
			classMethod = defaultVertexStreamOp
		} else {
			classMethod = defaultVertexMethod
		}
	}
	taskID, contextID := resolveTaskAndContextIDs(params)
	sessionID := contextID
	if sessionID == "" {
		sessionID = taskID
	}
	inputMap := map[string]any{
		"message":    ExtractMessageText(params.Message),
		"session_id": sessionID,
	}
	if uid := strings.TrimSpace(fwdHeaders.Get(HeaderA2AUserID)); uid != "" {
		inputMap["user_id"] = uid
	}
	return json.Marshal(map[string]any{
		"class_method": classMethod,
		"input":        inputMap,
	})
}

// SendMessage invokes Vertex AI Agent Engine :query and translates the output into an A2A Task.
func (b *VertexAgentBridge) SendMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header) (*Task, error) {
	endpoint, err := b.resolveEndpoint(agent, false)
	if err != nil {
		return nil, err
	}
	if _, err := safenet.ValidateHTTPURL(endpoint, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}
	token, err := b.resolveAuthToken(ctx, agent.AdapterConfig)
	if err != nil {
		return nil, err
	}
	payload, err := b.buildPayload(agent, params, fwdHeaders, false)
	if err != nil {
		return nil, err
	}

	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	client := buildSafeClient(agent.AdapterConfig, false)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("vertex_agent %q request failed: %w", agent.Name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("vertex_agent %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	taskID, contextID := resolveTaskAndContextIDs(params)
	text := extractFlexibleText(body)
	return buildCompletedTask(taskID, contextID, text, map[string]any{"adapter": AdapterVertexAgent}), nil
}

// StreamMessage invokes Vertex AI Agent Engine :streamQuery and translates SSE/NDJSON chunks into A2A events.
func (b *VertexAgentBridge) StreamMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header, emit StreamCallback) error {
	endpoint, err := b.resolveEndpoint(agent, true)
	if err != nil {
		return err
	}
	if _, err := safenet.ValidateHTTPURL(endpoint, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}
	token, err := b.resolveAuthToken(ctx, agent.AdapterConfig)
	if err != nil {
		return err
	}
	payload, err := b.buildPayload(agent, params, fwdHeaders, true)
	if err != nil {
		return err
	}

	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")

	client := buildSafeClient(agent.AdapterConfig, true)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("vertex_agent %q stream failed: %w", agent.Name, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		return fmt.Errorf("vertex_agent %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	taskID, contextID := resolveTaskAndContextIDs(params)
	artifactID := generateRuntimeID("art")
	if err := emitStatusEvent(emit, taskID, contextID, TaskStateWorking, "", false); err != nil {
		return err
	}

	chunkIdx := 0
	var combined strings.Builder
	emitChunk := func(raw []byte) error {
		text := extractFlexibleText(raw)
		if text == "" {
			return nil
		}
		combined.WriteString(text)
		appendFlag := chunkIdx > 0
		chunkIdx++
		return emitArtifactEvent(emit, taskID, contextID, artifactID, text, appendFlag, false)
	}

	if isEventStream(resp.Header.Get("Content-Type")) {
		if err := scanSSEStream(resp.Body, func(_ string, data []byte) error {
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
				return nil
			}
			return emitChunk(trimmed)
		}); err != nil {
			return err
		}
	} else {
		// Support newline-delimited JSON streams returned by Vertex :streamQuery.
		scanner := bufio.NewScanner(&io.LimitedReader{R: resp.Body, N: maxTotalSSEBytes})
		scanner.Buffer(make([]byte, initialSSEScanBytes), maxSSEScanBytes)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			if err := emitChunk(line); err != nil {
				return err
			}
		}
		if err := scanner.Err(); err != nil {
			return err
		}
	}

	return emitStatusEvent(emit, taskID, contextID, TaskStateCompleted, combined.String(), true)
}

// GetTask is not supported by stateless Vertex :query endpoints.
func (b *VertexAgentBridge) GetTask(_ context.Context, _ *Agent, params TaskIDParams, _ http.Header) (*Task, error) {
	return nil, &JSONRPCError{Code: ErrCodeTaskNotFound, Message: fmt.Sprintf("task %q not found on vertex_agent", params.ID)}
}

// CancelTask marks cancellation as unsupported on stateless Vertex :query endpoints.
func (b *VertexAgentBridge) CancelTask(_ context.Context, _ *Agent, params TaskIDParams, _ http.Header) (*Task, error) {
	return nil, &JSONRPCError{Code: ErrCodeMethodNotFound, Message: fmt.Sprintf("tasks/cancel not supported by vertex_agent for task %q", params.ID)}
}

// =============================================================================
// 3. AWS Bedrock AgentCore / Agent Runtime Bridge ("bedrock_agentcore")
// =============================================================================

// BedrockAgentCoreBridge invokes AWS Bedrock AgentCore / Agent Runtime endpoints
// with real AWS Signature Version 4 (SigV4) request signing.
type BedrockAgentCoreBridge struct{}

// Type returns "bedrock_agentcore".
func (b *BedrockAgentCoreBridge) Type() string { return AdapterBedrockAgentCore }

func (b *BedrockAgentCoreBridge) resolveEndpoint(agent *Agent) (string, string, string, error) {
	cfg := agent.AdapterConfig
	region := strings.TrimSpace(cfg.AWSRegion)
	if region == "" {
		region = defaultAWSRegion
	}
	service := strings.TrimSpace(cfg.AWSService)
	if service == "" {
		service = defaultAWSService
	}

	if raw := strings.TrimSpace(agent.EndpointURL); raw != "" {
		return raw, region, service, nil
	}
	arn := strings.TrimSpace(cfg.AgentRuntimeARN)
	if arn == "" {
		return "", "", "", fmt.Errorf("%w: bedrock_agentcore requires endpoint_url or agent_runtime_arn", ErrInvalidAgentConfig)
	}
	endpoint := fmt.Sprintf("https://bedrock-agentcore.%s.amazonaws.com/runtimes/%s/invocations",
		url.PathEscape(region), url.PathEscape(arn))
	if q := strings.TrimSpace(cfg.Qualifier); q != "" {
		endpoint += "?qualifier=" + url.QueryEscape(q)
	}
	return endpoint, region, service, nil
}

func (b *BedrockAgentCoreBridge) resolveCredentials(ctx context.Context, cfg AdapterConfig, region string) (aws.Credentials, error) {
	if strings.TrimSpace(cfg.AWSAccessKeyID) != "" && strings.TrimSpace(cfg.AWSSecretAccessKey) != "" {
		return aws.Credentials{
			AccessKeyID:     strings.TrimSpace(cfg.AWSAccessKeyID),
			SecretAccessKey: strings.TrimSpace(cfg.AWSSecretAccessKey),
			SessionToken:    strings.TrimSpace(cfg.AWSSessionToken),
		}, nil
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("bedrock_agentcore: failed to load AWS config: %w", err)
	}
	creds, err := awsCfg.Credentials.Retrieve(ctx)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("bedrock_agentcore: failed to retrieve AWS credentials: %w", err)
	}
	return creds, nil
}

func (b *BedrockAgentCoreBridge) signAndDo(
	ctx context.Context,
	agent *Agent,
	params SendMessageParams,
	fwdHeaders http.Header,
	streaming bool,
) (*http.Response, string, string, error) {
	endpoint, region, service, err := b.resolveEndpoint(agent)
	if err != nil {
		return nil, "", "", err
	}
	if _, err := safenet.ValidateHTTPURL(endpoint, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return nil, "", "", fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}

	creds, err := b.resolveCredentials(ctx, agent.AdapterConfig, region)
	if err != nil {
		return nil, "", "", err
	}

	taskID, contextID := resolveTaskAndContextIDs(params)
	sessionID := contextID
	if sessionID == "" {
		sessionID = taskID
	}

	text := ExtractMessageText(params.Message)
	bodyBytes, err := json.Marshal(map[string]any{
		"prompt":    text,
		"inputText": text,
		"sessionId": sessionID,
		"stream":    streaming,
	})
	if err != nil {
		return nil, "", "", err
	}

	payloadSum := sha256.Sum256(bodyBytes)
	payloadHash := hex.EncodeToString(payloadSum[:])

	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, "", "", err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return nil, "", "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if streaming {
		httpReq.Header.Set("Accept", "text/event-stream, application/json")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	httpReq.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if sessionID != "" {
		httpReq.Header.Set("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id", sessionID)
	}

	signer := v4.NewSigner()
	if err := signer.SignHTTP(ctx, creds, httpReq, payloadHash, service, region, time.Now().UTC()); err != nil {
		return nil, "", "", fmt.Errorf("bedrock_agentcore: SigV4 signing failed: %w", err)
	}

	client := buildSafeClient(agent.AdapterConfig, streaming)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, "", "", fmt.Errorf("bedrock_agentcore %q request failed: %w", agent.Name, err)
	}
	return resp, taskID, contextID, nil
}

// SendMessage invokes Bedrock AgentCore synchronously with SigV4 signing and returns an A2A Task.
func (b *BedrockAgentCoreBridge) SendMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header) (*Task, error) {
	resp, taskID, contextID, err := b.signAndDo(ctx, agent, params, fwdHeaders, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("bedrock_agentcore %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	text := extractFlexibleText(body)
	return buildCompletedTask(taskID, contextID, text, map[string]any{"adapter": AdapterBedrockAgentCore}), nil
}

// StreamMessage invokes Bedrock AgentCore with SigV4 signing and translates SSE/JSON responses into A2A events.
func (b *BedrockAgentCoreBridge) StreamMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header, emit StreamCallback) error {
	resp, taskID, contextID, err := b.signAndDo(ctx, agent, params, fwdHeaders, true)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		return fmt.Errorf("bedrock_agentcore %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	artifactID := generateRuntimeID("art")
	if err := emitStatusEvent(emit, taskID, contextID, TaskStateWorking, "", false); err != nil {
		return err
	}

	var combined strings.Builder
	chunkIdx := 0
	if isEventStream(resp.Header.Get("Content-Type")) {
		if err := scanSSEStream(resp.Body, func(_ string, data []byte) error {
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
				return nil
			}
			text := extractFlexibleText(trimmed)
			if text == "" {
				return nil
			}
			combined.WriteString(text)
			appendFlag := chunkIdx > 0
			chunkIdx++
			return emitArtifactEvent(emit, taskID, contextID, artifactID, text, appendFlag, false)
		}); err != nil {
			return err
		}
	} else {
		body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
		if err != nil {
			return err
		}
		text := extractFlexibleText(body)
		combined.WriteString(text)
		if text != "" {
			if err := emitArtifactEvent(emit, taskID, contextID, artifactID, text, false, true); err != nil {
				return err
			}
		}
	}

	return emitStatusEvent(emit, taskID, contextID, TaskStateCompleted, combined.String(), true)
}

// GetTask returns task not found on synchronous Bedrock AgentCore invocation endpoints.
func (b *BedrockAgentCoreBridge) GetTask(_ context.Context, _ *Agent, params TaskIDParams, _ http.Header) (*Task, error) {
	return nil, &JSONRPCError{Code: ErrCodeTaskNotFound, Message: fmt.Sprintf("task %q not found on bedrock_agentcore", params.ID)}
}

// CancelTask returns method not found for Bedrock AgentCore runtime invocations.
func (b *BedrockAgentCoreBridge) CancelTask(_ context.Context, _ *Agent, params TaskIDParams, _ http.Header) (*Task, error) {
	return nil, &JSONRPCError{Code: ErrCodeMethodNotFound, Message: fmt.Sprintf("tasks/cancel not supported by bedrock_agentcore for task %q", params.ID)}
}

// =============================================================================
// 4. LangGraph Server Bridge ("langgraph")
// =============================================================================

// LangGraphBridge translates A2A calls to LangGraph Server (/runs/wait and /runs/stream).
type LangGraphBridge struct{}

// Type returns "langgraph".
func (b *LangGraphBridge) Type() string { return AdapterLangGraph }

func (b *LangGraphBridge) resolveRunURL(agent *Agent, contextID, suffix string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(agent.EndpointURL), "/")
	if base == "" {
		return "", fmt.Errorf("%w: langgraph requires endpoint_url", ErrInvalidAgentConfig)
	}
	threadID := strings.TrimSpace(contextID)
	if threadID == "" {
		threadID = strings.TrimSpace(agent.AdapterConfig.ThreadID)
	}
	if threadID != "" {
		return base + "/threads/" + url.PathEscape(threadID) + "/runs/" + suffix, nil
	}
	return base + "/runs/" + suffix, nil
}

func (b *LangGraphBridge) applyLangGraphAuth(req *http.Request, cfg AdapterConfig) {
	if key := strings.TrimSpace(cfg.APIKey); key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	if tok := strings.TrimSpace(cfg.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

// SendMessage invokes LangGraph /runs/wait and converts the final assistant message into an A2A Task.
func (b *LangGraphBridge) SendMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header) (*Task, error) {
	taskID, contextID := resolveTaskAndContextIDs(params)
	targetURL, err := b.resolveRunURL(agent, contextID, "wait")
	if err != nil {
		return nil, err
	}
	if _, err := safenet.ValidateHTTPURL(targetURL, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}

	assistantID := strings.TrimSpace(agent.AdapterConfig.AssistantID)
	if assistantID == "" {
		assistantID = agent.Name
	}

	reqBody, err := json.Marshal(map[string]any{
		"assistant_id": assistantID,
		"input": map[string]any{
			"messages": []map[string]any{
				{
					"role":    "user",
					"content": ExtractMessageText(params.Message),
				},
			},
		},
	})
	if err != nil {
		return nil, err
	}

	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return nil, err
	}
	b.applyLangGraphAuth(httpReq, agent.AdapterConfig)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	client := buildSafeClient(agent.AdapterConfig, false)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("langgraph %q /runs/wait failed: %w", agent.Name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("langgraph %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	text := extractLangGraphText(body)
	return buildCompletedTask(taskID, contextID, text, map[string]any{"adapter": AdapterLangGraph}), nil
}

// StreamMessage invokes LangGraph /runs/stream and translates SSE frames into A2A Task events.
func (b *LangGraphBridge) StreamMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header, emit StreamCallback) error {
	taskID, contextID := resolveTaskAndContextIDs(params)
	targetURL, err := b.resolveRunURL(agent, contextID, "stream")
	if err != nil {
		return err
	}
	if _, err := safenet.ValidateHTTPURL(targetURL, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}

	assistantID := strings.TrimSpace(agent.AdapterConfig.AssistantID)
	if assistantID == "" {
		assistantID = agent.Name
	}

	reqBody, err := json.Marshal(map[string]any{
		"assistant_id": assistantID,
		"input": map[string]any{
			"messages": []map[string]any{
				{
					"role":    "user",
					"content": ExtractMessageText(params.Message),
				},
			},
		},
		"stream_mode": []string{"messages", "values"},
	})
	if err != nil {
		return err
	}

	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return err
	}
	b.applyLangGraphAuth(httpReq, agent.AdapterConfig)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")

	client := buildSafeClient(agent.AdapterConfig, true)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("langgraph %q /runs/stream failed: %w", agent.Name, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		return fmt.Errorf("langgraph %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	artifactID := generateRuntimeID("art")
	if err := emitStatusEvent(emit, taskID, contextID, TaskStateWorking, "", false); err != nil {
		return err
	}

	var lastText string
	var chunkIdx int
	err = scanSSEStream(resp.Body, func(eventName string, data []byte) error {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || eventName == "metadata" || eventName == "end" {
			return nil
		}
		if eventName == "error" {
			return fmt.Errorf("langgraph upstream error: %s", extractFlexibleText(trimmed))
		}
		text := extractLangGraphText(trimmed)
		if text == "" {
			return nil
		}
		lastText = text
		appendFlag := chunkIdx > 0
		chunkIdx++
		return emitArtifactEvent(emit, taskID, contextID, artifactID, text, appendFlag, false)
	})
	if err != nil {
		return err
	}

	return emitStatusEvent(emit, taskID, contextID, TaskStateCompleted, lastText, true)
}

// GetTask queries LangGraph thread run status if a thread_id is configured.
func (b *LangGraphBridge) GetTask(ctx context.Context, agent *Agent, params TaskIDParams, fwdHeaders http.Header) (*Task, error) {
	base := strings.TrimRight(strings.TrimSpace(agent.EndpointURL), "/")
	threadID := strings.TrimSpace(agent.AdapterConfig.ThreadID)
	if base == "" || threadID == "" || strings.TrimSpace(params.ID) == "" {
		return nil, &JSONRPCError{Code: ErrCodeTaskNotFound, Message: "task lookup requires thread_id and run id"}
	}
	targetURL := base + "/threads/" + url.PathEscape(threadID) + "/runs/" + url.PathEscape(params.ID)
	if _, err := safenet.ValidateHTTPURL(targetURL, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return nil, err
	}
	b.applyLangGraphAuth(httpReq, agent.AdapterConfig)

	client := buildSafeClient(agent.AdapterConfig, false)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()
	body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, &JSONRPCError{Code: ErrCodeTaskNotFound, Message: "task not found"}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("langgraph %q returned HTTP %d", agent.Name, resp.StatusCode)
	}
	return buildCompletedTask(params.ID, threadID, extractLangGraphText(body), map[string]any{"adapter": AdapterLangGraph}), nil
}

// CancelTask cancels a LangGraph run.
func (b *LangGraphBridge) CancelTask(ctx context.Context, agent *Agent, params TaskIDParams, fwdHeaders http.Header) (*Task, error) {
	base := strings.TrimRight(strings.TrimSpace(agent.EndpointURL), "/")
	threadID := strings.TrimSpace(agent.AdapterConfig.ThreadID)
	if base == "" || strings.TrimSpace(params.ID) == "" {
		return nil, &JSONRPCError{Code: ErrCodeTaskNotFound, Message: "task id is required"}
	}
	var targetURL string
	if threadID != "" {
		targetURL = base + "/threads/" + url.PathEscape(threadID) + "/runs/" + url.PathEscape(params.ID) + "/cancel"
	} else {
		targetURL = base + "/runs/" + url.PathEscape(params.ID) + "/cancel"
	}
	if _, err := safenet.ValidateHTTPURL(targetURL, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, nil)
	if err != nil {
		return nil, err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return nil, err
	}
	b.applyLangGraphAuth(httpReq, agent.AdapterConfig)

	client := buildSafeClient(agent.AdapterConfig, false)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("langgraph %q cancel returned HTTP %d", agent.Name, resp.StatusCode)
	}
	return &Task{
		ID:        params.ID,
		ContextID: threadID,
		Status: TaskStatus{
			State:     TaskStateCanceled,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		},
	}, nil
}

// =============================================================================
// 5. Azure AI Foundry Agents API Bridge ("azure_foundry")
// =============================================================================

// AzureFoundryBridge adapts A2A calls to Azure AI Foundry Agents API using
// api-key or Bearer token authentication.
type AzureFoundryBridge struct{}

// Type returns "azure_foundry".
func (b *AzureFoundryBridge) Type() string { return AdapterAzureFoundry }

func (b *AzureFoundryBridge) resolveURL(agent *Agent) (string, error) {
	raw := strings.TrimSpace(agent.EndpointURL)
	if raw == "" {
		return "", fmt.Errorf("%w: azure_foundry requires endpoint_url", ErrInvalidAgentConfig)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: invalid azure_foundry URL: %w", ErrInvalidAgentConfig, err)
	}
	q := u.Query()
	if q.Get("api-version") == "" {
		ver := strings.TrimSpace(agent.AdapterConfig.APIVersion)
		if ver == "" {
			ver = defaultAzureVersion
		}
		q.Set("api-version", ver)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func (b *AzureFoundryBridge) applyAzureAuth(req *http.Request, cfg AdapterConfig) error {
	key := strings.TrimSpace(cfg.APIKey)
	tok := strings.TrimSpace(cfg.BearerToken)
	if key == "" && tok == "" && req.Header.Get("api-key") == "" && req.Header.Get("Authorization") == "" {
		return fmt.Errorf("%w: azure_foundry requires api_key or bearer_token", ErrInvalidAgentConfig)
	}
	if key != "" {
		req.Header.Set("api-key", key)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return nil
}

func (b *AzureFoundryBridge) buildPayload(agent *Agent, params SendMessageParams, streaming bool) ([]byte, error) {
	agentID := strings.TrimSpace(agent.AdapterConfig.AgentID)
	if agentID == "" {
		agentID = agent.Name
	}
	text := ExtractMessageText(params.Message)
	return json.Marshal(map[string]any{
		"assistant_id": agentID,
		"agent_id":     agentID,
		"input":        text,
		"messages": []map[string]any{
			{
				"role":    "user",
				"content": text,
			},
		},
		"stream": streaming,
	})
}

// SendMessage invokes Azure AI Foundry Agents API and converts the response into an A2A Task.
func (b *AzureFoundryBridge) SendMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header) (*Task, error) {
	targetURL, err := b.resolveURL(agent)
	if err != nil {
		return nil, err
	}
	if _, err := safenet.ValidateHTTPURL(targetURL, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}
	payload, err := b.buildPayload(agent, params, false)
	if err != nil {
		return nil, err
	}

	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return nil, err
	}
	if err := b.applyAzureAuth(httpReq, agent.AdapterConfig); err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	client := buildSafeClient(agent.AdapterConfig, false)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("azure_foundry %q request failed: %w", agent.Name, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("azure_foundry %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	taskID, contextID := resolveTaskAndContextIDs(params)
	text := extractFlexibleText(body)
	return buildCompletedTask(taskID, contextID, text, map[string]any{"adapter": AdapterAzureFoundry}), nil
}

// StreamMessage invokes Azure AI Foundry Agents API with streaming and translates SSE deltas into A2A events.
func (b *AzureFoundryBridge) StreamMessage(ctx context.Context, agent *Agent, params SendMessageParams, fwdHeaders http.Header, emit StreamCallback) error {
	targetURL, err := b.resolveURL(agent)
	if err != nil {
		return err
	}
	if _, err := safenet.ValidateHTTPURL(targetURL, agent.AdapterConfig.AllowPrivateNetworks); err != nil {
		return fmt.Errorf("%w: %w", ErrBlockedURL, err)
	}
	payload, err := b.buildPayload(agent, params, true)
	if err != nil {
		return err
	}

	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if err := applyForwardAndAdapterHeaders(httpReq, agent.AdapterConfig, fwdHeaders); err != nil {
		return err
	}
	if err := b.applyAzureAuth(httpReq, agent.AdapterConfig); err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")

	client := buildSafeClient(agent.AdapterConfig, true)
	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and executed via safenet.SafeHTTPClient
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("azure_foundry %q stream failed: %w", agent.Name, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		return fmt.Errorf("azure_foundry %q returned HTTP %d", agent.Name, resp.StatusCode)
	}

	taskID, contextID := resolveTaskAndContextIDs(params)
	artifactID := generateRuntimeID("art")
	if err := emitStatusEvent(emit, taskID, contextID, TaskStateWorking, "", false); err != nil {
		return err
	}

	var combined strings.Builder
	chunkIdx := 0
	if isEventStream(resp.Header.Get("Content-Type")) {
		if err := scanSSEStream(resp.Body, func(_ string, data []byte) error {
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
				return nil
			}
			text := extractFlexibleText(trimmed)
			if text == "" {
				return nil
			}
			combined.WriteString(text)
			appendFlag := chunkIdx > 0
			chunkIdx++
			return emitArtifactEvent(emit, taskID, contextID, artifactID, text, appendFlag, false)
		}); err != nil {
			return err
		}
	} else {
		body, err := readBoundedBody(resp.Body, MaxUpstreamResponseBytes)
		if err != nil {
			return err
		}
		text := extractFlexibleText(body)
		combined.WriteString(text)
		if text != "" {
			if err := emitArtifactEvent(emit, taskID, contextID, artifactID, text, false, true); err != nil {
				return err
			}
		}
	}

	return emitStatusEvent(emit, taskID, contextID, TaskStateCompleted, combined.String(), true)
}

// GetTask returns task not found on synchronous Azure AI Foundry endpoints.
func (b *AzureFoundryBridge) GetTask(_ context.Context, _ *Agent, params TaskIDParams, _ http.Header) (*Task, error) {
	return nil, &JSONRPCError{Code: ErrCodeTaskNotFound, Message: fmt.Sprintf("task %q not found on azure_foundry", params.ID)}
}

// CancelTask returns method not found for Azure AI Foundry bridge.
func (b *AzureFoundryBridge) CancelTask(_ context.Context, _ *Agent, params TaskIDParams, _ http.Header) (*Task, error) {
	return nil, &JSONRPCError{Code: ErrCodeMethodNotFound, Message: fmt.Sprintf("tasks/cancel not supported by azure_foundry for task %q", params.ID)}
}

// =============================================================================
// Shared SSE scanner and flexible upstream response text extraction
// =============================================================================

func scanSSEStream(r io.Reader, onEvent func(eventName string, data []byte) error) error {
	if r == nil {
		return errors.New("stream reader is nil")
	}
	lr := &io.LimitedReader{R: r, N: maxTotalSSEBytes + 1}
	scanner := bufio.NewScanner(lr)
	scanner.Buffer(make([]byte, initialSSEScanBytes), maxSSEScanBytes)

	var eventName string
	var dataLines []string

	flush := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			return nil
		}
		joined := strings.Join(dataLines, "\n")
		ev := eventName
		dataLines = dataLines[:0]
		eventName = ""
		return onEvent(ev, []byte(joined))
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if lr.N <= 0 {
		return fmt.Errorf("upstream SSE stream exceeded maximum size (%d bytes)", maxTotalSSEBytes)
	}
	return flush()
}

func extractLangGraphText(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	// LangGraph "messages" stream mode often emits [messageObject, metadata].
	var arr []any
	if err := json.Unmarshal(trimmed, &arr); err == nil && len(arr) > 0 {
		if first, ok := arr[0].(map[string]any); ok {
			if txt := extractTextFromMap(first); txt != "" {
				return txt
			}
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		if msgs, ok := obj["messages"].([]any); ok && len(msgs) > 0 {
			for i := len(msgs) - 1; i >= 0; i-- {
				if m, ok := msgs[i].(map[string]any); ok {
					role, _ := m["role"].(string)
					msgType, _ := m["type"].(string)
					if role == "assistant" || role == "ai" || msgType == "ai" || role == "" {
						if txt := extractTextFromMap(m); txt != "" {
							return txt
						}
					}
				}
			}
		}
		if txt := extractTextFromMap(obj); txt != "" {
			return txt
		}
	}
	return extractFlexibleText(trimmed)
}

func extractFlexibleText(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var asStr string
	if err := json.Unmarshal(trimmed, &asStr); err == nil {
		return asStr
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		if txt := extractTextFromMap(obj); txt != "" {
			return txt
		}
	}
	return string(trimmed)
}

func extractTextFromMap(obj map[string]any) string {
	if obj == nil {
		return ""
	}
	// Direct string fields in priority order.
	for _, key := range []string{"output_text", "text", "completion", "response", "output", "content", "delta", "message"} {
		if val, ok := obj[key]; ok {
			switch typed := val.(type) {
			case string:
				if typed != "" {
					return typed
				}
			case map[string]any:
				if nested := extractTextFromMap(typed); nested != "" {
					return nested
				}
			case []any:
				if joined := extractTextFromSlice(typed); joined != "" {
					return joined
				}
			}
		}
	}
	// OpenAI/Azure choices[].message.content or choices[].delta.content
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if first, ok := choices[0].(map[string]any); ok {
			if txt := extractTextFromMap(first); txt != "" {
				return txt
			}
		}
	}
	// Messages array
	if msgs, ok := obj["messages"].([]any); ok && len(msgs) > 0 {
		for i := len(msgs) - 1; i >= 0; i-- {
			if m, ok := msgs[i].(map[string]any); ok {
				if txt := extractTextFromMap(m); txt != "" {
					return txt
				}
			}
		}
	}
	// Content parts array
	if parts, ok := obj["parts"].([]any); ok && len(parts) > 0 {
		if joined := extractTextFromSlice(parts); joined != "" {
			return joined
		}
	}
	return ""
}

func extractTextFromSlice(items []any) string {
	var parts []string
	for _, item := range items {
		switch typed := item.(type) {
		case string:
			if typed != "" {
				parts = append(parts, typed)
			}
		case map[string]any:
			if txt := extractTextFromMap(typed); txt != "" {
				parts = append(parts, txt)
			}
		}
	}
	return strings.Join(parts, "")
}
