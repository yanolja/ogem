package routing

import (
	"cmp"
	"slices"
	"strings"
	"sync/atomic"
)

type wildcardAliasRule struct {
	patternLower string
	target       string
	prefixLen    int
	literalLen   int
}

type aliasSnapshot struct {
	raw       map[string]string
	exact     map[string]string
	wildcards []wildcardAliasRule
}

// ModelAliasResolver transparently rewrites incoming model names using exact
// case-insensitive rules and deterministic glob ("*") wildcard patterns.
//
// Precedence:
//  1. Exact case-insensitive match.
//  2. Wildcard ("*") match with the longest non-wildcard prefix, breaking ties
//     by total non-wildcard literal length and then lexicographically.
//
// Resolution is strictly single-hop (so cycles such as A->B and B->A, swaps,
// and catch-all "*" defaults never loop or hijack explicit targets) and
// preserves OpenRouter variant suffixes (:nitro, :floor, :free, :thinking,
// :online, :exacto) when the alias target does not specify one.
type ModelAliasResolver struct {
	state atomic.Pointer[aliasSnapshot]
}

// NewModelAliasResolver constructs a thread-safe ModelAliasResolver initialized
// with aliases.
func NewModelAliasResolver(aliases map[string]string) *ModelAliasResolver {
	r := &ModelAliasResolver{}
	r.Update(aliases)
	return r
}

// Update atomically replaces all alias rules. Blank patterns or blank targets
// are ignored. Keys are processed in sorted order for deterministic behavior
// when case-equivalent keys are provided.
func (r *ModelAliasResolver) Update(aliases map[string]string) {
	if r == nil {
		return
	}
	compiled := compileAliasSnapshot(aliases)
	r.state.Store(&compiled)
}

// Snapshot returns a defensive copy of the currently active alias map.
func (r *ModelAliasResolver) Snapshot() map[string]string {
	if r == nil {
		return map[string]string{}
	}
	snap := r.state.Load()
	if snap == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(snap.raw))
	for k, v := range snap.raw {
		out[k] = v
	}
	return out
}

// Len returns the number of active alias rules.
func (r *ModelAliasResolver) Len() int {
	if r == nil {
		return 0
	}
	snap := r.state.Load()
	if snap == nil {
		return 0
	}
	return len(snap.raw)
}

// Resolve rewrites model according to the active alias rules in a single hop,
// returning (resolved, true) if a rule matched or (model, false) otherwise.
func (r *ModelAliasResolver) Resolve(model string) (string, bool) {
	if r == nil {
		return model, false
	}
	snap := r.state.Load()
	if snap == nil || (len(snap.exact) == 0 && len(snap.wildcards) == 0) {
		return model, false
	}
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return model, false
	}

	resolved, ok := resolveOneHop(trimmed, *snap)
	if !ok {
		return model, false
	}
	return resolved, true
}

func resolveOneHop(model string, snap aliasSnapshot) (string, bool) {
	lowerFull := strings.ToLower(model)

	// 1. Exact case-insensitive match on the full model string (including any
	// explicit variant suffix such as "gpt-6.2-sol:free" -> "qwen3.8:27b").
	if target, ok := snap.exact[lowerFull]; ok {
		return target, true
	}

	// 2. If the model carries a canonical OpenRouter variant suffix (:nitro,
	// :floor, :free, :thinking, :online, :exacto), match its BaseModel and preserve the
	// suffix unless the target already specifies a variant or @preset.
	parsed := ParseModelVariant(model)
	if parsed.Variant.Suffix() != "" && parsed.BaseModel != "" {
		if target, ok := matchExactOrWildcard(parsed.BaseModel, snap); ok {
			return preserveVariantSuffix(target, parsed.Variant), true
		}
	}

	// 3. Wildcard match on the full model string (covers non-variant models,
	// Ollama tags like "qwen3.8:27b", Bedrock versions, and "@preset/*").
	if target, ok := matchWildcard(lowerFull, snap.wildcards); ok {
		return target, true
	}

	return "", false
}

func matchExactOrWildcard(baseModel string, snap aliasSnapshot) (string, bool) {
	lowerBase := strings.ToLower(baseModel)
	if target, ok := snap.exact[lowerBase]; ok {
		return target, true
	}
	return matchWildcard(lowerBase, snap.wildcards)
}

func matchWildcard(lowerModel string, rules []wildcardAliasRule) (string, bool) {
	for _, rule := range rules {
		if matchGlobFold(rule.patternLower, lowerModel) {
			return rule.target, true
		}
	}
	return "", false
}

func preserveVariantSuffix(target string, variant VariantKind) string {
	suffix := variant.Suffix()
	if suffix == "" {
		return target
	}
	targetParsed := ParseModelVariant(target)
	if targetParsed.Variant != VariantNone {
		return target
	}
	return target + suffix
}

func compileAliasSnapshot(aliases map[string]string) aliasSnapshot {
	snap := aliasSnapshot{
		raw:   make(map[string]string, len(aliases)),
		exact: make(map[string]string),
	}
	if len(aliases) == 0 {
		return snap
	}

	keys := make([]string, 0, len(aliases))
	for k := range aliases {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	wildcardIndex := make(map[string]int)
	for _, rawKey := range keys {
		pattern := strings.TrimSpace(rawKey)
		target := strings.TrimSpace(aliases[rawKey])
		if pattern == "" || target == "" {
			continue
		}
		snap.raw[pattern] = target
		lowerPattern := collapseStars(strings.ToLower(pattern))
		if !strings.ContainsRune(lowerPattern, '*') {
			snap.exact[lowerPattern] = target
			continue
		}
		rule := wildcardAliasRule{
			patternLower: lowerPattern,
			target:       target,
			prefixLen:    strings.IndexByte(lowerPattern, '*'),
			literalLen:   len(lowerPattern) - strings.Count(lowerPattern, "*"),
		}
		if idx, exists := wildcardIndex[lowerPattern]; exists {
			snap.wildcards[idx] = rule
		} else {
			wildcardIndex[lowerPattern] = len(snap.wildcards)
			snap.wildcards = append(snap.wildcards, rule)
		}
	}

	// Deterministic specificity order:
	// 1. Longest literal prefix before the first '*'
	// 2. Largest total number of non-wildcard characters
	// 3. Lexicographical pattern order
	slices.SortFunc(snap.wildcards, func(a, b wildcardAliasRule) int {
		if c := cmp.Compare(b.prefixLen, a.prefixLen); c != 0 {
			return c
		}
		if c := cmp.Compare(b.literalLen, a.literalLen); c != 0 {
			return c
		}
		return cmp.Compare(a.patternLower, b.patternLower)
	})

	return snap
}

func collapseStars(pattern string) string {
	if !strings.Contains(pattern, "**") {
		return pattern
	}
	var b strings.Builder
	b.Grow(len(pattern))
	prevStar := false
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if ch == '*' {
			if prevStar {
				continue
			}
			prevStar = true
		} else {
			prevStar = false
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// matchGlobFold performs iterative two-pointer '*' glob matching on pre-lowercased
// ASCII/UTF-8 byte strings with guaranteed linear backtracking behavior.
func matchGlobFold(pattern, text string) bool {
	pi, ti := 0, 0
	starIdx := -1
	matchIdx := 0

	for ti < len(text) {
		if pi < len(pattern) && pattern[pi] == text[ti] {
			pi++
			ti++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}

	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}
