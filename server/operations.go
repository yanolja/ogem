package server

import (
	"net/http"
	"strings"

	"github.com/yanolja/ogem/config"
)

// OperationParam is a parameter of an Operation.
type OperationParam struct {
	Name        string `json:"name"`
	In          string `json:"in"`
	Required    bool   `json:"required"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

// Operation is one public API operation of the gateway, for a host platform
// that lists a service's operations (a service catalog, an API gateway).
type Operation struct {
	Name        string           `json:"name"`
	Method      string           `json:"method"`
	Path        string           `json:"path"`
	Description string           `json:"description,omitempty"`
	Parameters  []OperationParam `json:"parameters"`
}

var canonicalOperations = []Operation{
	{Name: "list_models", Method: http.MethodGet, Path: "/v1/models", Description: "List available models", Parameters: []OperationParam{}},
	{Name: "chat_completions", Method: http.MethodPost, Path: "/v1/chat/completions", Description: "Create a chat completion", Parameters: []OperationParam{}},
	{Name: "responses", Method: http.MethodPost, Path: "/v1/responses", Description: "Create a model response", Parameters: []OperationParam{}},
	{Name: "messages", Method: http.MethodPost, Path: "/v1/messages", Description: "Create an Anthropic message", Parameters: []OperationParam{}},
	{Name: "messages_count_tokens", Method: http.MethodPost, Path: "/v1/messages/count_tokens", Description: "Count tokens in an Anthropic message request", Parameters: []OperationParam{}},
	{Name: "create_message_batch", Method: http.MethodPost, Path: "/v1/messages/batches", Description: "Create an Anthropic message batch", Parameters: []OperationParam{}},
	{Name: "list_message_batches", Method: http.MethodGet, Path: "/v1/messages/batches", Description: "List Anthropic message batches", Parameters: []OperationParam{}},
	{
		Name:        "get_message_batch",
		Method:      http.MethodGet,
		Path:        "/v1/messages/batches/:batch_id",
		Description: "Retrieve an Anthropic message batch",
		Parameters: []OperationParam{
			{Name: "batch_id", In: "path", Required: true, Type: "string", Description: "Message batch identifier"},
		},
	},
	{
		Name:        "get_message_batch_results",
		Method:      http.MethodGet,
		Path:        "/v1/messages/batches/:batch_id/results",
		Description: "Stream Anthropic message batch results",
		Parameters: []OperationParam{
			{Name: "batch_id", In: "path", Required: true, Type: "string", Description: "Message batch identifier"},
		},
	},
	{
		Name:        "cancel_message_batch",
		Method:      http.MethodPost,
		Path:        "/v1/messages/batches/:batch_id/cancel",
		Description: "Cancel an Anthropic message batch",
		Parameters: []OperationParam{
			{Name: "batch_id", In: "path", Required: true, Type: "string", Description: "Message batch identifier"},
		},
	},
	{Name: "embeddings", Method: http.MethodPost, Path: "/v1/embeddings", Description: "Create text embeddings", Parameters: []OperationParam{}},
	{Name: "image_generations", Method: http.MethodPost, Path: "/v1/images/generations", Description: "Generate images", Parameters: []OperationParam{}},
	{Name: "image_edits", Method: http.MethodPost, Path: "/v1/images/edits", Description: "Edit images", Parameters: []OperationParam{}},
	{Name: "audio_speech", Method: http.MethodPost, Path: "/v1/audio/speech", Description: "Synthesize speech from text", Parameters: []OperationParam{}},
	{Name: "audio_transcriptions", Method: http.MethodPost, Path: "/v1/audio/transcriptions", Description: "Transcribe audio to text", Parameters: []OperationParam{}},
	{Name: "rerank", Method: http.MethodPost, Path: "/v1/rerank", Description: "Rerank documents by relevance", Parameters: []OperationParam{}},
	{Name: "moderations", Method: http.MethodPost, Path: "/v1/moderations", Description: "Classify content for moderation", Parameters: []OperationParam{}},
}

// Operations lists the gateway's public operations, then one per method of
// each passthrough route marked advertise.
func Operations(routes []config.PassthroughRouteConfig) []Operation {
	ops := make([]Operation, 0, len(canonicalOperations)+len(routes))
	for _, op := range canonicalOperations {
		op.Parameters = append([]OperationParam{}, op.Parameters...)
		ops = append(ops, op)
	}
	for _, pt := range routes {
		if !pt.Advertise {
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
		opBase := sanitizeOperationName(baseName)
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
			ops = append(ops, Operation{
				Name:        opName,
				Method:      m,
				Path:        prefix,
				Description: desc,
				Parameters:  pathParams(prefix),
			})
		}
	}
	return ops
}

func pathParams(path string) []OperationParam {
	params := make([]OperationParam, 0)
	for _, seg := range strings.Split(path, "/") {
		if strings.HasPrefix(seg, ":") && len(seg) > 1 {
			params = append(params, OperationParam{
				Name:     seg[1:],
				In:       "path",
				Required: true,
				Type:     "string",
			})
		}
	}
	return params
}

func sanitizeOperationName(raw string) string {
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
