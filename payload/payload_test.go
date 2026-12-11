package payload

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"
)

func boolPtr(b bool) *bool { return &b }

func TestEnginePhaseOrderingAndAllRuleTypes(t *testing.T) {
	cfg := RulesConfig{
		// Intentionally put rules in reverse order inside Rules to verify phase
		// ordering: default -> override -> replace -> filter.
		Rules: []Rule{
			{
				Name:  "filter-secret-field",
				Type:  RuleTypeFilter,
				Paths: []string{"internal_debug", "metadata.secret"},
			},
			{
				Name:    "replace-system-tag",
				Type:    RuleTypeReplace,
				Path:    "system",
				Pattern: `v[0-9]+`,
				Value:   "v99",
			},
			{
				Name:   "override-reasoning",
				Type:   RuleTypeOverride,
				Models: []string{"gpt-5*"},
				Params: map[string]any{
					"reasoning.effort": "high",
					"max_tokens":       8192,
				},
			},
			{
				Name: "default-temperature-and-null",
				Type: RuleTypeDefault,
				Params: map[string]any{
					"temperature": 0.3,
					"top_p":       0.95,
					"store":       true,
					"seed":        42,
				},
			},
		},
	}

	eng, err := NewEngine(cfg)
	require.NoError(t, err)
	assert.True(t, eng.Enabled())
	assert.Equal(t, 4, eng.RuleCount())

	orig := []byte(`{"model":"gpt-5-codex","temperature":0,"top_p":null,"store":false,"system":"prompt v1 and v2","internal_debug":true,"metadata":{"secret":"dropme","keep":"yes"}}`)
	snapshot := append([]byte(nil), orig...)

	out, modified, err := eng.ApplyRequest(MatchContext{
		Model:    "gpt-5-codex",
		Protocol: "openai",
		Provider: "openai",
	}, orig)
	require.NoError(t, err)
	assert.True(t, modified)
	// Caller slice must NEVER be mutated.
	assert.Equal(t, snapshot, orig)

	// default did NOT overwrite existing 0 or false, DID set null top_p and missing seed.
	assert.Equal(t, float64(0), gjson.GetBytes(out, "temperature").Float())
	assert.Equal(t, false, gjson.GetBytes(out, "store").Bool())
	assert.Equal(t, 0.95, gjson.GetBytes(out, "top_p").Float())
	assert.Equal(t, int64(42), gjson.GetBytes(out, "seed").Int())

	// override unconditionally set nested reasoning.effort and max_tokens.
	assert.Equal(t, "high", gjson.GetBytes(out, "reasoning.effort").String())
	assert.Equal(t, int64(8192), gjson.GetBytes(out, "max_tokens").Int())

	// replace ran regex substitution on existing system string.
	assert.Equal(t, "prompt v99 and v99", gjson.GetBytes(out, "system").String())

	// filter deleted internal_debug and metadata.secret, preserving metadata.keep.
	assert.False(t, gjson.GetBytes(out, "internal_debug").Exists())
	assert.False(t, gjson.GetBytes(out, "metadata.secret").Exists())
	assert.Equal(t, "yes", gjson.GetBytes(out, "metadata.keep").String())
}

func TestEngineReplaceOnlyWhenPathExists(t *testing.T) {
	eng, err := NewEngine(RulesConfig{
		Replace: []Rule{
			{
				Name: "direct-replace",
				Params: map[string]any{
					"service_tier": "priority",
					"missing_key":  "should_not_appear",
				},
			},
			{
				Name:    "regex-on-non-string",
				Path:    "max_tokens",
				Pattern: "100",
				Value:   "200",
			},
		},
	})
	require.NoError(t, err)

	body := []byte(`{"service_tier":"auto","max_tokens":100}`)
	out, modified, err := eng.ApplyRequest(MatchContext{Model: "claude-sonnet-4"}, body)
	require.NoError(t, err)
	assert.True(t, modified)
	assert.Equal(t, "priority", gjson.GetBytes(out, "service_tier").String())
	assert.False(t, gjson.GetBytes(out, "missing_key").Exists())
	// Non-string max_tokens was skipped cleanly by regex replace.
	assert.Equal(t, int64(100), gjson.GetBytes(out, "max_tokens").Int())
}

func TestEngineMatchersModelsProtocolsProvidersHeadersAndWhen(t *testing.T) {
	eng, err := NewEngine(RulesConfig{
		Override: []Rule{
			{
				Name:      "scoped-rule",
				Models:    []string{"claude-*", "anthropic/claude-*"},
				Protocols: []string{"anthropic", "openai"},
				Providers: []string{"claude", "vertex"},
				Headers: map[string]string{
					"X-Tenant": "acme-*",
					"X-Tier":   "enterprise",
				},
				When: []Condition{
					{Path: "stream", Equals: true},
					{Path: "thinking", Exists: boolPtr(false)},
					{Path: "messages.0.content", Contains: "analyze"},
					{Path: "model", Regex: `^claude-[0-9]+`},
				},
				Params: map[string]any{
					"thinking.type":          "enabled",
					"thinking.budget_tokens": 4096,
				},
			},
		},
	})
	require.NoError(t, err)

	matchingBody := []byte(`{"model":"claude-4-sonnet","stream":true,"messages":[{"role":"user","content":"please analyze this"}]}`)
	matchingCtx := MatchContext{
		Model:    "claude-4-sonnet",
		Protocol: "anthropic",
		Provider: "vertex",
		Headers: http.Header{
			"x-tenant": []string{"acme-prod"}, // non-canonical key should still match!
			"X-Tier":   []string{"enterprise"},
		},
	}

	out, modified, err := eng.ApplyRequest(matchingCtx, matchingBody)
	require.NoError(t, err)
	assert.True(t, modified)
	assert.Equal(t, "enabled", gjson.GetBytes(out, "thinking.type").String())
	assert.Equal(t, int64(4096), gjson.GetBytes(out, "thinking.budget_tokens").Int())

	// Non-matching model
	_, modified, err = eng.ApplyRequest(MatchContext{
		Model: "gpt-4o", Protocol: "anthropic", Provider: "vertex", Headers: matchingCtx.Headers,
	}, matchingBody)
	require.NoError(t, err)
	assert.False(t, modified)

	// Non-matching protocol
	_, modified, err = eng.ApplyRequest(MatchContext{
		Model: "claude-4-sonnet", Protocol: "gemini", Provider: "vertex", Headers: matchingCtx.Headers,
	}, matchingBody)
	require.NoError(t, err)
	assert.False(t, modified)

	// Non-matching provider
	_, modified, err = eng.ApplyRequest(MatchContext{
		Model: "claude-4-sonnet", Protocol: "anthropic", Provider: "openrouter", Headers: matchingCtx.Headers,
	}, matchingBody)
	require.NoError(t, err)
	assert.False(t, modified)

	// Non-matching header
	_, modified, err = eng.ApplyRequest(MatchContext{
		Model: "claude-4-sonnet", Protocol: "anthropic", Provider: "vertex",
		Headers: http.Header{"X-Tenant": []string{"other-corp"}, "X-Tier": []string{"enterprise"}},
	}, matchingBody)
	require.NoError(t, err)
	assert.False(t, modified)

	// Non-matching when condition (thinking already exists)
	withThinking := []byte(`{"model":"claude-4-sonnet","stream":true,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"please analyze this"}]}`)
	_, modified, err = eng.ApplyRequest(matchingCtx, withThinking)
	require.NoError(t, err)
	assert.False(t, modified)
}

func TestEngineRequestVsResponseDirection(t *testing.T) {
	eng, err := NewEngine(RulesConfig{
		Override: []Rule{
			{
				Name:      "req-default-dir",
				Models:    []string{"*"},
				Params:    map[string]any{"from_req_rule": true},
				Direction: "", // defaults to request
			},
			{
				Name:      "resp-tag",
				Direction: DirectionResponse,
				Models:    []string{"*"},
				Params:    map[string]any{"x_gateway": "ogem"},
			},
		},
		Filter: []Rule{
			{
				Name:      "resp-strip-fingerprint",
				Direction: DirectionResponse,
				Path:      "system_fingerprint",
			},
		},
	})
	require.NoError(t, err)

	reqBody := []byte(`{"model":"gpt-5","system_fingerprint":"keep-on-req"}`)
	reqOut, mod, err := eng.ApplyRequest(MatchContext{Model: "gpt-5"}, reqBody)
	require.NoError(t, err)
	assert.True(t, mod)
	assert.True(t, gjson.GetBytes(reqOut, "from_req_rule").Bool())
	assert.False(t, gjson.GetBytes(reqOut, "x_gateway").Exists())
	assert.Equal(t, "keep-on-req", gjson.GetBytes(reqOut, "system_fingerprint").String())

	respBody := []byte(`{"id":"resp_1","system_fingerprint":"fp_123"}`)
	respOut, mod, err := eng.ApplyResponse(MatchContext{Model: "gpt-5"}, respBody)
	require.NoError(t, err)
	assert.True(t, mod)
	assert.False(t, gjson.GetBytes(respOut, "from_req_rule").Exists())
	assert.Equal(t, "ogem", gjson.GetBytes(respOut, "x_gateway").String())
	assert.False(t, gjson.GetBytes(respOut, "system_fingerprint").Exists())
}

func TestEngineYAMLAndJSONRoundTrip(t *testing.T) {
	yamlDoc := `
enabled: true
default:
  - name: default-effort
    models: ["gpt-5*", "o3*"]
    protocols: ["responses", "openai"]
    params:
      reasoning.effort: medium
      max_output_tokens: 4096
override:
  - name: force-vertex-safety
    providers: ["vertex"]
    when:
      - path: tools
        exists: true
      - path: tags
        contains: prod
    params:
      parallel_tool_calls: false
replace:
  - name: scrub-old-model
    path: metadata.env
    pattern: "^dev-"
    value: "prod-"
filter:
  - name: drop-debug
    direction: response
    paths: ["debug", "internal_trace"]
`
	var cfg RulesConfig
	require.NoError(t, yaml.Unmarshal([]byte(yamlDoc), &cfg))

	// Round-trip through JSON as Admin API would.
	rawJSON, err := json.Marshal(cfg)
	require.NoError(t, err)

	var fromJSON RulesConfig
	require.NoError(t, json.Unmarshal(rawJSON, &fromJSON))

	eng, err := NewEngine(fromJSON)
	require.NoError(t, err)
	assert.Equal(t, 4, eng.RuleCount())

	req := []byte(`{"model":"gpt-5.3","tools":[{"type":"function"}],"tags":["canary","prod"],"metadata":{"env":"dev-us"}}`)
	out, mod, err := eng.ApplyRequest(MatchContext{
		Model:    "gpt-5.3",
		Protocol: "responses",
		Provider: "vertex",
	}, req)
	require.NoError(t, err)
	assert.True(t, mod)
	assert.Equal(t, "medium", gjson.GetBytes(out, "reasoning.effort").String())
	assert.Equal(t, int64(4096), gjson.GetBytes(out, "max_output_tokens").Int())
	assert.Equal(t, false, gjson.GetBytes(out, "parallel_tool_calls").Bool())
	assert.Equal(t, "prod-us", gjson.GetBytes(out, "metadata.env").String())

	resp := []byte(`{"id":"r1","debug":{"ms":12},"internal_trace":"xyz"}`)
	respOut, mod, err := eng.ApplyResponse(MatchContext{Model: "gpt-5.3"}, resp)
	require.NoError(t, err)
	assert.True(t, mod)
	assert.False(t, gjson.GetBytes(respOut, "debug").Exists())
	assert.False(t, gjson.GetBytes(respOut, "internal_trace").Exists())
}

func TestEngineCompileValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		cfg  RulesConfig
	}{
		{
			name: "missing type in flat rules",
			cfg:  RulesConfig{Rules: []Rule{{Name: "bad", Path: "a", Value: 1}}},
		},
		{
			name: "unknown type",
			cfg:  RulesConfig{Rules: []Rule{{Name: "bad", Type: "mutate", Path: "a", Value: 1}}},
		},
		{
			name: "conflicting type in typed section",
			cfg:  RulesConfig{Default: []Rule{{Name: "bad", Type: RuleTypeOverride, Path: "a", Value: 1}}},
		},
		{
			name: "invalid direction",
			cfg:  RulesConfig{Default: []Rule{{Name: "bad", Direction: "both", Path: "a", Value: 1}}},
		},
		{
			name: "invalid regex in replace pattern",
			cfg:  RulesConfig{Replace: []Rule{{Name: "bad", Path: "a", Pattern: "[unclosed", Value: "x"}}},
		},
		{
			name: "pattern on non-replace rule",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "a", Pattern: "foo", Value: "x"}}},
		},
		{
			name: "non-string value with regex pattern",
			cfg:  RulesConfig{Replace: []Rule{{Name: "bad", Path: "a", Pattern: "foo", Value: 123}}},
		},
		{
			name: "invalid regex in when condition",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "a", Value: 1, When: []Condition{{Path: "x", Regex: "(unclosed"}}}}},
		},
		{
			name: "empty condition path",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "a", Value: 1, When: []Condition{{Path: "  "}}}}},
		},
		{
			name: "unbalanced parens in condition path",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "a", Value: 1, When: []Condition{{Path: "items.#(id==1"}}}}},
		},
		{
			name: "empty target path segment",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "a..b", Value: 1}}},
		},
		{
			name: "leading dot target path",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: ".a", Value: 1}}},
		},
		{
			name: "trailing dot target path",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "a.", Value: 1}}},
		},
		{
			name: "unsupported sjson operator in write path",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "items.*.name", Value: 1}}},
		},
		{
			name: "dangling escape in target path",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: `a\`, Value: 1}}},
		},
		{
			name: "control character in target path",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "a\nb", Value: 1}}},
		},
		{
			name: "filter without paths",
			cfg:  RulesConfig{Filter: []Rule{{Name: "bad"}}},
		},
		{
			name: "default without params or path",
			cfg:  RulesConfig{Default: []Rule{{Name: "bad"}}},
		},
		{
			name: "non-finite float value",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "temperature", Value: math.NaN()}}},
		},
		{
			name: "empty header key",
			cfg:  RulesConfig{Override: []Rule{{Name: "bad", Path: "a", Value: 1, Headers: map[string]string{" ": "v"}}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewEngine(tc.cfg)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrInvalidRule)
		})
	}
}

func TestEngineDisabledAndEdgeInputs(t *testing.T) {
	engDisabled, err := NewEngine(RulesConfig{
		Enabled: boolPtr(false),
		Override: []Rule{
			{Name: "x", Path: "a", Value: 1},
		},
	})
	require.NoError(t, err)
	assert.False(t, engDisabled.Enabled())

	body := []byte(`{"a":0}`)
	out, mod, err := engDisabled.ApplyRequest(MatchContext{Model: "m"}, body)
	require.NoError(t, err)
	assert.False(t, mod)
	assert.Equal(t, body, out)

	// Invalid JSON returns ErrInvalidJSON
	eng, err := NewEngine(RulesConfig{
		Override: []Rule{{Name: "x", Path: "a", Value: 1}},
	})
	require.NoError(t, err)
	_, _, err = eng.ApplyRequest(MatchContext{Model: "m"}, []byte(`{not valid json`))
	assert.ErrorIs(t, err, ErrInvalidJSON)

	// Empty body is no-op
	out, mod, err = eng.ApplyRequest(MatchContext{Model: "m"}, []byte("   "))
	require.NoError(t, err)
	assert.False(t, mod)
	assert.Equal(t, []byte("   "), out)

	// Nil engine is safe no-op
	var nilEng *Engine
	out, mod, err = nilEng.ApplyRequest(MatchContext{}, body)
	require.NoError(t, err)
	assert.False(t, mod)
	assert.Equal(t, body, out)
}

func TestEngineConcurrentRaceSafety(t *testing.T) {
	eng, err := NewEngine(RulesConfig{
		Default: []Rule{
			{Name: "d", Models: []string{"*"}, Params: map[string]any{"temperature": 0.5}},
		},
		Override: []Rule{
			{Name: "o", Models: []string{"gpt-*"}, Params: map[string]any{"metadata.routed": "ogem"}},
		},
		Replace: []Rule{
			{Name: "r", Path: "user", Pattern: "secret-[0-9]+", Value: "redacted"},
		},
		Filter: []Rule{
			{Name: "f", Paths: []string{"drop_me"}},
		},
	})
	require.NoError(t, err)

	sharedInput := []byte(`{"model":"gpt-5","user":"u-secret-42","drop_me":true}`)
	expectedInput := append([]byte(nil), sharedInput...)

	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				out, mod, err := eng.ApplyRequest(MatchContext{Model: "gpt-5"}, sharedInput)
				assert.NoError(t, err)
				assert.True(t, mod)
				assert.Equal(t, 0.5, gjson.GetBytes(out, "temperature").Float())
				assert.Equal(t, "ogem", gjson.GetBytes(out, "metadata.routed").String())
				assert.Equal(t, "u-redacted", gjson.GetBytes(out, "user").String())
				assert.False(t, gjson.GetBytes(out, "drop_me").Exists())
			}
		}()
	}
	wg.Wait()
	assert.True(t, bytes.Equal(expectedInput, sharedInput), "shared input slice must never be mutated")
}

func TestMatchGlobEdgeCases(t *testing.T) {
	assert.True(t, matchGlob("*", "anything/with/slashes"))
	assert.True(t, matchGlob("claude-*", "claude-3-7-sonnet"))
	assert.True(t, matchGlob("*/claude-*", "openrouter/anthropic/claude-4"))
	assert.True(t, matchGlob("gpt-?", "gpt-5"))
	assert.False(t, matchGlob("gpt-?", "gpt-50"))
	assert.True(t, matchGlob("a*b*c", "axxxbyyyc"))
	assert.False(t, matchGlob("a*b*c", "axxxbyyy"))
	assert.True(t, matchGlob("", ""))
	assert.False(t, matchGlob("", "nonempty"))
}
