package payload

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// MatchContext carries the request/response routing metadata evaluated against
// rule matchers (models, protocols, providers, and headers).
type MatchContext struct {
	Model    string
	Protocol string
	Provider string
	Headers  http.Header
}

// Engine is a compiled, immutable, thread-safe JSON-path payload rule engine.
// A single Engine instance may be called concurrently from any number of
// goroutines without external synchronization.
type Engine struct {
	enabled       bool
	requestRules  []*compiledRule
	responseRules []*compiledRule
	totalRules    int
}

// NewEngine validates and compiles cfg into a thread-safe Engine.
// All regexes, JSON paths, directions, rule types, and values are validated at
// compile time so invalid rules fail closed immediately.
func NewEngine(cfg RulesConfig) (*Engine, error) {
	enabled := true
	if cfg.Enabled != nil {
		enabled = *cfg.Enabled
	}

	buckets := map[RuleType][]*compiledRule{
		RuleTypeDefault:  nil,
		RuleTypeOverride: nil,
		RuleTypeReplace:  nil,
		RuleTypeFilter:   nil,
	}

	addSection := func(rules []Rule, forced RuleType) error {
		for _, r := range rules {
			cr, active, err := compileRule(r, forced)
			if err != nil {
				return err
			}
			if !active {
				continue
			}
			buckets[cr.ruleType] = append(buckets[cr.ruleType], cr)
		}
		return nil
	}

	if err := addSection(cfg.Default, RuleTypeDefault); err != nil {
		return nil, err
	}
	if err := addSection(cfg.Override, RuleTypeOverride); err != nil {
		return nil, err
	}
	if err := addSection(cfg.Replace, RuleTypeReplace); err != nil {
		return nil, err
	}
	if err := addSection(cfg.Filter, RuleTypeFilter); err != nil {
		return nil, err
	}
	if err := addSection(cfg.Rules, ""); err != nil {
		return nil, err
	}

	phaseOrder := []RuleType{
		RuleTypeDefault,
		RuleTypeOverride,
		RuleTypeReplace,
		RuleTypeFilter,
	}

	var reqRules, respRules []*compiledRule
	for _, phase := range phaseOrder {
		for _, cr := range buckets[phase] {
			if cr.direction == DirectionResponse {
				respRules = append(respRules, cr)
			} else {
				reqRules = append(reqRules, cr)
			}
		}
	}

	return &Engine{
		enabled:       enabled,
		requestRules:  reqRules,
		responseRules: respRules,
		totalRules:    len(reqRules) + len(respRules),
	}, nil
}

// Enabled reports whether the engine is active.
func (e *Engine) Enabled() bool {
	return e != nil && e.enabled
}

// RuleCount returns the total number of active compiled rules (request + response).
func (e *Engine) RuleCount() int {
	if e == nil {
		return 0
	}
	return e.totalRules
}

// ApplyRequest evaluates all matching request-direction rules in deterministic
// phase order (default -> override -> replace -> filter) against body.
//
// It never mutates body. Returns (result, modified, err). When no rule modifies
// the payload, modified is false and body is returned unchanged.
func (e *Engine) ApplyRequest(ctx MatchContext, body []byte) ([]byte, bool, error) {
	return e.apply(DirectionRequest, ctx, body)
}

// ApplyResponse evaluates all matching response-direction rules in deterministic
// phase order (default -> override -> replace -> filter) against body.
//
// It never mutates body. Returns (result, modified, err). When no rule modifies
// the payload, modified is false and body is returned unchanged.
func (e *Engine) ApplyResponse(ctx MatchContext, body []byte) ([]byte, bool, error) {
	return e.apply(DirectionResponse, ctx, body)
}

// Apply evaluates matching rules for the specified direction.
func (e *Engine) Apply(direction Direction, ctx MatchContext, body []byte) ([]byte, bool, error) {
	dir, err := normalizeDirection(direction)
	if err != nil {
		return nil, false, err
	}
	return e.apply(dir, ctx, body)
}

func (e *Engine) apply(direction Direction, ctx MatchContext, body []byte) ([]byte, bool, error) {
	if e == nil || !e.enabled {
		return body, false, nil
	}

	rules := e.requestRules
	if direction == DirectionResponse {
		rules = e.responseRules
	}
	if len(rules) == 0 {
		return body, false, nil
	}

	if len(bytes.TrimSpace(body)) == 0 {
		return body, false, nil
	}
	if !gjson.ValidBytes(body) {
		return nil, false, ErrInvalidJSON
	}

	lowerModel := strings.ToLower(strings.TrimSpace(ctx.Model))
	lowerProtocol := strings.ToLower(strings.TrimSpace(ctx.Protocol))
	lowerProvider := strings.ToLower(strings.TrimSpace(ctx.Provider))

	cur := body
	cloned := false
	modified := false

	ensureClone := func() {
		if !cloned {
			cp := make([]byte, len(cur))
			copy(cp, cur)
			cur = cp
			cloned = true
		}
	}

	for _, r := range rules {
		if !ruleMatchesMeta(r, lowerModel, lowerProtocol, lowerProvider, ctx.Headers) {
			continue
		}
		if !ruleMatchesWhen(r, cur) {
			continue
		}

		switch r.ruleType {
		case RuleTypeDefault:
			for _, p := range r.params {
				res := gjson.GetBytes(cur, p.path)
				if res.Exists() && res.Type != gjson.Null {
					continue
				}
				ensureClone()
				updated, err := sjson.SetRawBytes(cur, p.path, []byte(p.rawJSON))
				if err != nil {
					return nil, false, fmt.Errorf("apply default rule %q path %q: %w", r.name, p.path, err)
				}
				cur = updated
				modified = true
			}

		case RuleTypeOverride:
			for _, p := range r.params {
				ensureClone()
				updated, err := sjson.SetRawBytes(cur, p.path, []byte(p.rawJSON))
				if err != nil {
					return nil, false, fmt.Errorf("apply override rule %q path %q: %w", r.name, p.path, err)
				}
				cur = updated
				modified = true
			}

		case RuleTypeReplace:
			for _, p := range r.params {
				res := gjson.GetBytes(cur, p.path)
				if !res.Exists() {
					continue
				}
				if r.pattern != nil {
					if res.Type != gjson.String {
						continue
					}
					orig := res.String()
					replaced := r.pattern.ReplaceAllString(orig, p.strVal)
					if replaced == orig {
						continue
					}
					ensureClone()
					updated, err := sjson.SetBytes(cur, p.path, replaced)
					if err != nil {
						return nil, false, fmt.Errorf("apply regex replace rule %q path %q: %w", r.name, p.path, err)
					}
					cur = updated
					modified = true
				} else {
					ensureClone()
					updated, err := sjson.SetRawBytes(cur, p.path, []byte(p.rawJSON))
					if err != nil {
						return nil, false, fmt.Errorf("apply replace rule %q path %q: %w", r.name, p.path, err)
					}
					cur = updated
					modified = true
				}
			}

		case RuleTypeFilter:
			for _, path := range r.paths {
				if !gjson.GetBytes(cur, path).Exists() {
					continue
				}
				ensureClone()
				updated, err := sjson.DeleteBytes(cur, path)
				if err != nil {
					return nil, false, fmt.Errorf("apply filter rule %q path %q: %w", r.name, path, err)
				}
				cur = updated
				modified = true
			}
		}
	}

	if !modified {
		return body, false, nil
	}
	return cur, true, nil
}

func ruleMatchesMeta(r *compiledRule, lowerModel, lowerProtocol, lowerProvider string, headers http.Header) bool {
	if len(r.models) > 0 && !matchAnyGlob(r.models, lowerModel) {
		return false
	}
	if len(r.protocols) > 0 && !matchAnyGlob(r.protocols, lowerProtocol) {
		return false
	}
	if len(r.providers) > 0 && !matchAnyGlob(r.providers, lowerProvider) {
		return false
	}
	if len(r.headers) > 0 {
		if len(headers) == 0 {
			return false
		}
		for _, hp := range r.headers {
			if !matchHeaderPredicate(headers, hp.lowerName, hp.pattern) {
				return false
			}
		}
	}
	return true
}

func matchHeaderPredicate(headers http.Header, lowerKey, pattern string) bool {
	// Fast path using canonical key first, then case-insensitive fallback for
	// callers constructing non-canonical http.Header literals directly.
	if vals, ok := headers[http.CanonicalHeaderKey(lowerKey)]; ok {
		for _, v := range vals {
			if matchGlob(pattern, v) {
				return true
			}
		}
	}
	for k, vals := range headers {
		if strings.ToLower(k) != lowerKey {
			continue
		}
		for _, v := range vals {
			if matchGlob(pattern, v) {
				return true
			}
		}
	}
	return false
}

func ruleMatchesWhen(r *compiledRule, payload []byte) bool {
	for _, cond := range r.when {
		if !evalCondition(cond, payload) {
			return false
		}
	}
	return true
}

func evalCondition(cond compiledCondition, payload []byte) bool {
	res := gjson.GetBytes(payload, cond.path)

	if cond.implicitExst {
		return res.Exists()
	}
	if cond.exists != nil {
		if *cond.exists != res.Exists() {
			return false
		}
	}
	if cond.hasEquals {
		if !res.Exists() || !gjsonEquals(res, cond.equalsVal, cond.equalsRaw) {
			return false
		}
	}
	if cond.contains != "" {
		if !res.Exists() || !gjsonContains(res, cond.contains) {
			return false
		}
	}
	if cond.regex != nil {
		if !res.Exists() {
			return false
		}
		target := res.Raw
		if res.Type == gjson.String {
			target = res.String()
		}
		if !cond.regex.MatchString(target) {
			return false
		}
	}
	return true
}

func gjsonEquals(res gjson.Result, expected any, expectedRaw string) bool {
	switch ev := expected.(type) {
	case nil:
		return res.Type == gjson.Null
	case string:
		return res.Type == gjson.String && res.String() == ev
	case bool:
		return (res.Type == gjson.True || res.Type == gjson.False) && res.Bool() == ev
	case int:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case int8:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case int16:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case int32:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case int64:
		if res.Type != gjson.Number {
			return false
		}
		if !strings.ContainsAny(res.Raw, ".eE") {
			return res.Int() == ev
		}
		return res.Float() == float64(ev)
	case uint:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case uint8:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case uint16:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case uint32:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case uint64:
		if res.Type != gjson.Number {
			return false
		}
		if !strings.ContainsAny(res.Raw, ".eE") {
			return res.Uint() == ev
		}
		return res.Float() == float64(ev)
	case float32:
		return res.Type == gjson.Number && res.Float() == float64(ev)
	case float64:
		return res.Type == gjson.Number && res.Float() == ev
	case json.Number:
		if res.Type != gjson.Number {
			return false
		}
		f, err := ev.Float64()
		return err == nil && res.Float() == f
	default:
		var actualObj, expectedObj any
		if err := json.Unmarshal([]byte(res.Raw), &actualObj); err != nil {
			return false
		}
		if err := json.Unmarshal([]byte(expectedRaw), &expectedObj); err != nil {
			return false
		}
		return reflect.DeepEqual(actualObj, expectedObj)
	}
}

func gjsonContains(res gjson.Result, substr string) bool {
	switch {
	case res.Type == gjson.String:
		return strings.Contains(res.String(), substr)
	case res.IsArray():
		found := false
		res.ForEach(func(_, value gjson.Result) bool {
			if value.Type == gjson.String && value.String() == substr {
				found = true
				return false
			}
			if value.Raw == substr {
				found = true
				return false
			}
			return true
		})
		return found
	default:
		return strings.Contains(res.Raw, substr)
	}
}

func matchAnyGlob(patterns []string, value string) bool {
	for _, p := range patterns {
		if matchGlob(p, value) {
			return true
		}
	}
	return false
}

// matchGlob matches pattern against s using '*' (0 or more of any character,
// including '/') and '?' (any single rune). It runs in O(len(p) + len(s)) time
// with no exponential backtracking.
func matchGlob(pattern, s string) bool {
	if pattern == "*" {
		return true
	}
	pr := []rune(pattern)
	sr := []rune(s)

	pi, si := 0, 0
	starIdx := -1
	matchIdx := 0

	for si < len(sr) {
		switch {
		case pi < len(pr) && (pr[pi] == '?' || pr[pi] == sr[si]):
			pi++
			si++
		case pi < len(pr) && pr[pi] == '*':
			starIdx = pi
			matchIdx = si
			pi++
		case starIdx != -1:
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		default:
			return false
		}
	}
	for pi < len(pr) && pr[pi] == '*' {
		pi++
	}
	return pi == len(pr)
}
