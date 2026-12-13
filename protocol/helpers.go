// Package protocol provides pure, fail-closed translators between wire API
// protocols (Anthropic Messages API, OpenAI Responses API) and ogem's canonical
// OpenAI chat completion schemas, along with deterministic token estimation and
// standardized JSON error writers.
package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/goccy/go-json"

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
	if len(prefix) <= 16 {
		var out [40]byte
		copy(out[:len(prefix)], prefix)
		hex.Encode(out[len(prefix):len(prefix)+24], buf[:])
		return string(out[:len(prefix)+24])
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

var sseBuildBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

const maxPooledProtoSSEBufCap = 64 << 10

// formatSSEFrame serializes payload with go-json and wraps it in a
// strictly formatted Server-Sent Events frame using a pooled buffer.
func formatSSEFrame(event string, payload any) []byte {
	buf, _ := sseBuildBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, 512))
	}
	buf.Reset()
	buf.WriteString("event: ")
	buf.WriteString(event)
	buf.WriteString("\ndata: ")
	if err := json.NewEncoder(buf).Encode(payload); err != nil {
		if buf.Cap() <= maxPooledProtoSSEBufCap {
			buf.Reset()
			sseBuildBufPool.Put(buf)
		}
		return nil
	}
	// json.Encoder.Encode appends a single '\n'; add one more '\n' for SSE framing.
	buf.WriteByte('\n')
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	if buf.Cap() <= maxPooledProtoSSEBufCap {
		buf.Reset()
		sseBuildBufPool.Put(buf)
	}
	return out
}

const lowerHexDigits = "0123456789abcdef"

// appendJSONString appends s as a JSON-encoded string literal matching encoding/json
// escaping semantics (including HTML-safe <, >, & and control characters) with a
// zero-allocation fast path for ASCII text.
func appendJSONString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			raw, err := json.Marshal(s)
			if err != nil {
				return append(dst, `""`...)
			}
			return append(dst, raw...)
		}
	}
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&' {
			continue
		}
		if start < i {
			dst = append(dst, s[start:i]...)
		}
		switch c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', lowerHexDigits[c>>4], lowerHexDigits[c&0x0f])
		}
		start = i + 1
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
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

func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	cp := make(json.RawMessage, len(trimmed))
	copy(cp, trimmed)
	return cp
}

func isNonEmptyJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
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
