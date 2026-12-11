// Package payload implements a declarative, CLIProxyAPI-compatible JSON-path
// payload transformation engine for request and response JSON bodies.
package payload

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// RuleType identifies the transformation phase and operation of a Rule.
type RuleType string

const (
	// RuleTypeDefault sets a JSON path only if it does not exist or is null.
	RuleTypeDefault RuleType = "default"
	// RuleTypeOverride unconditionally sets a JSON path to the configured value.
	RuleTypeOverride RuleType = "override"
	// RuleTypeReplace replaces a value (or applies regex replacement when Pattern
	// is set) only if the JSON path already exists.
	RuleTypeReplace RuleType = "replace"
	// RuleTypeFilter deletes one or more JSON paths from the payload.
	RuleTypeFilter RuleType = "filter"
)

// Direction identifies whether a rule applies to inbound/outbound requests or
// responses.
type Direction string

const (
	// DirectionRequest applies the rule to request payloads (default).
	DirectionRequest Direction = "request"
	// DirectionResponse applies the rule to response payloads.
	DirectionResponse Direction = "response"
)

var (
	// ErrInvalidRule indicates a rule configuration failed compile-time validation.
	ErrInvalidRule = errors.New("invalid payload rule")
	// ErrInvalidJSON indicates an input payload is not valid JSON.
	ErrInvalidJSON = errors.New("invalid JSON payload")
)

// Condition defines a JSON-path predicate evaluated against a payload using gjson.
// All specified predicates on a Condition must evaluate to true.
// If only Path is set (no Exists/Equals/Contains/Regex), the condition checks
// that Path exists.
type Condition struct {
	Path     string `yaml:"path" json:"path"`
	Exists   *bool  `yaml:"exists,omitempty" json:"exists,omitempty"`
	Equals   any    `yaml:"equals,omitempty" json:"equals,omitempty"`
	Contains string `yaml:"contains,omitempty" json:"contains,omitempty"`
	Regex    string `yaml:"regex,omitempty" json:"regex,omitempty"`
}

// Rule defines a single declarative payload transformation rule with matchers
// and target path operations.
type Rule struct {
	Name      string            `yaml:"name,omitempty" json:"name,omitempty"`
	Type      RuleType          `yaml:"type,omitempty" json:"type,omitempty"`
	Enabled   *bool             `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Models    []string          `yaml:"models,omitempty" json:"models,omitempty"`
	Protocols []string          `yaml:"protocols,omitempty" json:"protocols,omitempty"`
	Providers []string          `yaml:"providers,omitempty" json:"providers,omitempty"`
	Direction Direction         `yaml:"direction,omitempty" json:"direction,omitempty"`
	Headers   map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	When      []Condition       `yaml:"when,omitempty" json:"when,omitempty"`

	// Params maps JSON paths to values (CLIProxyAPI style). Used by default,
	// override, and replace rules (and optionally filter keys).
	Params map[string]any `yaml:"params,omitempty" json:"params,omitempty"`

	// Single-target shorthand fields.
	Path    string   `yaml:"path,omitempty" json:"path,omitempty"`
	Paths   []string `yaml:"paths,omitempty" json:"paths,omitempty"`
	Value   any      `yaml:"value,omitempty" json:"value,omitempty"`
	Pattern string   `yaml:"pattern,omitempty" json:"pattern,omitempty"`
}

// RulesConfig configures a declarative payload transformation Engine.
// Rules may be specified in typed sections (Default, Override, Replace, Filter)
// and/or in Rules (each with an explicit Rule.Type).
//
// Rules always execute in deterministic phase order:
//  1. default
//  2. override
//  3. replace
//  4. filter
type RulesConfig struct {
	Enabled  *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Default  []Rule `yaml:"default,omitempty" json:"default,omitempty"`
	Override []Rule `yaml:"override,omitempty" json:"override,omitempty"`
	Replace  []Rule `yaml:"replace,omitempty" json:"replace,omitempty"`
	Filter   []Rule `yaml:"filter,omitempty" json:"filter,omitempty"`
	Rules    []Rule `yaml:"rules,omitempty" json:"rules,omitempty"`
}

type compiledCondition struct {
	path         string
	exists       *bool
	hasEquals    bool
	equalsVal    any
	equalsRaw    string
	contains     string
	regex        *regexp.Regexp
	implicitExst bool
}

type compiledHeaderPred struct {
	lowerName string
	pattern   string
}

type compiledParam struct {
	path    string
	value   any
	strVal  string
	rawJSON string
}

type compiledRule struct {
	name      string
	ruleType  RuleType
	direction Direction
	models    []string
	protocols []string
	providers []string
	headers   []compiledHeaderPred
	when      []compiledCondition
	params    []compiledParam
	paths     []string
	pattern   *regexp.Regexp
}

func normalizeRuleType(rt RuleType) (RuleType, error) {
	switch RuleType(strings.ToLower(strings.TrimSpace(string(rt)))) {
	case RuleTypeDefault:
		return RuleTypeDefault, nil
	case RuleTypeOverride:
		return RuleTypeOverride, nil
	case RuleTypeReplace:
		return RuleTypeReplace, nil
	case RuleTypeFilter:
		return RuleTypeFilter, nil
	default:
		return "", fmt.Errorf("%w: unsupported rule type %q", ErrInvalidRule, rt)
	}
}

func normalizeDirection(dir Direction) (Direction, error) {
	trimmed := strings.ToLower(strings.TrimSpace(string(dir)))
	switch trimmed {
	case "", string(DirectionRequest):
		return DirectionRequest, nil
	case string(DirectionResponse):
		return DirectionResponse, nil
	default:
		return "", fmt.Errorf("%w: unsupported direction %q", ErrInvalidRule, dir)
	}
}

// validateReadPath validates a gjson read path used in Condition.Path.
func validateReadPath(p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("%w: condition path must not be empty", ErrInvalidRule)
	}
	var (
		escaped   bool
		parenOpen int
		brackOpen int
	)
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("%w: path %q contains control character", ErrInvalidRule, p)
		}
		if escaped {
			escaped = false
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '(':
			parenOpen++
		case ')':
			parenOpen--
			if parenOpen < 0 {
				return fmt.Errorf("%w: path %q has unbalanced parentheses", ErrInvalidRule, p)
			}
		case '[':
			brackOpen++
		case ']':
			brackOpen--
			if brackOpen < 0 {
				return fmt.Errorf("%w: path %q has unbalanced brackets", ErrInvalidRule, p)
			}
		}
	}
	if escaped {
		return fmt.Errorf("%w: path %q ends with dangling escape", ErrInvalidRule, p)
	}
	if parenOpen != 0 {
		return fmt.Errorf("%w: path %q has unbalanced parentheses", ErrInvalidRule, p)
	}
	if brackOpen != 0 {
		return fmt.Errorf("%w: path %q has unbalanced brackets", ErrInvalidRule, p)
	}
	return nil
}

// validateWritePath validates an sjson mutation/deletion JSON path.
func validateWritePath(p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("%w: target JSON path must not be empty", ErrInvalidRule)
	}
	var (
		escaped    bool
		segLen     int
		segmentIdx int
	)
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("%w: target path %q contains control character", ErrInvalidRule, p)
		}
		if escaped {
			escaped = false
			segLen++
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '.':
			if segLen == 0 {
				return fmt.Errorf("%w: target path %q has empty segment at index %d", ErrInvalidRule, p, segmentIdx)
			}
			segLen = 0
			segmentIdx++
		case '|', '@', '#', '*', '?':
			return fmt.Errorf("%w: target path %q contains unsupported sjson query operator %q", ErrInvalidRule, p, c)
		default:
			segLen++
		}
	}
	if escaped {
		return fmt.Errorf("%w: target path %q ends with dangling escape", ErrInvalidRule, p)
	}
	if segLen == 0 {
		return fmt.Errorf("%w: target path %q has trailing dot", ErrInvalidRule, p)
	}
	return nil
}

// normalizeValue recursively converts map[any]any into map[string]any and
// validates that the value is JSON-serializable.
func normalizeValue(v any) (any, string, error) {
	norm, err := convertYAMLTypes(v)
	if err != nil {
		return nil, "", err
	}
	raw, err := json.Marshal(norm)
	if err != nil {
		return nil, "", fmt.Errorf("%w: value is not JSON-serializable: %w", ErrInvalidRule, err)
	}
	return norm, string(raw), nil
}

func convertYAMLTypes(v any) (any, error) {
	switch val := v.(type) {
	case nil, bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, json.Number:
		return val, nil
	case float32:
		if math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
			return nil, fmt.Errorf("%w: non-finite float value", ErrInvalidRule)
		}
		return val, nil
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil, fmt.Errorf("%w: non-finite float value", ErrInvalidRule)
		}
		return val, nil
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			c, err := convertYAMLTypes(item)
			if err != nil {
				return nil, err
			}
			out[k] = c
		}
		return out, nil
	case map[any]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			ks := fmt.Sprint(k)
			c, err := convertYAMLTypes(item)
			if err != nil {
				return nil, err
			}
			out[ks] = c
		}
		return out, nil
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			c, err := convertYAMLTypes(item)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	default:
		// Support arbitrary typed slices/structs by round-tripping validation via json.Marshal.
		return val, nil
	}
}

func compileCondition(cond Condition) (compiledCondition, error) {
	if err := validateReadPath(cond.Path); err != nil {
		return compiledCondition{}, err
	}
	cc := compiledCondition{
		path:     cond.Path,
		contains: cond.Contains,
	}
	if cond.Exists != nil {
		b := *cond.Exists
		cc.exists = &b
	}
	if cond.Equals != nil {
		norm, raw, err := normalizeValue(cond.Equals)
		if err != nil {
			return compiledCondition{}, fmt.Errorf("condition %q equals: %w", cond.Path, err)
		}
		cc.hasEquals = true
		cc.equalsVal = norm
		cc.equalsRaw = raw
	}
	if cond.Regex != "" {
		re, err := regexp.Compile(cond.Regex)
		if err != nil {
			return compiledCondition{}, fmt.Errorf("%w: condition %q invalid regex %q: %w", ErrInvalidRule, cond.Path, cond.Regex, err)
		}
		cc.regex = re
	}
	if cc.exists == nil && !cc.hasEquals && cc.contains == "" && cc.regex == nil {
		cc.implicitExst = true
	}
	return cc, nil
}

func compileRule(r Rule, forcedType RuleType) (*compiledRule, bool, error) {
	if r.Enabled != nil && !*r.Enabled {
		return nil, false, nil
	}

	rt := forcedType
	if rt == "" {
		if r.Type == "" {
			return nil, false, fmt.Errorf("%w: rule %q is missing type", ErrInvalidRule, r.Name)
		}
		var err error
		rt, err = normalizeRuleType(r.Type)
		if err != nil {
			return nil, false, err
		}
	} else if r.Type != "" {
		norm, err := normalizeRuleType(r.Type)
		if err != nil {
			return nil, false, err
		}
		if norm != rt {
			return nil, false, fmt.Errorf("%w: rule %q declared in %s section has conflicting type %q", ErrInvalidRule, r.Name, rt, r.Type)
		}
	}

	dir, err := normalizeDirection(r.Direction)
	if err != nil {
		return nil, false, err
	}

	cr := &compiledRule{
		name:      r.Name,
		ruleType:  rt,
		direction: dir,
		models:    normalizePatterns(r.Models, true),
		protocols: normalizePatterns(r.Protocols, true),
		providers: normalizePatterns(r.Providers, true),
	}

	if len(r.Headers) > 0 {
		keys := make([]string, 0, len(r.Headers))
		for k := range r.Headers {
			trimmed := strings.TrimSpace(k)
			if trimmed == "" {
				return nil, false, fmt.Errorf("%w: rule %q has empty header matcher key", ErrInvalidRule, r.Name)
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		cr.headers = make([]compiledHeaderPred, 0, len(keys))
		for _, k := range keys {
			cr.headers = append(cr.headers, compiledHeaderPred{
				lowerName: strings.ToLower(strings.TrimSpace(k)),
				pattern:   r.Headers[k],
			})
		}
	}

	if len(r.When) > 0 {
		cr.when = make([]compiledCondition, 0, len(r.When))
		for _, c := range r.When {
			cc, err := compileCondition(c)
			if err != nil {
				return nil, false, err
			}
			cr.when = append(cr.when, cc)
		}
	}

	if r.Pattern != "" {
		if rt != RuleTypeReplace {
			return nil, false, fmt.Errorf("%w: rule %q pattern is only valid for replace rules", ErrInvalidRule, r.Name)
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return nil, false, fmt.Errorf("%w: rule %q invalid regex pattern %q: %w", ErrInvalidRule, r.Name, r.Pattern, err)
		}
		cr.pattern = re
	}

	switch rt {
	case RuleTypeFilter:
		seen := make(map[string]struct{})
		addFilterPath := func(p string) error {
			if err := validateWritePath(p); err != nil {
				return err
			}
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				cr.paths = append(cr.paths, p)
			}
			return nil
		}
		for _, p := range r.Paths {
			if err := addFilterPath(p); err != nil {
				return nil, false, err
			}
		}
		if r.Path != "" {
			if err := addFilterPath(r.Path); err != nil {
				return nil, false, err
			}
		}
		if len(r.Params) > 0 {
			keys := make([]string, 0, len(r.Params))
			for k := range r.Params {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if err := addFilterPath(k); err != nil {
					return nil, false, err
				}
			}
		}
		if len(cr.paths) == 0 {
			return nil, false, fmt.Errorf("%w: filter rule %q requires at least one path", ErrInvalidRule, r.Name)
		}

	case RuleTypeDefault, RuleTypeOverride, RuleTypeReplace:
		merged := make(map[string]any, len(r.Params)+1)
		for k, v := range r.Params {
			merged[k] = v
		}
		if r.Path != "" {
			merged[r.Path] = r.Value
		}
		if len(merged) == 0 {
			return nil, false, fmt.Errorf("%w: %s rule %q requires params or path", ErrInvalidRule, rt, r.Name)
		}
		keys := make([]string, 0, len(merged))
		for k := range merged {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		cr.params = make([]compiledParam, 0, len(keys))
		for _, k := range keys {
			if err := validateWritePath(k); err != nil {
				return nil, false, err
			}
			rawVal := merged[k]
			normVal, rawJSON, err := normalizeValue(rawVal)
			if err != nil {
				return nil, false, fmt.Errorf("rule %q path %q: %w", r.Name, k, err)
			}
			cp := compiledParam{
				path:    k,
				value:   normVal,
				rawJSON: rawJSON,
			}
			if cr.pattern != nil {
				switch sv := normVal.(type) {
				case nil:
					cp.strVal = ""
				case string:
					cp.strVal = sv
				default:
					return nil, false, fmt.Errorf("%w: replace rule %q with regex pattern requires string replacement value for path %q", ErrInvalidRule, r.Name, k)
				}
			}
			cr.params = append(cr.params, cp)
		}
	}

	return cr, true, nil
}

func normalizePatterns(patterns []string, lower bool) []string {
	if len(patterns) == 0 {
		return nil
	}
	out := make([]string, 0, len(patterns))
	for _, p := range patterns {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if lower {
			trimmed = strings.ToLower(trimmed)
		}
		out = append(out, trimmed)
	}
	return out
}
