package security

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/store"
)

// AuditEventType represents different types of audit events
type AuditEventType string

const (
	AuditEventRequest        AuditEventType = "request"
	AuditEventAuthentication AuditEventType = "authentication"
	AuditEventAuthorization  AuditEventType = "authorization"
	AuditEventPIIDetection   AuditEventType = "pii_detection"
	AuditEventRateLimit      AuditEventType = "rate_limit"
	AuditEventError          AuditEventType = "error"
	AuditEventConfiguration  AuditEventType = "configuration"
	AuditEventDataAccess     AuditEventType = "data_access"
	AuditEventSecurityEvent  AuditEventType = "security_event"
)

// AuditSeverity represents the severity level of audit events
type AuditSeverity string

const (
	AuditSeverityInfo     AuditSeverity = "info"
	AuditSeverityWarning  AuditSeverity = "warning"
	AuditSeverityError    AuditSeverity = "error"
	AuditSeverityCritical AuditSeverity = "critical"
)

// AuditEvent represents a single audit event
type AuditEvent struct {
	ID         string                 `json:"id"`
	Timestamp  time.Time              `json:"timestamp"`
	Type       AuditEventType         `json:"type"`
	Severity   AuditSeverity          `json:"severity"`
	UserID     string                 `json:"user_id,omitempty"`
	SessionID  string                 `json:"session_id,omitempty"`
	IPAddress  string                 `json:"ip_address,omitempty"`
	UserAgent  string                 `json:"user_agent,omitempty"`
	Endpoint   string                 `json:"endpoint,omitempty"`
	Method     string                 `json:"method,omitempty"`
	StatusCode int                    `json:"status_code,omitempty"`
	Message    string                 `json:"message"`
	Details    map[string]interface{} `json:"details,omitempty"`
	RequestID  string                 `json:"request_id,omitempty"`
	Duration   time.Duration          `json:"duration,omitempty"`
	ErrorCode  string                 `json:"error_code,omitempty"`
	Resource   string                 `json:"resource,omitempty"`
	Action     string                 `json:"action,omitempty"`
	Result     string                 `json:"result,omitempty"`
	Metadata   map[string]string      `json:"metadata,omitempty"`
}

// AuditConfig configures audit logging behavior
type AuditConfig struct {
	// Enable audit logging
	Enabled bool `yaml:"enabled"`

	// Log file path (optional, will use structured logging if not set)
	LogFile string `yaml:"log_file,omitempty"`

	// Minimum severity level to log
	MinSeverity AuditSeverity `yaml:"min_severity"`

	// Include request/response bodies (security risk!)
	IncludeBodies bool `yaml:"include_bodies"`

	// Include IP addresses and user agents
	IncludeClientInfo bool `yaml:"include_client_info"`

	// Specific event types to audit
	EventTypes []AuditEventType `yaml:"event_types,omitempty"`

	// Buffer size for async logging
	BufferSize int `yaml:"buffer_size"`

	// Flush interval for batched logging
	FlushInterval time.Duration `yaml:"flush_interval"`

	// Retention period for audit logs
	RetentionPeriod time.Duration `yaml:"retention_period"`

	// External audit destinations
	Destinations []AuditDestination `yaml:"destinations,omitempty"`
}

// AuditDestination represents an external audit destination
type AuditDestination struct {
	Name                 string            `yaml:"name" json:"name"`
	Type                 string            `yaml:"type" json:"type"` // "syslog", "webhook", "file", "elasticsearch"
	Endpoint             string            `yaml:"endpoint" json:"endpoint"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Options              map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
	Format               string            `yaml:"format" json:"format"` // "json", "ocsf", "cef", "leef"
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
}

// AuditStoreSink persists audit events into the tamper-evident SQL audit_logs table.
// *store.Store satisfies this interface directly.
type AuditStoreSink interface {
	InsertAuditLog(ctx context.Context, entry *store.AuditLog) error
}

// RedactedPIIDetection records metadata about a PII match without exposing raw PII values.
type RedactedPIIDetection struct {
	Type       PIIType `json:"type"`
	Position   int     `json:"position"`
	Length     int     `json:"length"`
	Confidence float64 `json:"confidence"`
	Pattern    string  `json:"pattern"`
}

const (
	defaultAuditWebhookTimeout    = 5 * time.Second
	defaultAuditWebhookRetries    = 2
	defaultAuditSyslogTimeout     = 3 * time.Second
	defaultElasticsearchIndexName = "ogem-audit"
	auditWebhookBaseBackoff       = 50 * time.Millisecond
)

// AuditLogger handles security audit logging
type AuditLogger struct {
	config       *AuditConfig
	logger       *zap.SugaredLogger
	eventChan    chan AuditEvent
	destinations []AuditDestination
	stopChan     chan struct{}
	doneChan     chan struct{}
	stopOnce     sync.Once
	closed       atomic.Bool

	fileMu           sync.Mutex
	sinkMu           sync.RWMutex
	storeSink        AuditStoreSink
	publicTransport  *http.Transport
	privateTransport *http.Transport
	hostname         string
}

// NewAuditLogger creates a new audit logger
func NewAuditLogger(config *AuditConfig, logger *zap.SugaredLogger) *AuditLogger {
	if config == nil {
		config = DefaultAuditConfig()
	}

	bufSize := config.BufferSize
	if bufSize <= 0 {
		bufSize = 1000
	}

	hostname, err := os.Hostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		hostname = "ogem"
	}

	auditor := &AuditLogger{
		config:           config,
		logger:           logger,
		eventChan:        make(chan AuditEvent, bufSize),
		destinations:     append([]AuditDestination(nil), config.Destinations...),
		stopChan:         make(chan struct{}),
		publicTransport:  guardrails.SafeTransport(false),
		privateTransport: guardrails.SafeTransport(true),
		hostname:         hostname,
	}

	// Start async processing if enabled
	if config.Enabled {
		auditor.doneChan = make(chan struct{})
		go auditor.processEvents()
	}

	return auditor
}

// SetStore attaches a SQL AuditStoreSink (such as *store.Store) so every processed
// audit event is also persisted into the tamper-evident SQL audit_logs hash chain.
func (a *AuditLogger) SetStore(sink AuditStoreSink) {
	if a == nil {
		return
	}
	a.sinkMu.Lock()
	a.storeSink = sink
	a.sinkMu.Unlock()
}

func (a *AuditLogger) getStoreSink() AuditStoreSink {
	if a == nil {
		return nil
	}
	a.sinkMu.RLock()
	sink := a.storeSink
	a.sinkMu.RUnlock()
	return sink
}

// Close stops the background event processor and flushes pending events idempotently.
func (a *AuditLogger) Close() error {
	if a == nil {
		return nil
	}
	a.stopOnce.Do(func() {
		a.closed.Store(true)
		if a.stopChan != nil {
			close(a.stopChan)
		}
	})
	if a.doneChan != nil {
		<-a.doneChan
	}
	if a.publicTransport != nil {
		a.publicTransport.CloseIdleConnections()
	}
	if a.privateTransport != nil {
		a.privateTransport.CloseIdleConnections()
	}
	return nil
}

// DefaultAuditConfig returns default audit configuration
func DefaultAuditConfig() *AuditConfig {
	return &AuditConfig{
		Enabled:           true,
		MinSeverity:       AuditSeverityInfo,
		IncludeBodies:     false,
		IncludeClientInfo: true,
		EventTypes: []AuditEventType{
			AuditEventAuthentication,
			AuditEventAuthorization,
			AuditEventPIIDetection,
			AuditEventRateLimit,
			AuditEventError,
			AuditEventSecurityEvent,
			AuditEventConfiguration,
		},
		BufferSize:      1000,
		FlushInterval:   5 * time.Second,
		RetentionPeriod: 90 * 24 * time.Hour, // 90 days
	}
}

// LogEvent logs an audit event
func (a *AuditLogger) LogEvent(event AuditEvent) {
	if a == nil || a.config == nil || !a.config.Enabled || a.closed.Load() {
		return
	}

	// Check severity filter
	if !a.shouldLogSeverity(event.Severity) {
		return
	}

	// Check event type filter
	if !a.shouldLogEventType(event.Type) {
		return
	}

	// Set timestamp if not provided
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}

	// Generate ID if not provided
	if event.ID == "" {
		event.ID = generateEventID()
	}

	// Send to async processor
	select {
	case a.eventChan <- event:
		// Event queued successfully
	default:
		// Buffer full, log synchronously to avoid losing critical events
		a.processEvent(event)
	}
}

// LogEventSync processes an audit event synchronously before returning.
// Use this for low-volume, high-value control-plane mutations (keys, orgs, teams,
// users, config reloads) so records are durably committed into the tamper-evident
// SQL hash chain and external sinks before the HTTP response completes.
func (a *AuditLogger) LogEventSync(event AuditEvent) {
	if a == nil || a.config == nil || !a.config.Enabled || a.closed.Load() {
		return
	}
	if !a.shouldLogSeverity(event.Severity) {
		return
	}
	if !a.shouldLogEventType(event.Type) {
		return
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	if event.ID == "" {
		event.ID = generateEventID()
	}
	a.processEvent(event)
}

// LogRequest logs a request audit event
func (a *AuditLogger) LogRequest(ctx context.Context, method, endpoint string, statusCode int, duration time.Duration, details map[string]interface{}) {
	event := AuditEvent{
		Type:       AuditEventRequest,
		Severity:   a.getRequestSeverity(statusCode),
		Method:     method,
		Endpoint:   endpoint,
		StatusCode: statusCode,
		Duration:   duration,
		Message:    fmt.Sprintf("%s %s - %d", method, endpoint, statusCode),
		Details:    details,
	}

	// Extract context information
	a.enrichEventFromContext(ctx, &event)
	a.LogEvent(event)
}

// LogAuthentication logs an authentication audit event
func (a *AuditLogger) LogAuthentication(ctx context.Context, userID, method string, success bool, reason string) {
	severity := AuditSeverityInfo
	result := "success"
	if !success {
		severity = AuditSeverityWarning
		result = "failure"
	}

	event := AuditEvent{
		Type:     AuditEventAuthentication,
		Severity: severity,
		UserID:   userID,
		Method:   method,
		Result:   result,
		Message:  fmt.Sprintf("Authentication %s for user %s via %s", result, userID, method),
		Details: map[string]interface{}{
			"reason": reason,
		},
	}

	a.enrichEventFromContext(ctx, &event)
	a.LogEvent(event)
}

// LogAuthorization logs an authorization audit event
func (a *AuditLogger) LogAuthorization(ctx context.Context, userID, resource, action string, allowed bool, reason string) {
	severity := AuditSeverityInfo
	result := "allowed"
	if !allowed {
		severity = AuditSeverityWarning
		result = "denied"
	}

	event := AuditEvent{
		Type:     AuditEventAuthorization,
		Severity: severity,
		UserID:   userID,
		Resource: resource,
		Action:   action,
		Result:   result,
		Message:  fmt.Sprintf("Authorization %s for user %s on %s:%s", result, userID, resource, action),
		Details: map[string]interface{}{
			"reason": reason,
		},
	}

	a.enrichEventFromContext(ctx, &event)
	a.LogEvent(event)
}

// LogPIIDetection logs a PII detection audit event without ever recording raw PII values.
func (a *AuditLogger) LogPIIDetection(ctx context.Context, detections []PIIDetection, masked bool) {
	types := make([]string, len(detections))
	redacted := make([]RedactedPIIDetection, len(detections))
	for i, d := range detections {
		types[i] = string(d.Type)
		redacted[i] = RedactedPIIDetection{
			Type:       d.Type,
			Position:   d.Position,
			Length:     d.Length,
			Confidence: d.Confidence,
			Pattern:    d.Pattern,
		}
	}

	event := AuditEvent{
		Type:     AuditEventPIIDetection,
		Severity: AuditSeverityWarning,
		Message:  fmt.Sprintf("PII detected: %d instances of types %v", len(detections), types),
		Details: map[string]interface{}{
			"detection_count": len(detections),
			"pii_types":       types,
			"masked":          masked,
			"detections":      redacted,
		},
	}

	a.enrichEventFromContext(ctx, &event)
	a.LogEvent(event)
}

// LogRateLimit logs a rate limit audit event
func (a *AuditLogger) LogRateLimit(ctx context.Context, userID, endpoint string, limit, current int, windowDuration time.Duration) {
	event := AuditEvent{
		Type:     AuditEventRateLimit,
		Severity: AuditSeverityWarning,
		UserID:   userID,
		Endpoint: endpoint,
		Message:  fmt.Sprintf("Rate limit exceeded for user %s on %s: %d/%d", userID, endpoint, current, limit),
		Details: map[string]interface{}{
			"limit":           limit,
			"current":         current,
			"window_duration": windowDuration,
		},
	}

	a.enrichEventFromContext(ctx, &event)
	a.LogEvent(event)
}

// LogError logs an error audit event
func (a *AuditLogger) LogError(ctx context.Context, errorCode, message string, details map[string]interface{}) {
	event := AuditEvent{
		Type:      AuditEventError,
		Severity:  AuditSeverityError,
		ErrorCode: errorCode,
		Message:   message,
		Details:   details,
	}

	a.enrichEventFromContext(ctx, &event)
	a.LogEvent(event)
}

// LogSecurityEvent logs a security-related audit event
func (a *AuditLogger) LogSecurityEvent(ctx context.Context, eventType, message string, severity AuditSeverity, details map[string]interface{}) {
	event := AuditEvent{
		Type:     AuditEventSecurityEvent,
		Severity: severity,
		Message:  message,
		Details:  details,
	}

	if details == nil {
		event.Details = make(map[string]interface{})
	}
	event.Details["security_event_type"] = eventType

	a.enrichEventFromContext(ctx, &event)
	a.LogEvent(event)
}

// LogConfigurationChange logs a configuration change audit event
func (a *AuditLogger) LogConfigurationChange(ctx context.Context, userID, component, action string, oldValue, newValue interface{}) {
	event := AuditEvent{
		Type:     AuditEventConfiguration,
		Severity: AuditSeverityInfo,
		UserID:   userID,
		Resource: component,
		Action:   action,
		Message:  fmt.Sprintf("Configuration changed: %s %s", component, action),
		Details: map[string]interface{}{
			"old_value": oldValue,
			"new_value": newValue,
		},
	}

	a.enrichEventFromContext(ctx, &event)
	a.LogEvent(event)
}

// enrichEventFromContext extracts information from request context
func (a *AuditLogger) enrichEventFromContext(ctx context.Context, event *AuditEvent) {
	if ctx == nil || !a.config.IncludeClientInfo {
		return
	}

	// Extract request ID
	if requestID := ctx.Value(contextKeyRequestID); requestID != nil {
		if id, ok := requestID.(string); ok {
			event.RequestID = id
		}
	}

	// Extract IP address
	if ip := ctx.Value(contextKeyClientIP); ip != nil {
		if ipStr, ok := ip.(string); ok {
			event.IPAddress = ipStr
		}
	}

	// Extract user agent
	if ua := ctx.Value(contextKeyUserAgent); ua != nil {
		if uaStr, ok := ua.(string); ok {
			event.UserAgent = uaStr
		}
	}

	// Extract session ID
	if sessionID := ctx.Value(contextKeySessionID); sessionID != nil {
		if id, ok := sessionID.(string); ok {
			event.SessionID = id
		}
	}
}

// processEvents handles async event processing
func (a *AuditLogger) processEvents() {
	defer close(a.doneChan)

	interval := a.config.FlushInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var batch []AuditEvent

	for {
		select {
		case event := <-a.eventChan:
			batch = append(batch, event)

			// Flush immediately for critical events
			if event.Severity == AuditSeverityCritical {
				a.flushBatch(batch)
				batch = nil
			}

		case <-ticker.C:
			if len(batch) > 0 {
				a.flushBatch(batch)
				batch = nil
			}

		case <-a.stopChan:
			for {
				select {
				case event := <-a.eventChan:
					batch = append(batch, event)
				default:
					if len(batch) > 0 {
						a.flushBatch(batch)
					}
					return
				}
			}
		}
	}
}

// flushBatch processes a batch of audit events
func (a *AuditLogger) flushBatch(events []AuditEvent) {
	for _, event := range events {
		a.processEvent(event)
	}
}

// processEvent processes a single audit event
func (a *AuditLogger) processEvent(event AuditEvent) {
	// Log to structured logger
	a.logToStructuredLogger(event)

	// Persist to SQL audit store sink when configured
	if sink := a.getStoreSink(); sink != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := sink.InsertAuditLog(ctx, auditEventToStoreLog(event)); err != nil && a.logger != nil {
			a.logger.Warnw("Failed to persist audit event to SQL store", "event_id", event.ID, "error", err)
		}
		cancel()
	}

	// Write to configured top-level LogFile when set
	if a.config != nil && strings.TrimSpace(a.config.LogFile) != "" {
		if err := a.writeToFile(event, AuditDestination{
			Name:     "log_file",
			Type:     "file",
			Endpoint: a.config.LogFile,
			Format:   "json",
		}); err != nil && a.logger != nil {
			a.logger.Warnw("Failed to write audit event to log file", "file", a.config.LogFile, "error", err)
		}
	}

	// Send to external destinations
	for _, dest := range a.destinations {
		if err := a.sendToDestination(event, dest); err != nil && a.logger != nil {
			a.logger.Warnw("Failed to send audit event to destination",
				"destination", dest.Name, "error", err)
		}
	}
}

func auditEventToStoreLog(event AuditEvent) *store.AuditLog {
	detailsJSON := ""
	if len(event.Details) > 0 || event.Message != "" || event.Endpoint != "" || event.StatusCode != 0 || event.ErrorCode != "" {
		payload := make(map[string]interface{}, len(event.Details)+5)
		for k, v := range event.Details {
			payload[k] = v
		}
		if event.Message != "" {
			payload["message"] = event.Message
		}
		if event.Endpoint != "" {
			payload["endpoint"] = event.Endpoint
		}
		if event.Method != "" {
			payload["method"] = event.Method
		}
		if event.StatusCode != 0 {
			payload["status_code"] = event.StatusCode
		}
		if event.ErrorCode != "" {
			payload["error_code"] = event.ErrorCode
		}
		if raw, err := json.Marshal(payload); err == nil {
			detailsJSON = string(raw)
		}
	}

	var actorEmail, actorRole, orgID, teamID, resourceID string
	if event.Metadata != nil {
		actorEmail = event.Metadata["actor_email"]
		actorRole = event.Metadata["actor_role"]
		orgID = event.Metadata["org_id"]
		teamID = event.Metadata["team_id"]
		resourceID = event.Metadata["resource_id"]
	}

	action := event.Action
	if action == "" {
		action = event.Method
	}
	category := string(event.Type)
	if category == "" {
		category = "security"
	}

	return &store.AuditLog{
		ID:           event.ID,
		Timestamp:    event.Timestamp,
		EventType:    string(event.Type),
		Category:     category,
		Severity:     string(event.Severity),
		ActorID:      event.UserID,
		ActorEmail:   actorEmail,
		ActorRole:    actorRole,
		Action:       action,
		ResourceType: event.Resource,
		ResourceID:   resourceID,
		OrgID:        orgID,
		TeamID:       teamID,
		IPAddress:    event.IPAddress,
		UserAgent:    event.UserAgent,
		RequestID:    event.RequestID,
		Result:       event.Result,
		DetailsJSON:  detailsJSON,
	}
}

// logToStructuredLogger logs event to the structured logger
func (a *AuditLogger) logToStructuredLogger(event AuditEvent) {
	if a.logger == nil {
		return
	}
	fields := []interface{}{
		"audit_event_id", event.ID,
		"audit_type", event.Type,
		"audit_severity", event.Severity,
		"audit_timestamp", event.Timestamp,
	}

	if event.UserID != "" {
		fields = append(fields, "user_id", event.UserID)
	}
	if event.RequestID != "" {
		fields = append(fields, "request_id", event.RequestID)
	}
	if event.IPAddress != "" {
		fields = append(fields, "ip_address", event.IPAddress)
	}
	if event.Endpoint != "" {
		fields = append(fields, "endpoint", event.Endpoint)
	}
	if event.StatusCode != 0 {
		fields = append(fields, "status_code", event.StatusCode)
	}
	if event.Duration != 0 {
		fields = append(fields, "duration_ms", event.Duration.Milliseconds())
	}

	// Add details as additional fields
	for key, value := range event.Details {
		fields = append(fields, fmt.Sprintf("audit_%s", key), value)
	}

	switch event.Severity {
	case AuditSeverityCritical:
		a.logger.Errorw(event.Message, fields...)
	case AuditSeverityError:
		a.logger.Errorw(event.Message, fields...)
	case AuditSeverityWarning:
		a.logger.Warnw(event.Message, fields...)
	default:
		a.logger.Infow(event.Message, fields...)
	}
}

// sendToDestination sends event to an external destination.
func (a *AuditLogger) sendToDestination(event AuditEvent, dest AuditDestination) error {
	switch strings.ToLower(strings.TrimSpace(dest.Type)) {
	case "webhook":
		return a.sendWebhook(event, dest)
	case "file":
		return a.writeToFile(event, dest)
	case "syslog":
		return a.sendSyslog(event, dest)
	case "elasticsearch", "es", "opensearch":
		return a.sendElasticsearch(event, dest)
	default:
		return fmt.Errorf("unknown audit destination type: %s", dest.Type)
	}
}

// formatAuditEvent serializes event according to format ("json" or "ocsf").
func formatAuditEvent(event AuditEvent, format string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "ocsf":
		return json.Marshal(buildOCSFEvent(event))
	default:
		return json.Marshal(event)
	}
}

// buildOCSFEvent translates an AuditEvent into an OCSF (Open Cybersecurity Schema Framework) v1.1 payload.
func buildOCSFEvent(event AuditEvent) map[string]interface{} {
	ts := event.Timestamp.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	severityID := 1 // Informational
	switch event.Severity {
	case AuditSeverityWarning:
		severityID = 3 // Medium
	case AuditSeverityError:
		severityID = 4 // High
	case AuditSeverityCritical:
		severityID = 5 // Critical
	}

	classUID := 6003 // API Activity
	className := "API Activity"
	categoryUID := 6 // Application Activity
	categoryName := "Application Activity"
	switch event.Type {
	case AuditEventAuthentication:
		classUID = 3002
		className = "Authentication"
		categoryUID = 3
		categoryName = "Identity & Access Management"
	case AuditEventAuthorization:
		classUID = 3003
		className = "Authorize Session"
		categoryUID = 3
		categoryName = "Identity & Access Management"
	case AuditEventSecurityEvent, AuditEventPIIDetection, AuditEventRateLimit:
		classUID = 2001
		className = "Security Finding"
		categoryUID = 2
		categoryName = "Findings"
	}

	status := event.Result
	if status == "" {
		if event.StatusCode >= 400 || event.Severity == AuditSeverityError || event.Severity == AuditSeverityCritical {
			status = "Failure"
		} else {
			status = "Success"
		}
	}

	return map[string]interface{}{
		"class_uid":     classUID,
		"class_name":    className,
		"category_uid":  categoryUID,
		"category_name": categoryName,
		"activity_id":   1,
		"activity_name": string(event.Type),
		"severity_id":   severityID,
		"severity":      string(event.Severity),
		"time":          ts.UnixMilli(),
		"status":        status,
		"message":       event.Message,
		"actor": map[string]interface{}{
			"user": map[string]interface{}{
				"uid": event.UserID,
			},
			"session": map[string]interface{}{
				"uid": event.SessionID,
			},
		},
		"src_endpoint": map[string]interface{}{
			"ip": event.IPAddress,
		},
		"http_request": map[string]interface{}{
			"http_method": event.Method,
			"url":         map[string]interface{}{"path": event.Endpoint},
			"user_agent":  event.UserAgent,
		},
		"metadata": map[string]interface{}{
			"version":         "1.1.0",
			"uid":             event.ID,
			"correlation_uid": event.RequestID,
			"product": map[string]interface{}{
				"name":        "ogem",
				"vendor_name": "ogem",
			},
		},
		"unmapped": map[string]interface{}{
			"resource":    event.Resource,
			"action":      event.Action,
			"status_code": event.StatusCode,
			"error_code":  event.ErrorCode,
			"details":     event.Details,
			"metadata":    event.Metadata,
		},
	}
}

func (a *AuditLogger) httpClientForDestination(dest AuditDestination) *http.Client {
	timeout := dest.Timeout
	if timeout <= 0 {
		timeout = defaultAuditWebhookTimeout
	}
	transport := a.publicTransport
	if dest.AllowPrivateNetworks {
		transport = a.privateTransport
	}
	if transport == nil {
		transport = guardrails.SafeTransport(dest.AllowPrivateNetworks)
	}
	allowPrivate := dest.AllowPrivateNetworks
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > guardrails.DefaultMaxRedirects {
				return fmt.Errorf("%w: too many redirects", guardrails.ErrBlockedURL)
			}
			if _, err := guardrails.ValidateWebhookURL(req.URL.String(), allowPrivate); err != nil {
				return err
			}
			return nil
		},
	}
}

func (a *AuditLogger) webhookClient(dest AuditDestination) *http.Client {
	return a.httpClientForDestination(dest)
}

type elasticsearchAuditDocument struct {
	AuditEvent
	AtTimestamp string `json:"@timestamp"`
}

func validateElasticsearchIndex(raw string) (string, error) {
	idx := strings.TrimSpace(raw)
	if idx == "" {
		return defaultElasticsearchIndexName, nil
	}
	if len(idx) > 255 {
		return "", fmt.Errorf("elasticsearch index name exceeds 255 characters")
	}
	if idx == "." || idx == ".." || strings.HasPrefix(idx, "-") || strings.HasPrefix(idx, "_") || strings.HasPrefix(idx, "+") {
		return "", fmt.Errorf("invalid elasticsearch index name %q", raw)
	}
	for i := 0; i < len(idx); i++ {
		ch := idx[i]
		isLower := ch >= 'a' && ch <= 'z'
		isDigit := ch >= '0' && ch <= '9'
		if !isLower && !isDigit && ch != '.' && ch != '_' && ch != '-' {
			return "", fmt.Errorf("invalid character %q in elasticsearch index name %q", ch, raw)
		}
	}
	return idx, nil
}

func formatElasticsearchEvent(event AuditEvent, format string) ([]byte, error) {
	ts := event.Timestamp.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
		event.Timestamp = ts
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "ocsf":
		doc := buildOCSFEvent(event)
		doc["@timestamp"] = ts.Format(time.RFC3339Nano)
		return json.Marshal(doc)
	default:
		return json.Marshal(elasticsearchAuditDocument{
			AuditEvent:  event,
			AtTimestamp: ts.Format(time.RFC3339Nano),
		})
	}
}

func hasHeaderCaseInsensitive(headers map[string]string, target string) bool {
	for k := range headers {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return true
		}
	}
	return false
}

// sendElasticsearch indexes an audit event into Elasticsearch/OpenSearch via POST <endpoint>/<index>/_doc
// using SSRF validation, custom headers/API key authentication, and bounded retry/backoff on 429/5xx.
func (a *AuditLogger) sendElasticsearch(event AuditEvent, dest AuditDestination) error {
	parsedURL, err := guardrails.ValidateWebhookURL(dest.Endpoint, dest.AllowPrivateNetworks)
	if err != nil {
		return fmt.Errorf("audit elasticsearch url rejected: %w", err)
	}

	indexName, err := validateElasticsearchIndex(dest.Options["index"])
	if err != nil {
		return fmt.Errorf("audit elasticsearch index rejected: %w", err)
	}

	for k, v := range dest.Headers {
		if strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("audit elasticsearch header %q contains invalid control characters", k)
		}
	}
	if apiKey := dest.Options["api_key"]; strings.ContainsAny(apiKey, "\r\n") {
		return errors.New("audit elasticsearch api_key contains invalid control characters")
	}
	if user := dest.Options["username"]; strings.ContainsAny(user, "\r\n") {
		return errors.New("audit elasticsearch username contains invalid control characters")
	}
	if pass := dest.Options["password"]; strings.ContainsAny(pass, "\r\n") {
		return errors.New("audit elasticsearch password contains invalid control characters")
	}

	targetURL := *parsedURL
	basePath := strings.TrimRight(targetURL.Path, "/")
	targetURL.Path = basePath + "/" + indexName + "/_doc"
	targetURL.RawPath = ""

	payload, err := formatElasticsearchEvent(event, dest.Format)
	if err != nil {
		return fmt.Errorf("marshal audit elasticsearch payload: %w", err)
	}

	maxRetries := dest.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = defaultAuditWebhookRetries
	}

	var authHeader string
	if !hasHeaderCaseInsensitive(dest.Headers, "Authorization") {
		if apiKey := strings.TrimSpace(dest.Options["api_key"]); apiKey != "" {
			lower := strings.ToLower(apiKey)
			if strings.HasPrefix(lower, "apikey ") || strings.HasPrefix(lower, "basic ") || strings.HasPrefix(lower, "bearer ") {
				authHeader = apiKey
			} else {
				authHeader = "ApiKey " + apiKey
			}
		} else if username := strings.TrimSpace(dest.Options["username"]); username != "" {
			creds := username + ":" + dest.Options["password"]
			authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(creds))
		}
	}

	client := a.httpClientForDestination(dest)
	var lastErr error
	backoff := auditWebhookBaseBackoff

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-a.stopChan:
				timer.Stop()
				return fmt.Errorf("audit elasticsearch interrupted on shutdown: %w", lastErr)
			case <-timer.C:
			}
			backoff = min(backoff*2, 2*time.Second)
		}

		ctx, cancel := context.WithTimeout(context.Background(), client.Timeout)
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL.String(), bytes.NewReader(payload))
		if reqErr != nil {
			cancel()
			return fmt.Errorf("create audit elasticsearch request: %w", reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if event.ID != "" {
			req.Header.Set("X-Ogem-Event-ID", event.ID)
		}
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		for k, v := range dest.Headers {
			key := strings.TrimSpace(k)
			if key != "" {
				req.Header.Set(key, v)
			}
		}

		// #nosec G704 -- URL validated with guardrails.ValidateWebhookURL and dialed through guardrails.SafeTransport
		resp, doErr := client.Do(req)
		if doErr != nil {
			cancel()
			lastErr = doErr
			if !isRetriableWebhookErr(doErr) {
				return fmt.Errorf("audit elasticsearch request failed: %w", doErr)
			}
			continue
		}

		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("audit elasticsearch returned HTTP %d", resp.StatusCode)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return lastErr
		}
	}

	return lastErr
}

// sendWebhook delivers an audit event via HTTP POST with SSRF validation, custom headers, and bounded retry/backoff.
func (a *AuditLogger) sendWebhook(event AuditEvent, dest AuditDestination) error {
	parsedURL, err := guardrails.ValidateWebhookURL(dest.Endpoint, dest.AllowPrivateNetworks)
	if err != nil {
		return fmt.Errorf("audit webhook url rejected: %w", err)
	}

	for k, v := range dest.Headers {
		if strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("audit webhook header %q contains invalid control characters", k)
		}
	}

	payload, err := formatAuditEvent(event, dest.Format)
	if err != nil {
		return fmt.Errorf("marshal audit webhook payload: %w", err)
	}

	maxRetries := dest.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = defaultAuditWebhookRetries
	}

	client := a.webhookClient(dest)
	var lastErr error
	backoff := auditWebhookBaseBackoff

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-a.stopChan:
				timer.Stop()
				return fmt.Errorf("audit webhook interrupted on shutdown: %w", lastErr)
			case <-timer.C:
			}
			backoff = min(backoff*2, 2*time.Second)
		}

		ctx, cancel := context.WithTimeout(context.Background(), client.Timeout)
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, parsedURL.String(), bytes.NewReader(payload))
		if reqErr != nil {
			cancel()
			return fmt.Errorf("create audit webhook request: %w", reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ogem-Event-ID", event.ID)
		for k, v := range dest.Headers {
			key := strings.TrimSpace(k)
			if key != "" {
				req.Header.Set(key, v)
			}
		}

		// #nosec G704 -- URL validated with guardrails.ValidateWebhookURL and dialed through guardrails.SafeTransport
		resp, doErr := client.Do(req)
		if doErr != nil {
			cancel()
			lastErr = doErr
			if !isRetriableWebhookErr(doErr) {
				return fmt.Errorf("audit webhook request failed: %w", doErr)
			}
			continue
		}

		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("audit webhook returned HTTP %d", resp.StatusCode)
		// Retry only on 429 Too Many Requests or 5xx server errors.
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return lastErr
		}
	}

	return lastErr
}

func isRetriableWebhookErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, guardrails.ErrBlockedURL) {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return false
	}
	return true
}

// writeToFile appends an audit event as an NDJSON line (JSON or OCSF format) with 0600 permissions.
func (a *AuditLogger) writeToFile(event AuditEvent, dest AuditDestination) error {
	rawPath := strings.TrimSpace(dest.Endpoint)
	if rawPath == "" {
		return errors.New("audit file destination path is empty")
	}
	cleanPath := filepath.Clean(rawPath)
	dir := filepath.Dir(cleanPath)

	payload, err := formatAuditEvent(event, dest.Format)
	if err != nil {
		return fmt.Errorf("marshal audit file entry: %w", err)
	}
	line := append(payload, '\n')

	a.fileMu.Lock()
	defer a.fileMu.Unlock()

	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create audit log directory %q: %w", dir, err)
		}
	}

	// #nosec G304 -- audit log path is an operator-configured file destination
	f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open audit log file %q: %w", cleanPath, err)
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("write audit log file %q: %w", cleanPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close audit log file %q: %w", cleanPath, err)
	}
	return nil
}

// sendSyslog delivers an RFC 5424 formatted syslog message over UDP or TCP.
func (a *AuditLogger) sendSyslog(event AuditEvent, dest AuditDestination) error {
	network, address, err := parseSyslogEndpoint(dest.Endpoint)
	if err != nil {
		return err
	}

	payload, err := formatAuditEvent(event, dest.Format)
	if err != nil {
		return fmt.Errorf("marshal syslog payload: %w", err)
	}

	timeout := dest.Timeout
	if timeout <= 0 {
		timeout = defaultAuditSyslogTimeout
	}

	conn, err := net.DialTimeout(network, address, timeout)
	if err != nil {
		return fmt.Errorf("dial syslog %s://%s: %w", network, address, err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("set syslog write deadline: %w", err)
	}

	msg := formatRFC5424Syslog(a.hostname, event, string(payload))
	if _, err := conn.Write([]byte(msg)); err != nil {
		return fmt.Errorf("write syslog message: %w", err)
	}
	return nil
}

func parseSyslogEndpoint(endpoint string) (network, address string, err error) {
	trimmed := strings.TrimSpace(endpoint)
	if trimmed == "" {
		return "", "", errors.New("syslog endpoint is empty")
	}
	if strings.Contains(trimmed, "://") {
		u, parseErr := url.Parse(trimmed)
		if parseErr != nil {
			return "", "", fmt.Errorf("invalid syslog endpoint %q: %w", endpoint, parseErr)
		}
		scheme := strings.ToLower(u.Scheme)
		switch scheme {
		case "udp", "udp4", "udp6", "tcp", "tcp4", "tcp6":
			if u.Host == "" {
				return "", "", fmt.Errorf("syslog endpoint %q missing host:port", endpoint)
			}
			return scheme, u.Host, nil
		default:
			return "", "", fmt.Errorf("unsupported syslog transport scheme %q", u.Scheme)
		}
	}
	if _, _, splitErr := net.SplitHostPort(trimmed); splitErr != nil {
		return "", "", fmt.Errorf("invalid syslog host:port %q: %w", endpoint, splitErr)
	}
	return "udp", trimmed, nil
}

func formatRFC5424Syslog(hostname string, event AuditEvent, msgPayload string) string {
	// Facility local0 (16) * 8 + RFC 5424 severity code.
	const facilityLocal0 = 16
	sevCode := 6 // Informational
	switch event.Severity {
	case AuditSeverityWarning:
		sevCode = 4 // Warning
	case AuditSeverityError:
		sevCode = 3 // Error
	case AuditSeverityCritical:
		sevCode = 2 // Critical
	}
	pri := facilityLocal0*8 + sevCode

	ts := event.Timestamp.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	host := strings.TrimSpace(hostname)
	if host == "" {
		host = "-"
	}
	msgID := strings.TrimSpace(event.ID)
	if msgID == "" {
		msgID = "-"
	}
	// Strip control newlines from structured message body so TCP syslog framing stays clean.
	sanitized := strings.ReplaceAll(strings.ReplaceAll(msgPayload, "\r", " "), "\n", " ")
	return fmt.Sprintf("<%d>1 %s %s ogem - %s - %s\n", pri, ts.Format(time.RFC3339Nano), host, msgID, sanitized)
}

// Helper functions

func (a *AuditLogger) shouldLogSeverity(severity AuditSeverity) bool {
	severityLevels := map[AuditSeverity]int{
		AuditSeverityInfo:     0,
		AuditSeverityWarning:  1,
		AuditSeverityError:    2,
		AuditSeverityCritical: 3,
	}

	minLevel := severityLevels[a.config.MinSeverity]
	eventLevel := severityLevels[severity]

	return eventLevel >= minLevel
}

func (a *AuditLogger) shouldLogEventType(eventType AuditEventType) bool {
	if len(a.config.EventTypes) == 0 {
		return true // Log all types if none specified
	}

	for _, configType := range a.config.EventTypes {
		if configType == eventType {
			return true
		}
	}

	return false
}

func (a *AuditLogger) getRequestSeverity(statusCode int) AuditSeverity {
	switch {
	case statusCode >= 500:
		return AuditSeverityError
	case statusCode >= 400:
		return AuditSeverityWarning
	default:
		return AuditSeverityInfo
	}
}

func generateEventID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("audit_%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("audit_%d_%s", time.Now().UnixNano(), hex.EncodeToString(buf))
}

// GetAuditStats returns audit logging statistics
func (a *AuditLogger) GetAuditStats() map[string]interface{} {
	return map[string]interface{}{
		"enabled":            a.config.Enabled,
		"min_severity":       a.config.MinSeverity,
		"event_types":        a.config.EventTypes,
		"buffer_size":        a.config.BufferSize,
		"destinations_count": len(a.destinations),
		"queue_length":       len(a.eventChan),
		"sql_store_enabled":  a.getStoreSink() != nil,
	}
}
