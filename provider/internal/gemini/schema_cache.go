package gemini

import (
	"fmt"
	"math"
	"sync/atomic"

	"github.com/yanolja/ogem/utils/orderedmap"
)

const (
	geminiSchemaCacheSize = 256
	fnvOffset64           = uint64(14695981039346656037)
	fnvPrime64            = uint64(1099511628211)
)

type cachedGeminiSchema struct {
	hash   uint64
	schema map[string]any
}

var geminiSchemaCache [geminiSchemaCacheSize]atomic.Pointer[cachedGeminiSchema]

func fnvAddByte(h uint64, b byte) uint64 {
	h ^= uint64(b)
	return h * fnvPrime64
}

func fnvAddUint64(h, v uint64) uint64 {
	for i := 0; i < 8; i++ {
		h ^= uint64(byte(v))
		h *= fnvPrime64
		v >>= 8
	}
	return h
}

func fnvAddInt64(h uint64, v int64) uint64 {
	for i := 0; i < 8; i++ {
		h ^= uint64(byte(v & 0xff))
		h *= fnvPrime64
		v >>= 8
	}
	return h
}

func fnvAddString(h uint64, s string) uint64 {
	h = fnvAddUint64(h, uint64(len(s)))
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func hashAndValidateOrderedMap(m *orderedmap.Map, state *jsonSchemaWalkState, h uint64) (uint64, bool, error) {
	if m == nil {
		return fnvAddByte(h, '0'), true, nil
	}
	if state.depth >= MaxSchemaDepth {
		return 0, false, fmt.Errorf("schema nesting depth exceeds maximum of %d", MaxSchemaDepth)
	}
	state.nodes++
	if state.nodes > MaxSchemaNodes {
		return 0, false, fmt.Errorf("schema node count exceeds maximum of %d", MaxSchemaNodes)
	}

	state.depth++
	keys := m.Keys()
	h = fnvAddByte(h, '{')
	h = fnvAddUint64(h, uint64(len(keys)))
	cacheable := true
	for _, k := range keys {
		h = fnvAddString(h, k)
		rawVal, _ := m.Get(k)
		var valOK bool
		var err error
		h, valOK, err = hashAndValidateValue(rawVal, state, h)
		if err != nil {
			state.depth--
			return 0, false, err
		}
		if !valOK {
			cacheable = false
		}
	}
	state.depth--
	return fnvAddByte(h, '}'), cacheable, nil
}

func hashAndValidateValue(v any, state *jsonSchemaWalkState, h uint64) (uint64, bool, error) {
	switch val := v.(type) {
	case nil:
		return fnvAddByte(h, 'n'), true, nil
	case string:
		h = fnvAddByte(h, 's')
		return fnvAddString(h, val), true, nil
	case bool:
		if val {
			return fnvAddByte(h, 'T'), true, nil
		}
		return fnvAddByte(h, 'F'), true, nil
	case int:
		h = fnvAddByte(h, 'i')
		return fnvAddInt64(h, int64(val)), true, nil
	case int64:
		h = fnvAddByte(h, 'I')
		return fnvAddInt64(h, val), true, nil
	case float64:
		if math.IsNaN(val) {
			return h, false, nil
		}
		h = fnvAddByte(h, 'f')
		return fnvAddUint64(h, math.Float64bits(val)), true, nil
	case *orderedmap.Map:
		return hashAndValidateOrderedMap(val, state, h)
	case []string:
		h = fnvAddByte(h, 'S')
		h = fnvAddUint64(h, uint64(len(val)))
		for _, elem := range val {
			h = fnvAddString(h, elem)
		}
		return h, true, nil
	case []any:
		if state.depth >= MaxSchemaDepth {
			return 0, false, fmt.Errorf("schema nesting depth exceeds maximum of %d", MaxSchemaDepth)
		}
		state.depth++
		h = fnvAddByte(h, '[')
		h = fnvAddUint64(h, uint64(len(val)))
		cacheable := true
		for _, elem := range val {
			var ok bool
			var err error
			h, ok, err = hashAndValidateValue(elem, state, h)
			if err != nil {
				state.depth--
				return 0, false, err
			}
			if !ok {
				cacheable = false
			}
		}
		state.depth--
		return fnvAddByte(h, ']'), cacheable, nil
	case map[string]any:
		if state.depth >= MaxSchemaDepth {
			return 0, false, fmt.Errorf("schema nesting depth exceeds maximum of %d", MaxSchemaDepth)
		}
		state.nodes++
		if state.nodes > MaxSchemaNodes {
			return 0, false, fmt.Errorf("schema node count exceeds maximum of %d", MaxSchemaNodes)
		}
		state.depth++
		var combined uint64
		cacheable := true
		for k, elem := range val {
			eh := fnvAddString(fnvOffset64, k)
			var ok bool
			var err error
			eh, ok, err = hashAndValidateValue(elem, state, eh)
			if err != nil {
				state.depth--
				return 0, false, err
			}
			if !ok {
				cacheable = false
			}
			combined ^= eh
		}
		state.depth--
		h = fnvAddByte(h, 'M')
		h = fnvAddUint64(h, uint64(len(val)))
		return fnvAddUint64(h, combined), cacheable, nil
	default:
		return h, false, nil
	}
}

func orderedMapEqualsPlainMap(m *orderedmap.Map, plain map[string]any) bool {
	if m == nil {
		return plain == nil
	}
	if plain == nil {
		return false
	}
	keys := m.Keys()
	if len(keys) != len(plain) {
		return false
	}
	for _, k := range keys {
		pv, ok := plain[k]
		if !ok {
			return false
		}
		mv, _ := m.Get(k)
		if !schemaValueEquals(mv, pv) {
			return false
		}
	}
	return true
}

func plainMapEqualsPlainMap(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !schemaValueEquals(av, bv) {
			return false
		}
	}
	return true
}

func schemaValueEquals(src, cached any) bool {
	switch sv := src.(type) {
	case nil:
		return cached == nil
	case string:
		cv, ok := cached.(string)
		return ok && sv == cv
	case bool:
		cv, ok := cached.(bool)
		return ok && sv == cv
	case int:
		cv, ok := cached.(int)
		return ok && sv == cv
	case int64:
		cv, ok := cached.(int64)
		return ok && sv == cv
	case float64:
		cv, ok := cached.(float64)
		return ok && sv == cv
	case *orderedmap.Map:
		if sv == nil {
			return cached == nil
		}
		cm, ok := cached.(map[string]any)
		return ok && orderedMapEqualsPlainMap(sv, cm)
	case map[string]any:
		cm, ok := cached.(map[string]any)
		return ok && plainMapEqualsPlainMap(sv, cm)
	case []string:
		cs, ok := cached.([]string)
		if !ok || len(sv) != len(cs) {
			return false
		}
		for i := range sv {
			if sv[i] != cs[i] {
				return false
			}
		}
		return true
	case []any:
		cs, ok := cached.([]any)
		if !ok || len(sv) != len(cs) {
			return false
		}
		for i := range sv {
			if !schemaValueEquals(sv[i], cs[i]) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// toGeminiJSONSchemaReadOnly converts schema into a read-only plain JSON schema map,
// using a lock-free content-verified cache so repeated tool/response schemas across
// requests avoid per-request recursive map allocations while staying collision-proof
// and immune to input mutation.
func toGeminiJSONSchemaReadOnly(schema *orderedmap.Map) (map[string]any, error) {
	if schema == nil {
		return nil, nil
	}
	var validateState jsonSchemaWalkState
	hash, cacheable, err := hashAndValidateOrderedMap(schema, &validateState, fnvOffset64)
	if err != nil {
		return nil, err
	}
	if cacheable {
		slot := &geminiSchemaCache[hash&(geminiSchemaCacheSize-1)]
		if entry := slot.Load(); entry != nil && entry.hash == hash && orderedMapEqualsPlainMap(schema, entry.schema) {
			return entry.schema, nil
		}
		var state jsonSchemaWalkState
		converted, convErr := state.convertMap(schema)
		if convErr != nil {
			return nil, convErr
		}
		slot.Store(&cachedGeminiSchema{
			hash:   hash,
			schema: converted,
		})
		return converted, nil
	}
	var state jsonSchemaWalkState
	return state.convertMap(schema)
}
