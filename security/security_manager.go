package security

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/openai"
)

type contextKey string

const (
	contextKeyRequestID contextKey = "request_id"
	contextKeyClientIP  contextKey = "client_ip"
	contextKeyUserAgent contextKey = "user_agent"
	contextKeySessionID contextKey = "session_id"
	contextKeyTenantID  contextKey = "tenant_id"
)

// SecurityConfig represents comprehensive security configuration
type SecurityConfig struct {
	// Enable security features
	Enabled bool `yaml:"enabled"`

	// PII masking configuration
	PIIMasking *PIIMaskingConfig `yaml:"pii_masking,omitempty"`

	// Audit logging configuration
	AuditLogging *AuditConfig `yaml:"audit_logging,omitempty"`

	// Rate limiting configuration
	RateLimiting *RateLimitConfig `yaml:"rate_limiting,omitempty"`

	// Request validation configuration
	RequestValidation *RequestValidationConfig `yaml:"request_validation,omitempty"`

	// Content filtering configuration
	ContentFiltering *ContentFilteringConfig `yaml:"content_filtering,omitempty"`

	// Encryption configuration
	Encryption *EncryptionConfig `yaml:"encryption,omitempty"`

	// Session management configuration
	SessionManagement *SessionConfig `yaml:"session_management,omitempty"`

	// TrustProxyHeaders controls whether X-Forwarded-For / X-Real-IP are trusted.
	// Defaults to false (fail-closed against client IP spoofing).
	TrustProxyHeaders bool `yaml:"trust_proxy_headers"`
}

// RequestValidationConfig configures request validation
type RequestValidationConfig struct {
	// Enable request validation
	Enabled bool `yaml:"enabled"`

	// Maximum request size in bytes
	MaxRequestSize int64 `yaml:"max_request_size"`

	// Maximum message length
	MaxMessageLength int `yaml:"max_message_length"`

	// Maximum number of messages per request
	MaxMessages int `yaml:"max_messages"`

	// Allowed content types
	AllowedContentTypes []string `yaml:"allowed_content_types"`

	// Required headers
	RequiredHeaders []string `yaml:"required_headers,omitempty"`

	// Forbidden patterns in requests
	ForbiddenPatterns []string `yaml:"forbidden_patterns,omitempty"`

	// Validate JSON schema
	ValidateSchema bool `yaml:"validate_schema"`
}

// ContentFilteringConfig configures content filtering
type ContentFilteringConfig struct {
	// Enable content filtering
	Enabled bool `yaml:"enabled"`

	// Block inappropriate content
	BlockInappropriate bool `yaml:"block_inappropriate"`

	// Block potentially harmful content
	BlockHarmful bool `yaml:"block_harmful"`

	// Block spam/promotional content
	BlockSpam bool `yaml:"block_spam"`

	// Optional overrides for built-in category keyword lists
	InappropriateTerms []string `yaml:"inappropriate_terms,omitempty"`
	HarmfulTerms       []string `yaml:"harmful_terms,omitempty"`
	SpamTerms          []string `yaml:"spam_terms,omitempty"`

	// Additional blocked keywords
	CustomKeywords []string `yaml:"custom_keywords,omitempty"`

	// Custom filtering rules
	CustomRules []ContentFilterRule `yaml:"custom_rules,omitempty"`

	// Content moderation API configuration
	ModerationAPI *ModerationAPIConfig `yaml:"moderation_api,omitempty"`
}

// ContentFilterRule represents a custom content filtering rule
type ContentFilterRule struct {
	Name        string  `yaml:"name"`
	Pattern     string  `yaml:"pattern"`
	IsRegex     bool    `yaml:"is_regex,omitempty"`
	Replacement string  `yaml:"replacement,omitempty"`
	Action      string  `yaml:"action"` // "block", "redact", "log", "warn", "flag"
	Severity    string  `yaml:"severity"`
	Description string  `yaml:"description"`
	Confidence  float64 `yaml:"confidence"`
}

// ModerationAPIConfig configures external content moderation (OpenAI Moderation API compatible)
type ModerationAPIConfig struct {
	// Enable external moderation
	Enabled bool `yaml:"enabled"`

	// API endpoint
	Endpoint string `yaml:"endpoint"`

	// API key
	APIKey string `yaml:"api_key" json:"-"`

	// Moderation model name (defaults to omni-moderation-latest)
	Model string `yaml:"model,omitempty"`

	// Confidence threshold
	ConfidenceThreshold float64 `yaml:"confidence_threshold"`

	// Categories to check
	Categories []string `yaml:"categories"`

	// Request timeout
	Timeout time.Duration `yaml:"timeout,omitempty"`

	// AllowPrivateNetworks permits private/loopback endpoints (e.g. internal moderation servers/tests)
	AllowPrivateNetworks bool `yaml:"allow_private_networks,omitempty"`

	// FailClosed blocks requests if the external moderation endpoint returns an error
	FailClosed bool `yaml:"fail_closed,omitempty"`
}

// EncryptionConfig configures encryption settings
type EncryptionConfig struct {
	// Enable encryption for sensitive data
	Enabled bool `yaml:"enabled"`

	// Encryption algorithm
	Algorithm string `yaml:"algorithm"` // "AES-256-GCM"

	// Key material (base64 or 64-char hex for 32-byte AES-256 key). Never serialized to JSON.
	Key string `yaml:"key,omitempty" json:"-"`

	// KeyEnvVar names the environment variable holding the encryption key (default OGEM_ENCRYPTION_KEY)
	KeyEnvVar string `yaml:"key_env_var,omitempty"`

	// Key rotation interval
	KeyRotationInterval time.Duration `yaml:"key_rotation_interval"`

	// Encrypt request/response bodies
	EncryptBodies bool `yaml:"encrypt_bodies"`

	// Encrypt logs
	EncryptLogs bool `yaml:"encrypt_logs"`

	// Key management service configuration
	KMS *KMSConfig `yaml:"kms,omitempty"`
}

// KMSConfig configures key management service
type KMSConfig struct {
	// KMS provider ("local", "vault", "http", "aws", "gcp", "azure")
	Provider string `yaml:"provider"`

	// KMS endpoint
	Endpoint string `yaml:"endpoint"`

	// Key ID
	KeyID string `yaml:"key_id"`

	// Region
	Region string `yaml:"region,omitempty"`

	// Mount path for HashiCorp Vault Transit engine (defaults to "transit")
	Mount string `yaml:"mount,omitempty"`

	// Provider credentials (e.g. "key", "token", "api_key"). Never serialized to JSON.
	Credentials map[string]string `yaml:"credentials,omitempty" json:"-"`

	// Request timeout for remote KMS calls
	Timeout time.Duration `yaml:"timeout,omitempty"`

	// AllowPrivateNetworks permits private/loopback KMS endpoints (e.g. internal Vault/KMS clusters)
	AllowPrivateNetworks bool `yaml:"allow_private_networks,omitempty"`
}

// SessionConfig configures session management
type SessionConfig struct {
	// Enable session management
	Enabled bool `yaml:"enabled"`

	// Session timeout
	Timeout time.Duration `yaml:"timeout"`

	// Maximum absolute session lifetime
	MaxAge time.Duration `yaml:"max_age,omitempty"`

	// Session inactivity timeout
	InactivityTimeout time.Duration `yaml:"inactivity_timeout"`

	// Maximum concurrent sessions per user
	MaxConcurrentSessions int `yaml:"max_concurrent_sessions"`

	// Session storage type
	StorageType string `yaml:"storage_type"` // "memory", "redis", "database"

	// Session token configuration
	TokenConfig *SessionTokenConfig `yaml:"token_config,omitempty"`
}

// SessionTokenConfig configures session tokens
type SessionTokenConfig struct {
	// Token length
	Length int `yaml:"length"`

	// Include IP address in token validation
	ValidateIP bool `yaml:"validate_ip"`

	// Include user agent in token validation
	ValidateUserAgent bool `yaml:"validate_user_agent"`

	// Token refresh interval
	RefreshInterval time.Duration `yaml:"refresh_interval"`
}

// SecurityManager provides comprehensive security management
type SecurityManager struct {
	config         *SecurityConfig
	piiMasker      *PIIMasker
	auditLogger    *AuditLogger
	rateLimiter    *AdvancedRateLimiter
	contentFilter  *ContentFilter
	encryptor      *FieldEncryptor
	kmsProvider    KMSProvider
	sessionManager *SessionManager
	logger         *zap.SugaredLogger
}

// NewSecurityManager creates a new security manager
func NewSecurityManager(config *SecurityConfig, logger *zap.SugaredLogger) (*SecurityManager, error) {
	if config == nil {
		config = DefaultSecurityConfig()
	}

	manager := &SecurityManager{
		config: config,
		logger: logger,
	}

	// Initialize PII masking
	if config.PIIMasking != nil && config.PIIMasking.Enabled {
		piiMasker, err := NewPIIMasker(config.PIIMasking, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize PII masker: %w", err)
		}
		manager.piiMasker = piiMasker
	}

	// Initialize content filtering
	if config.ContentFiltering != nil && config.ContentFiltering.Enabled {
		contentFilter, err := NewContentFilter(config.ContentFiltering, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize content filter: %w", err)
		}
		manager.contentFilter = contentFilter
	}

	// Initialize field encryption & optional KMS provider
	if config.Encryption != nil && config.Encryption.Enabled {
		if config.Encryption.KMS != nil {
			kmsProvider, err := NewKMSProvider(config.Encryption.KMS)
			if err != nil {
				if manager.contentFilter != nil {
					_ = manager.contentFilter.Close()
				}
				return nil, fmt.Errorf("failed to initialize KMS provider: %w", err)
			}
			manager.kmsProvider = kmsProvider
		}

		encryptor, err := NewFieldEncryptor(config.Encryption)
		if err != nil {
			// When a KMS provider is configured without a static local key, allow KMS-only envelope encryption.
			if manager.kmsProvider == nil || strings.TrimSpace(config.Encryption.Key) != "" {
				if manager.kmsProvider != nil {
					_ = manager.kmsProvider.Close()
				}
				if manager.contentFilter != nil {
					_ = manager.contentFilter.Close()
				}
				return nil, fmt.Errorf("failed to initialize field encryptor: %w", err)
			}
		} else {
			manager.encryptor = encryptor
		}
	}

	// Initialize session management
	if config.SessionManagement != nil && config.SessionManagement.Enabled {
		manager.sessionManager = NewSessionManager(config.SessionManagement)
	}

	// Initialize audit logging
	if config.AuditLogging != nil && config.AuditLogging.Enabled {
		manager.auditLogger = NewAuditLogger(config.AuditLogging, logger)
	}

	// Initialize rate limiting
	if config.RateLimiting != nil && config.RateLimiting.Enabled {
		manager.rateLimiter = NewAdvancedRateLimiter(config.RateLimiting, logger)
	}

	return manager, nil
}

// SetAuditStore attaches a SQL AuditStoreSink to the manager's AuditLogger.
func (s *SecurityManager) SetAuditStore(sink AuditStoreSink) {
	if s != nil && s.auditLogger != nil {
		s.auditLogger.SetStore(sink)
	}
}

// AuditLogger returns the underlying AuditLogger, if enabled.
func (s *SecurityManager) AuditLogger() *AuditLogger {
	if s == nil {
		return nil
	}
	return s.auditLogger
}

// Encryptor returns the configured AES-256-GCM FieldEncryptor, if enabled.
func (s *SecurityManager) Encryptor() *FieldEncryptor {
	if s == nil {
		return nil
	}
	return s.encryptor
}

// KMSProvider returns the configured KMSProvider, if enabled.
func (s *SecurityManager) KMSProvider() KMSProvider {
	if s == nil {
		return nil
	}
	return s.kmsProvider
}

// SessionManager returns the configured SessionManager, if enabled.
func (s *SecurityManager) SessionManager() *SessionManager {
	if s == nil {
		return nil
	}
	return s.sessionManager
}

// EncryptField encrypts plaintext using the configured AES-256-GCM FieldEncryptor.
func (s *SecurityManager) EncryptField(plaintext string) (string, error) {
	if s == nil || s.encryptor == nil {
		return "", fmt.Errorf("security: field encryption is not enabled")
	}
	return s.encryptor.EncryptString(plaintext)
}

// DecryptField decrypts ciphertext produced by EncryptField.
func (s *SecurityManager) DecryptField(ciphertext string) (string, error) {
	if s == nil || s.encryptor == nil {
		return "", fmt.Errorf("security: field encryption is not enabled")
	}
	return s.encryptor.DecryptString(ciphertext)
}

// DefaultSecurityConfig returns default security configuration
func DefaultSecurityConfig() *SecurityConfig {
	return &SecurityConfig{
		Enabled:      true,
		PIIMasking:   DefaultPIIMaskingConfig(),
		AuditLogging: DefaultAuditConfig(),
		RateLimiting: DefaultRateLimitConfig(),
		RequestValidation: &RequestValidationConfig{
			Enabled:             true,
			MaxRequestSize:      10 * 1024 * 1024, // 10MB
			MaxMessageLength:    100000,           // 100k characters
			MaxMessages:         50,
			AllowedContentTypes: []string{"application/json"},
			ValidateSchema:      true,
		},
		ContentFiltering: &ContentFilteringConfig{
			Enabled:            true,
			BlockInappropriate: true,
			BlockHarmful:       true,
			BlockSpam:          false,
		},
		Encryption: &EncryptionConfig{
			Enabled:             false, // Disabled by default for performance
			Algorithm:           "AES-256-GCM",
			KeyRotationInterval: 24 * time.Hour,
			EncryptBodies:       false,
			EncryptLogs:         false,
		},
		SessionManagement: &SessionConfig{
			Enabled:               true,
			Timeout:               24 * time.Hour,
			InactivityTimeout:     2 * time.Hour,
			MaxConcurrentSessions: 5,
			StorageType:           "memory",
			TokenConfig: &SessionTokenConfig{
				Length:            32,
				ValidateIP:        false,
				ValidateUserAgent: false,
				RefreshInterval:   time.Hour,
			},
		},
	}
}

// ValidateAndSecureRequest validates and secures an incoming request
func (s *SecurityManager) ValidateAndSecureRequest(ctx context.Context, request *openai.ChatCompletionRequest, userID, endpoint, model string) (*openai.ChatCompletionRequest, *RequestSecurityResult, error) {
	if !s.config.Enabled {
		return request, &RequestSecurityResult{Allowed: true}, nil
	}

	result := &RequestSecurityResult{
		Allowed:     true,
		Validations: make(map[string]bool),
		Detections:  make(map[string]interface{}),
	}

	// Request validation
	if s.config.RequestValidation != nil && s.config.RequestValidation.Enabled {
		if err := s.validateRequest(request); err != nil {
			result.Allowed = false
			result.ValidationErrors = append(result.ValidationErrors, err.Error())
			s.auditSecurityEvent(ctx, "request_validation_failed", err.Error(), AuditSeverityWarning)
			return request, result, nil
		}
		result.Validations["request_validation"] = true
	}

	// Content filtering
	activeRequest := request
	if s.config.ContentFiltering != nil && s.config.ContentFiltering.Enabled {
		filteredReq, contentResult, err := s.filterContent(ctx, activeRequest)
		if err != nil {
			result.ValidationErrors = append(result.ValidationErrors, err.Error())
		}
		if contentResult != nil {
			if !contentResult.Allowed {
				result.Allowed = false
				result.Detections["content_filtering"] = contentResult
				s.auditSecurityEvent(ctx, "content_blocked", contentResult.Reason, AuditSeverityWarning)
				return request, result, nil
			}
			if contentResult.Redacted || len(contentResult.Matches) > 0 {
				result.Detections["content_filtering"] = contentResult
				s.auditSecurityEvent(ctx, "content_filtered", contentResult.Reason, AuditSeverityInfo)
			}
		}
		if filteredReq != nil {
			activeRequest = filteredReq
		}
		result.Validations["content_filtering"] = true
	}

	// Rate limiting
	if s.rateLimiter != nil {
		tokenCount := s.estimateTokens(activeRequest)
		cost := s.estimateCost(activeRequest, model)

		rateLimitResult, err := s.rateLimiter.CheckRateLimit(ctx, userID, endpoint, model, tokenCount, cost)
		if err != nil {
			result.ValidationErrors = append(result.ValidationErrors, err.Error())
		}
		if !rateLimitResult.Allowed {
			result.Allowed = false
			result.RateLimitResult = rateLimitResult
			s.auditRateLimit(ctx, userID, endpoint, rateLimitResult)
			return activeRequest, result, nil
		}
		result.Validations["rate_limiting"] = true
	}

	// PII masking
	maskedRequest := activeRequest
	if s.piiMasker != nil {
		var piiDetections []PIIDetection
		var err error
		maskedRequest, piiDetections, err = s.piiMasker.MaskChatRequest(activeRequest)
		if err != nil {
			result.ValidationErrors = append(result.ValidationErrors, err.Error())
		}
		if len(piiDetections) > 0 {
			result.Detections["pii_detections"] = piiDetections
			s.auditPIIDetection(ctx, piiDetections)
		}
		result.Validations["pii_masking"] = true
	}

	// Audit the request
	s.auditRequest(ctx, endpoint, userID, model)

	return maskedRequest, result, nil
}

// RequestSecurityResult represents the result of security validation
type RequestSecurityResult struct {
	Allowed          bool                   `json:"allowed"`
	Validations      map[string]bool        `json:"validations"`
	ValidationErrors []string               `json:"validation_errors,omitempty"`
	Detections       map[string]interface{} `json:"detections,omitempty"`
	RateLimitResult  *RateLimitResult       `json:"rate_limit_result,omitempty"`
}

// ContentFilterResult represents content filtering result
type ContentFilterResult struct {
	Allowed    bool     `json:"allowed"`
	Action     string   `json:"action,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Category   string   `json:"category,omitempty"`
	Confidence float64  `json:"confidence,omitempty"`
	Redacted   bool     `json:"redacted,omitempty"`
	Matches    []string `json:"matches,omitempty"`
}

// validateRequest performs request validation
func (s *SecurityManager) validateRequest(request *openai.ChatCompletionRequest) error {
	config := s.config.RequestValidation

	// Validate message count
	if len(request.Messages) > config.MaxMessages {
		return fmt.Errorf("too many messages: %d > %d", len(request.Messages), config.MaxMessages)
	}

	// Validate message length
	for i, message := range request.Messages {
		if message.Content != nil {
			totalLength := 0
			if message.Content.String != nil {
				totalLength += len(*message.Content.String)
			}
			if message.Content.Parts != nil {
				for _, part := range message.Content.Parts {
					if part.HasText() {
						totalLength += len(part.GetText())
					}
				}
			}

			if totalLength > config.MaxMessageLength {
				return fmt.Errorf("message %d too long: %d > %d characters", i, totalLength, config.MaxMessageLength)
			}
		}
	}

	// Check forbidden patterns
	for _, pattern := range config.ForbiddenPatterns {
		lowerPattern := strings.ToLower(pattern)
		for _, message := range request.Messages {
			if message.Content == nil {
				continue
			}
			if message.Content.String != nil {
				if strings.Contains(strings.ToLower(*message.Content.String), lowerPattern) {
					return fmt.Errorf("forbidden pattern detected: %s", pattern)
				}
			}
			for _, part := range message.Content.Parts {
				if part.HasText() && strings.Contains(strings.ToLower(part.GetText()), lowerPattern) {
					return fmt.Errorf("forbidden pattern detected: %s", pattern)
				}
			}
		}
	}

	return nil
}

// filterContent performs configurable regex, keyword, and optional external moderation filtering.
func (s *SecurityManager) filterContent(ctx context.Context, request *openai.ChatCompletionRequest) (*openai.ChatCompletionRequest, *ContentFilterResult, error) {
	if s.contentFilter != nil {
		return s.contentFilter.Evaluate(ctx, request)
	}
	cf, err := NewContentFilter(s.config.ContentFiltering, s.logger)
	if err != nil {
		return request, &ContentFilterResult{Allowed: true}, err
	}
	defer func() { _ = cf.Close() }()
	return cf.Evaluate(ctx, request)
}

// estimateTokens estimates token count for a request
func (s *SecurityManager) estimateTokens(request *openai.ChatCompletionRequest) int64 {
	totalChars := 0
	for _, message := range request.Messages {
		if message.Content != nil {
			if message.Content.String != nil {
				totalChars += len(*message.Content.String)
			}
			if message.Content.Parts != nil {
				for _, part := range message.Content.Parts {
					if part.HasText() {
						totalChars += len(part.GetText())
					}
				}
			}
		}
	}
	return int64(totalChars / 4) // Rough estimation: 4 chars per token
}

// estimateCost estimates cost for a request
func (s *SecurityManager) estimateCost(request *openai.ChatCompletionRequest, model string) float64 {
	tokens := s.estimateTokens(request)
	// Simplified cost estimation - $0.001 per 1000 tokens
	return float64(tokens) * 0.001 / 1000.0
}

// Audit helper methods

func (s *SecurityManager) auditRequest(ctx context.Context, endpoint, userID, model string) {
	if s.auditLogger != nil {
		s.auditLogger.LogRequest(ctx, "POST", endpoint, 200, 0, map[string]interface{}{
			"user_id": userID,
			"model":   model,
		})
	}
}

func (s *SecurityManager) auditPIIDetection(ctx context.Context, detections []PIIDetection) {
	if s.auditLogger != nil {
		s.auditLogger.LogPIIDetection(ctx, detections, true)
	}
}

func (s *SecurityManager) auditRateLimit(ctx context.Context, userID, endpoint string, result *RateLimitResult) {
	if s.auditLogger != nil && result != nil {
		if result.AppliedLimit != nil {
			s.auditLogger.LogRateLimit(ctx, userID, endpoint, int(result.AppliedLimit.Limit), int(result.Current), result.AppliedLimit.Window)
		} else {
			s.auditLogger.LogRateLimit(ctx, userID, endpoint, 0, int(result.Current), 0)
		}
	}
}

func (s *SecurityManager) auditSecurityEvent(ctx context.Context, eventType, message string, severity AuditSeverity) {
	if s.auditLogger != nil {
		s.auditLogger.LogSecurityEvent(ctx, eventType, message, severity, nil)
	}
}

// CreateSecurityMiddleware creates HTTP middleware for security
func (s *SecurityManager) CreateSecurityMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Add request ID for tracking
			requestID := fmt.Sprintf("req_%d", time.Now().UnixNano())
			ctx := context.WithValue(r.Context(), contextKeyRequestID, requestID)

			// Add client IP
			clientIP := s.extractClientIP(r)
			ctx = context.WithValue(ctx, contextKeyClientIP, clientIP)

			// Add user agent
			ctx = context.WithValue(ctx, contextKeyUserAgent, r.UserAgent())

			r = r.WithContext(ctx)
			next.ServeHTTP(w, r)
		})
	}
}

// extractClientIP extracts client IP from request.
// Proxy headers (X-Forwarded-For, X-Real-IP) are only honored when TrustProxyHeaders is enabled.
func (s *SecurityManager) extractClientIP(r *http.Request) string {
	trustProxy := false
	if s != nil && s.config != nil {
		trustProxy = s.config.TrustProxyHeaders
		if !trustProxy && s.config.RateLimiting != nil && s.config.RateLimiting.AccessControl != nil {
			trustProxy = s.config.RateLimiting.AccessControl.TrustProxyHeaders
		}
	}
	return ExtractClientIP(r, trustProxy)
}

// Close gracefully stops background goroutines owned by SecurityManager idempotently.
func (s *SecurityManager) Close() error {
	if s == nil {
		return nil
	}
	if s.rateLimiter != nil {
		_ = s.rateLimiter.Close()
	}
	if s.auditLogger != nil {
		_ = s.auditLogger.Close()
	}
	if s.contentFilter != nil {
		_ = s.contentFilter.Close()
	}
	if s.kmsProvider != nil {
		_ = s.kmsProvider.Close()
	}
	if s.sessionManager != nil {
		_ = s.sessionManager.Close()
	}
	return nil
}

// ReleaseResources releases security resources (e.g., concurrent limits)
func (s *SecurityManager) ReleaseResources(userID, endpoint, model string) {
	if s.rateLimiter != nil {
		s.rateLimiter.ReleaseResource(userID, endpoint, model)
	}
}

// GetSecurityStats returns security statistics
func (s *SecurityManager) GetSecurityStats() map[string]interface{} {
	stats := map[string]interface{}{
		"enabled": s.config.Enabled,
	}

	if s.piiMasker != nil {
		stats["pii_masking"] = s.piiMasker.GetPIIStats()
	}

	if s.auditLogger != nil {
		stats["audit_logging"] = s.auditLogger.GetAuditStats()
	}

	if s.rateLimiter != nil {
		stats["rate_limiting"] = s.rateLimiter.GetRateLimitStats()
	}

	return stats
}
