package copy

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unmarshalFailType struct {
	Value string `json:"value"`
}

func (u unmarshalFailType) MarshalJSON() ([]byte, error) {
	return []byte(`{"value":"ok"}`), nil
}

func (u *unmarshalFailType) UnmarshalJSON(_ []byte) error {
	return errors.New("forced unmarshal error")
}

func TestDeep(t *testing.T) {
	t.Run("Deep copied int type", func(t *testing.T) {
		original := 42
		copied, err := Deep(original)
		assert.NoError(t, err)
		assert.Equal(t, original, copied)
	})

	t.Run("Deep copied bool type", func(t *testing.T) {
		original := true
		copied, err := Deep(original)
		assert.NoError(t, err)
		assert.Equal(t, original, copied)
	})

	t.Run("Deep copied string type", func(t *testing.T) {
		original := "string"
		copied, err := Deep(original)
		assert.NoError(t, err)
		assert.Equal(t, original, copied)
	})

	t.Run("Fails copied in case nil", func(t *testing.T) {
		original := error(nil)
		copied, err := Deep(original)
		assert.NoError(t, err)
		assert.Equal(t, original, copied)
	})

	t.Run("Deep copied any types", func(t *testing.T) {
		original := []any{1, 'a', "test", true, 42.0, []any{1, 2, 3}, map[string]any{"key": "value"}}
		copied, err := Deep(original)
		copied[0] = 2
		copied[1] = 'b'
		copied[4] = 'c'
		assert.NoError(t, err)
		assert.NotEqual(t, original, copied)
	})

	t.Run("Successfully deep copy pointer types", func(t *testing.T) {
		str := "test"
		original := &str
		copied, err := Deep(original)
		assert.NoError(t, err)
		assert.NotSame(t, original, copied)
		assert.Equal(t, *original, *copied)
		*copied = "new"
		assert.NotEqual(t, *original, *copied)
	})

	t.Run("Fails copying struct{}{}", func(t *testing.T) {
		original := struct{}{}
		copied, err := Deep(original)
		assert.NoError(t, err)
		assert.Equal(t, original, copied)
	})

	t.Run("Deep copies nested struct independently", func(t *testing.T) {
		type payload struct {
			Model  string            `json:"model"`
			Tags   []string          `json:"tags"`
			Meta   map[string]string `json:"meta"`
			Budget *int              `json:"budget"`
		}
		budget := 2048
		orig := payload{
			Model:  "claude-sonnet-5-5",
			Tags:   []string{"a", "b"},
			Meta:   map[string]string{"env": "prod"},
			Budget: &budget,
		}
		copied, err := Deep(orig)
		require.NoError(t, err)
		assert.Equal(t, orig, copied)

		copied.Tags[0] = "changed"
		copied.Meta["env"] = "dev"
		*copied.Budget = 4096

		assert.Equal(t, "a", orig.Tags[0])
		assert.Equal(t, "prod", orig.Meta["env"])
		assert.Equal(t, 2048, *orig.Budget)
	})

	t.Run("Returns error when json.Marshal fails on channel", func(t *testing.T) {
		ch := make(chan int)
		copied, err := Deep(ch)
		require.Error(t, err)
		assert.Nil(t, copied)
	})

	t.Run("Returns error when json.Marshal fails on NaN float", func(t *testing.T) {
		copied, err := Deep(math.NaN())
		require.Error(t, err)
		assert.Equal(t, 0.0, copied)
	})

	t.Run("Returns error when json.Unmarshal fails", func(t *testing.T) {
		orig := unmarshalFailType{Value: "hello"}
		copied, err := Deep(orig)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forced unmarshal error")
		assert.Empty(t, copied.Value)
	})
}
