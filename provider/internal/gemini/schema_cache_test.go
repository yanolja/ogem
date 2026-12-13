package gemini

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/utils/orderedmap"
)

func buildTestToolSchema(desc string) *orderedmap.Map {
	params := orderedmap.New()
	params.Set("type", "object")
	props := orderedmap.New()
	loc := orderedmap.New()
	loc.Set("type", "string")
	loc.Set("description", desc)
	props.Set("location", loc)
	params.Set("properties", props)
	params.Set("required", []string{"location"})
	return params
}

func TestToGeminiJSONSchemaReadOnlyCacheAndMutationSafety(t *testing.T) {
	s1 := buildTestToolSchema("City name")
	got1, err := toGeminiJSONSchemaReadOnly(s1)
	require.NoError(t, err)
	assert.Equal(t, "object", got1["type"])

	// Distinct *orderedmap.Map with identical content hits cache cleanly.
	s2 := buildTestToolSchema("City name")
	got2, err := toGeminiJSONSchemaReadOnly(s2)
	require.NoError(t, err)
	assert.Equal(t, got1, got2)

	// Mutating s1 immediately bypasses stale cached entry and returns updated content.
	s1.Set("additionalProperties", false)
	got3, err := toGeminiJSONSchemaReadOnly(s1)
	require.NoError(t, err)
	assert.Equal(t, false, got3["additionalProperties"])
	assert.NotContains(t, got1, "additionalProperties")

	// Depth limit is enforced even through cached entry point.
	deep := orderedmap.New()
	cur := deep
	for i := 0; i < MaxSchemaDepth+2; i++ {
		next := orderedmap.New()
		cur.Set("nested", next)
		cur = next
	}
	_, err = toGeminiJSONSchemaReadOnly(deep)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nesting depth")

	// Concurrent reads and writes remain race-free.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				schema := buildTestToolSchema("City name")
				if (id+i)%2 == 1 {
					schema.Set("additionalProperties", false)
				}
				m, convErr := toGeminiJSONSchemaReadOnly(schema)
				require.NoError(t, convErr)
				assert.Equal(t, "object", m["type"])
			}
		}(g)
	}
	wg.Wait()
}
