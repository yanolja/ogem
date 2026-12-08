// Package protocol provides pure, fail-closed translators between wire API
// protocols (Anthropic Messages API, OpenAI Responses API) and ogem's canonical
// OpenAI chat completion schemas, along with deterministic token estimation and
// standardized JSON error writers.
package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

var fallbackIDCounter atomic.Uint64

// generateID returns a collision-resistant identifier with the given prefix.
func generateID(prefix string) string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// Fall back to a monotonic counter if the OS entropy source fails.
		return fmt.Sprintf("%s%024x", prefix, fallbackIDCounter.Add(1))
	}
	return prefix + hex.EncodeToString(buf[:])
}

// clampInt32 saturates n into the signed 32-bit range so narrowing conversions
// never wrap silently.
func clampInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

// formatSSEFrame serializes payload with encoding/json and wraps it in a
// strictly formatted Server-Sent Events frame.
func formatSSEFrame(event string, payload any) []byte {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	var buf bytes.Buffer
	buf.Grow(len(event) + len(data) + 18)
	buf.WriteString("event: ")
	buf.WriteString(event)
	buf.WriteString("\ndata: ")
	buf.Write(data)
	buf.WriteString("\n\n")
	return buf.Bytes()
}

func cloneCacheControl(cc *openai.CacheControl) *openai.CacheControl {
	if cc == nil {
		return nil
	}
	cp := &openai.CacheControl{Type: cc.Type}
	if cc.TTL != nil {
		ttl := *cc.TTL
		cp.TTL = &ttl
	}
	return cp
}

func cloneFloat32Ptr(v *float32) *float32 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneInt32Ptr(v *int32) *int32 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneToolChoice(tc *openai.ToolChoice) *openai.ToolChoice {
	if tc == nil {
		return nil
	}
	out := &openai.ToolChoice{}
	if tc.Value != nil {
		v := *tc.Value
		out.Value = &v
	}
	if tc.Struct != nil {
		s := &openai.ToolChoiceStruct{Type: tc.Struct.Type}
		if tc.Struct.Function != nil {
			s.Function = &openai.Function{Name: tc.Struct.Function.Name}
		}
		out.Struct = s
	}
	return out
}

func newTextPart(text string, cc *openai.CacheControl) openai.Part {
	t := text
	return openai.Part{
		Type: "text",
		Text: &t,
		Content: openai.Content{
			TextContent: &openai.TextContent{Text: t},
		},
		CacheControl: cloneCacheControl(cc),
	}
}

func newImagePart(url, detail string, cc *openai.CacheControl) openai.Part {
	return openai.Part{
		Type: "image_url",
		ImageURL: &openai.ImageURL{
			URL:    url,
			Detail: detail,
		},
		Content: openai.Content{
			ImageContent: &openai.ImageContent{
				Url:    url,
				Detail: detail,
			},
		},
		CacheControl: cloneCacheControl(cc),
	}
}

// unmarshalOrderedMap validates that raw is a JSON object before decoding into
// orderedmap.Map, because orderedmap.Map.UnmarshalJSON does not check the
// opening delimiter type itself.
func unmarshalOrderedMap(raw json.RawMessage) (*orderedmap.Map, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if !json.Valid(trimmed) {
		return nil, fmt.Errorf("invalid JSON")
	}
	if trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, fmt.Errorf("expected JSON object")
	}
	m := orderedmap.New()
	if err := json.Unmarshal(trimmed, m); err != nil {
		return nil, err
	}
	return m, nil
}

func mapToOrderedMap(m map[string]any) *orderedmap.Map {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := orderedmap.New()
	for _, k := range keys {
		out.Set(k, m[k])
	}
	return out
}

func stringMapToOrderedMap(m map[string]string) *orderedmap.Map {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := orderedmap.New()
	for _, k := range keys {
		out.Set(k, m[k])
	}
	return out
}

// normalizeJSONObject ensures tool call arguments serialize as a valid JSON
// object, defaulting empty or malformed payloads to "{}".
func normalizeJSONObject(raw string) json.RawMessage {
	trimmed := bytes.TrimSpace([]byte(raw))
	if len(trimmed) == 0 || !json.Valid(trimmed) || trimmed[0] != '{' {
		return json.RawMessage(`{}`)
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(compacted.Bytes())
}

func normalizeArgumentsString(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	return trimmed
}

func extractMessageText(msg openai.Message) string {
	var sb strings.Builder
	if msg.Content != nil {
		if msg.Content.String != nil {
			sb.WriteString(*msg.Content.String)
		} else {
			for _, part := range msg.Content.Parts {
				if part.HasText() {
					sb.WriteString(part.GetText())
				}
			}
		}
	}
	if sb.Len() == 0 && msg.Refusal != nil {
		sb.WriteString(*msg.Refusal)
	}
	return sb.String()
}
