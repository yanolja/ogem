package server

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/protocol"
)

const (
	defaultNextHubDisplayName = "Ogem AI Gateway"
	defaultNextHubDescription = "Multi-provider AI gateway with OpenAI, Anthropic, and Gemini APIs"
	maxNextHubServiceDefBytes = 2 << 20 // 2 MiB bounded read for custom service definition file
)

type nextHubOperationParam struct {
	Name        string `json:"name"`
	In          string `json:"in"`
	Required    bool   `json:"required"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

type nextHubOperation struct {
	Name        string                  `json:"name"`
	Method      string                  `json:"method"`
	Path        string                  `json:"path"`
	Description string                  `json:"description,omitempty"`
	Parameters  []nextHubOperationParam `json:"parameters"`
}

type nextHubServiceDefinition struct {
	DisplayName   string             `json:"displayName"`
	Description   string             `json:"description"`
	Documentation string             `json:"documentation"`
	BaseURL       string             `json:"baseUrl"`
	Operations    []nextHubOperation `json:"operations"`
}

var canonicalNextHubOperations = []nextHubOperation{
	{Name: "list_models", Method: http.MethodGet, Path: "/v1/models", Description: "List available models", Parameters: []nextHubOperationParam{}},
	{Name: "chat_completions", Method: http.MethodPost, Path: "/v1/chat/completions", Description: "Create a chat completion", Parameters: []nextHubOperationParam{}},
	{Name: "responses", Method: http.MethodPost, Path: "/v1/responses", Description: "Create a model response", Parameters: []nextHubOperationParam{}},
	{Name: "messages", Method: http.MethodPost, Path: "/v1/messages", Description: "Create an Anthropic message", Parameters: []nextHubOperationParam{}},
	{Name: "messages_count_tokens", Method: http.MethodPost, Path: "/v1/messages/count_tokens", Description: "Count tokens in an Anthropic message request", Parameters: []nextHubOperationParam{}},
	{Name: "create_message_batch", Method: http.MethodPost, Path: "/v1/messages/batches", Description: "Create an Anthropic message batch", Parameters: []nextHubOperationParam{}},
	{Name: "list_message_batches", Method: http.MethodGet, Path: "/v1/messages/batches", Description: "List Anthropic message batches", Parameters: []nextHubOperationParam{}},
	{
		Name:        "get_message_batch",
		Method:      http.MethodGet,
		Path:        "/v1/messages/batches/:batch_id",
		Description: "Retrieve an Anthropic message batch",
		Parameters: []nextHubOperationParam{
			{Name: "batch_id", In: "path", Required: true, Type: "string", Description: "Message batch identifier"},
		},
	},
	{
		Name:        "get_message_batch_results",
		Method:      http.MethodGet,
		Path:        "/v1/messages/batches/:batch_id/results",
		Description: "Stream Anthropic message batch results",
		Parameters: []nextHubOperationParam{
			{Name: "batch_id", In: "path", Required: true, Type: "string", Description: "Message batch identifier"},
		},
	},
	{
		Name:        "cancel_message_batch",
		Method:      http.MethodPost,
		Path:        "/v1/messages/batches/:batch_id/cancel",
		Description: "Cancel an Anthropic message batch",
		Parameters: []nextHubOperationParam{
			{Name: "batch_id", In: "path", Required: true, Type: "string", Description: "Message batch identifier"},
		},
	},
	{Name: "embeddings", Method: http.MethodPost, Path: "/v1/embeddings", Description: "Create text embeddings", Parameters: []nextHubOperationParam{}},
	{Name: "image_generations", Method: http.MethodPost, Path: "/v1/images/generations", Description: "Generate images", Parameters: []nextHubOperationParam{}},
	{Name: "image_edits", Method: http.MethodPost, Path: "/v1/images/edits", Description: "Edit images", Parameters: []nextHubOperationParam{}},
	{Name: "audio_speech", Method: http.MethodPost, Path: "/v1/audio/speech", Description: "Synthesize speech from text", Parameters: []nextHubOperationParam{}},
	{Name: "audio_transcriptions", Method: http.MethodPost, Path: "/v1/audio/transcriptions", Description: "Transcribe audio to text", Parameters: []nextHubOperationParam{}},
	{Name: "rerank", Method: http.MethodPost, Path: "/v1/rerank", Description: "Rerank documents by relevance", Parameters: []nextHubOperationParam{}},
	{Name: "moderations", Method: http.MethodPost, Path: "/v1/moderations", Description: "Classify content for moderation", Parameters: []nextHubOperationParam{}},
}

func extractNextHubPathParams(path string) []nextHubOperationParam {
	params := make([]nextHubOperationParam, 0)
	for _, seg := range strings.Split(path, "/") {
		if strings.HasPrefix(seg, ":") && len(seg) > 1 {
			params = append(params, nextHubOperationParam{
				Name:     seg[1:],
				In:       "path",
				Required: true,
				Type:     "string",
			})
		}
	}
	return params
}

func sanitizeRequestHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 255 {
		return "localhost"
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c <= 0x20 || c >= 0x7f || c == '/' || c == '\\' || c == '?' || c == '#' || c == '@' {
			return "localhost"
		}
	}
	return trimmed
}

func isLocalRequestHost(host string) bool {
	hostname := strings.TrimSpace(host)
	if h, _, err := net.SplitHostPort(hostname); err == nil {
		hostname = h
	}
	hostname = strings.ToLower(strings.Trim(hostname, "[]"))
	return hostname == "" || hostname == "localhost" || hostname == "127.0.0.1" || hostname == "::1" || strings.HasSuffix(hostname, ".localhost")
}

func resolveNextHubBaseURL(cfg *config.NextHubConfig, r *http.Request) string {
	if cfg != nil && strings.TrimSpace(cfg.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	}

	host := "localhost"
	if r != nil {
		host = sanitizeRequestHost(r.Host)
	}

	scheme := "http"
	if !isLocalRequestHost(host) {
		scheme = "https"
	}
	if r != nil {
		if fwdProto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); fwdProto != "" {
			if first, _, ok := strings.Cut(fwdProto, ","); ok {
				fwdProto = first
			}
			switch strings.ToLower(strings.TrimSpace(fwdProto)) {
			case "http":
				scheme = "http"
			case "https":
				scheme = "https"
			default:
				if r.TLS != nil || !isLocalRequestHost(host) {
					scheme = "https"
				}
			}
		} else if r.TLS != nil {
			scheme = "https"
		}
	}

	return strings.TrimRight(scheme+"://"+host, "/")
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	cleaned := filepath.Clean(path)
	// #nosec G304 -- operator-configured NextHub.ServiceDefinitionFile path
	f, err := os.Open(cleaned)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum allowed size of %d bytes", maxBytes)
	}
	return data, nil
}

func sanitizeNextHubOpName(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else if r == '/' || r == ' ' || r == '.' {
			b.WriteByte('_')
		}
	}
	name := strings.Trim(b.String(), "_-")
	if name == "" {
		return "passthrough"
	}
	return name
}

// HandleNextHubServiceDefinition implements GET /nexthub/service.json returning
// a NEXT Hub `service sync` compatible service discovery definition.
func (s *ModelProxy) HandleNextHubServiceDefinition(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	s.mutex.RLock()
	var (
		nhCfg     *config.NextHubConfig
		ptConfigs []config.PassthroughRouteConfig
	)
	if s.config != nil {
		if s.config.NextHub != nil {
			cp := *s.config.NextHub
			nhCfg = &cp
		}
		if len(s.config.PassthroughRoutes) > 0 {
			ptConfigs = append([]config.PassthroughRouteConfig(nil), s.config.PassthroughRoutes...)
		}
	}
	s.mutex.RUnlock()

	baseURL := resolveNextHubBaseURL(nhCfg, r)

	if nhCfg != nil && strings.TrimSpace(nhCfg.ServiceDefinitionFile) != "" {
		raw, err := readBoundedFile(strings.TrimSpace(nhCfg.ServiceDefinitionFile), maxNextHubServiceDefBytes)
		if err != nil {
			if s.logger != nil {
				s.logger.Warnw("Failed to read NEXT Hub service definition file", "error", err)
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "service_definition_error", "Failed to load service definition")
			return
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			if s.logger != nil {
				s.logger.Warnw("Invalid NEXT Hub service definition JSON file", "error", err)
			}
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "service_definition_error", "Invalid service definition JSON")
			return
		}
		obj["baseUrl"] = baseURL
		if err := writeJSON(w, obj); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode NEXT Hub service definition response", "error", err)
		}
		return
	}

	displayName := defaultNextHubDisplayName
	description := defaultNextHubDescription
	documentation := ""
	if nhCfg != nil {
		if v := strings.TrimSpace(nhCfg.DisplayName); v != "" {
			displayName = v
		}
		if v := strings.TrimSpace(nhCfg.Description); v != "" {
			description = v
		}
		documentation = strings.TrimSpace(nhCfg.Documentation)
	}

	ops := make([]nextHubOperation, 0, len(canonicalNextHubOperations)+len(ptConfigs))
	ops = append(ops, canonicalNextHubOperations...)

	for _, pt := range ptConfigs {
		if !pt.PublicInNextHub {
			continue
		}
		prefix, err := normalizePassthroughPrefix(pt.PathPrefix)
		if err != nil {
			continue
		}
		baseName := pt.Name
		if strings.TrimSpace(baseName) == "" {
			baseName = prefix
		}
		opBase := sanitizeNextHubOpName(baseName)
		desc := strings.TrimSpace(pt.Description)

		methods := make([]string, 0, len(pt.AllowedMethods))
		for _, m := range pt.AllowedMethods {
			if upper := strings.ToUpper(strings.TrimSpace(m)); upper != "" {
				methods = append(methods, upper)
			}
		}
		if len(methods) == 0 {
			methods = []string{http.MethodPost}
		}
		for _, m := range methods {
			opName := opBase
			if len(methods) > 1 {
				opName = opBase + "_" + strings.ToLower(m)
			}
			ops = append(ops, nextHubOperation{
				Name:        opName,
				Method:      m,
				Path:        prefix,
				Description: desc,
				Parameters:  extractNextHubPathParams(prefix),
			})
		}
	}

	def := nextHubServiceDefinition{
		DisplayName:   displayName,
		Description:   description,
		Documentation: documentation,
		BaseURL:       baseURL,
		Operations:    ops,
	}
	if err := writeJSON(w, def); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode NEXT Hub service definition response", "error", err)
	}
}
