package orderedmap

import (
	"bytes"
	"fmt"
	"math"
	"strconv"

	json "github.com/goccy/go-json"
)

type Map struct {
	order []string
	data  map[string]any
}

type Entry struct {
	Key   string
	Value any
}

func New() *Map {
	return &Map{
		order: make([]string, 0),
		data:  make(map[string]any),
	}
}

func newWithCap(capacity int) *Map {
	return &Map{
		order: make([]string, 0, capacity),
		data:  make(map[string]any, capacity),
	}
}

func (n *Map) Keys() []string {
	return n.order
}

func (n *Map) Entries() []Entry {
	entries := make([]Entry, 0, len(n.order))
	for _, key := range n.order {
		entries = append(entries, Entry{
			Key:   key,
			Value: n.data[key],
		})
	}
	return entries
}

func (n *Map) Set(key string, value any) {
	if _, exists := n.data[key]; !exists {
		n.order = append(n.order, key)
	}
	n.data[key] = value
}

func (n *Map) Get(key string) (any, bool) {
	value, exists := n.data[key]
	return value, exists
}

func (n *Map) MarshalJSON() ([]byte, error) {
	if n == nil {
		return []byte("null"), nil
	}
	initCap := 2
	if len(n.order) > 0 {
		initCap = len(n.order) * 32
	}
	return n.appendJSON(make([]byte, 0, initCap))
}

func (n *Map) appendJSON(dst []byte) ([]byte, error) {
	dst = append(dst, '{')
	for i, key := range n.order {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, key)
		dst = append(dst, ':')
		var err error
		dst, err = appendJSONValue(dst, n.data[key])
		if err != nil {
			return nil, err
		}
	}
	dst = append(dst, '}')
	return dst, nil
}

func appendJSONValue(dst []byte, v any) ([]byte, error) {
	switch val := v.(type) {
	case nil:
		return append(dst, "null"...), nil
	case string:
		return appendJSONString(dst, val), nil
	case bool:
		if val {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case int:
		return strconv.AppendInt(dst, int64(val), 10), nil
	case int64:
		return strconv.AppendInt(dst, val, 10), nil
	case float64:
		if !math.IsNaN(val) && !math.IsInf(val, 0) && val == math.Trunc(val) && val >= -1e15 && val <= 1e15 {
			return strconv.AppendInt(dst, int64(val), 10), nil
		}
		raw, err := json.Marshal(val)
		if err != nil {
			return nil, err
		}
		return append(dst, raw...), nil
	case *Map:
		if val == nil {
			return append(dst, "null"...), nil
		}
		return val.appendJSON(dst)
	case []any:
		if val == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		var err error
		for i, elem := range val {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = appendJSONValue(dst, elem)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	case []string:
		if val == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		for i, elem := range val {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendJSONString(dst, elem)
		}
		return append(dst, ']'), nil
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return append(dst, raw...), nil
	}
}

func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' && c < 0x80 {
			continue
		}
		if c >= 0x80 {
			// Preserve valid UTF-8 directly except U+2028/U+2029 handled via fallback.
			if c != 0xe2 {
				continue
			}
			if i+2 >= len(s) || s[i+1] != 0x80 || (s[i+2] != 0xa8 && s[i+2] != 0xa9) {
				continue
			}
		}
		if start < i {
			dst = append(dst, s[start:i]...)
		}
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		case 0xe2:
			if s[i+2] == 0xa8 {
				dst = append(dst, `\u2028`...)
			} else {
				dst = append(dst, `\u2029`...)
			}
			i += 2
		default:
			const hex = "0123456789abcdef"
			dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0x0f])
		}
		start = i + 1
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

func firstNonSpaceByte(b []byte) byte {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return c
		}
	}
	return 0
}

func (n *Map) UnmarshalJSON(data []byte) error {
	n.order = make([]string, 0, 4)
	n.data = make(map[string]any, 4)

	jsonDecoder := json.NewDecoder(bytes.NewReader(data))

	// Consume the opening brace.
	if _, err := jsonDecoder.Token(); err != nil {
		return err
	}

	for jsonDecoder.More() {
		keyToken, err := jsonDecoder.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return fmt.Errorf("expected string key, got %T", keyToken)
		}

		var value json.RawMessage
		if err := jsonDecoder.Decode(&value); err != nil {
			return err
		}

		if firstNonSpaceByte(value) == '{' {
			nested := newWithCap(4)
			if err := nested.UnmarshalJSON(value); err != nil {
				return err
			}
			n.Set(key, nested)
			continue
		}

		var parsed any
		if err := json.Unmarshal(value, &parsed); err != nil {
			return err
		}
		n.Set(key, parsed)
	}

	// Consume the closing brace.
	if _, err := jsonDecoder.Token(); err != nil {
		return err
	}

	return nil
}
