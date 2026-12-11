// Package diagnostics provides a deferred, error-only wire-body request spool
// with automatic secret redaction, atomic 0600 disk persistence, bounded LRU
// disk quotas, and TTL retention.
package diagnostics

import (
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

// RedactedValue replaces sensitive header values and inline credentials prior
// to persisting wire captures to disk.
const RedactedValue = "[REDACTED]"

const truncatedSuffix = "...[truncated]"

var sensitiveHeaderNames = map[string]struct{}{
	"authorization":       {},
	"x-api-key":           {},
	"api-key":             {},
	"cookie":              {},
	"set-cookie":          {},
	"proxy-authorization": {},
	"x-goog-api-key":      {},
	"x-auth-token":        {},
	"x-ogem-api-key":      {},
	"x-master-key":        {},
	"x-session-token":     {},
}

var sensitiveHeaderSubstrings = []string{
	"authorization",
	"api-key",
	"apikey",
	"cookie",
	"secret",
	"password",
	"token",
	"credential",
	"private-key",
}

type secretReplacement struct {
	re   *regexp.Regexp
	repl string
}

var inlineSecretPatterns = []secretReplacement{
	// HTTP Authorization schemes inline (headers, logs, JSON strings, curl snippets)
	{
		re:   regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._\-~+/]+=*`),
		repl: `${1}` + RedactedValue,
	},
	{
		re:   regexp.MustCompile(`(?i)\b(Basic\s+)[A-Za-z0-9+/=]{8,}`),
		repl: `${1}` + RedactedValue,
	},
	// Provider API key formats (OpenAI, Anthropic, OpenRouter, Google/Gemini, Groq, xAI, AWS, GitHub)
	{
		re:   regexp.MustCompile(`\bsk-(?:ant|proj|or-v1|live|test|svcacct)-[A-Za-z0-9_\-]{10,}`),
		repl: RedactedValue,
	},
	{
		re:   regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{16,}`),
		repl: RedactedValue,
	},
	{
		re:   regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{20,}`),
		repl: RedactedValue,
	},
	{
		re:   regexp.MustCompile(`\bgsk_[A-Za-z0-9]{16,}`),
		repl: RedactedValue,
	},
	{
		re:   regexp.MustCompile(`\bxai-[A-Za-z0-9_\-]{16,}`),
		repl: RedactedValue,
	},
	{
		re:   regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		repl: RedactedValue,
	},
	{
		re:   regexp.MustCompile(`\b(?:ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`),
		repl: RedactedValue,
	},
	// JWTs (header.payload.signature)
	{
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{10,}\.eyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}`),
		repl: RedactedValue,
	},
	// Sensitive URL query parameters (?key=..., &api_key=..., &access_token=...)
	{
		re:   regexp.MustCompile(`(?i)([?&](?:api_?key|key|token|access_token|refresh_token|secret|client_secret|password)=)[^&\s"'<>]+`),
		repl: `${1}` + RedactedValue,
	},
	// JSON credential fields ("api_key": "...", "access_token": "...", etc.)
	{
		re:   regexp.MustCompile(`(?i)("(?:api_?key|x_api_key|access_token|refresh_token|id_token|client_secret|secret_key|password|authorization)"\s*:\s*")([^"]+)(")`),
		repl: `${1}` + RedactedValue + `${3}`,
	},
}

// IsSensitiveHeader reports whether name is a sensitive authentication or
// session header whose value must always be redacted before persisting.
func IsSensitiveHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	if _, ok := sensitiveHeaderNames[lower]; ok {
		return true
	}
	for _, sub := range sensitiveHeaderSubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

// RedactHeaders returns a deep-cloned, sanitized copy of headers with all
// sensitive header values replaced by RedactedValue and all remaining header
// values scrubbed for inline Bearer tokens and API keys.
func RedactHeaders(headers http.Header) http.Header {
	if len(headers) == 0 {
		return nil
	}
	out := make(http.Header, len(headers))
	for k, vals := range headers {
		canonical := http.CanonicalHeaderKey(k)
		if IsSensitiveHeader(k) {
			redacted := make([]string, len(vals))
			for i := range redacted {
				redacted[i] = RedactedValue
			}
			if len(redacted) == 0 {
				redacted = []string{RedactedValue}
			}
			out[canonical] = redacted
			continue
		}
		sanitized := make([]string, len(vals))
		for i, v := range vals {
			sanitized[i] = ScrubSecrets(v)
		}
		out[canonical] = sanitized
	}
	return out
}

// ScrubSecrets redacts inline Bearer tokens, provider API keys, JWTs, sensitive
// query parameters, and sensitive JSON fields from text.
func ScrubSecrets(text string) string {
	if text == "" {
		return ""
	}
	out := text
	for _, p := range inlineSecretPatterns {
		out = p.re.ReplaceAllString(out, p.repl)
	}
	return out
}

// sanitizeAndTruncateBody scrubs secrets and bounds body size to maxBytes on a
// clean UTF-8 boundary, returning the sanitized string and whether truncation
// occurred.
func sanitizeAndTruncateBody(body string, maxBytes int) (string, bool) {
	if body == "" {
		return "", false
	}
	// Pre-cap excessively huge inputs before running regexes (leaving headroom so
	// secrets straddling maxBytes are still matched and redacted cleanly).
	const regexHeadroom = 4096
	truncated := false
	work := body
	if maxBytes > 0 && len(work) > maxBytes+regexHeadroom {
		work = truncateUTF8(work, maxBytes+regexHeadroom)
		truncated = true
	}

	scrubbed := ScrubSecrets(work)
	if maxBytes > 0 && len(scrubbed) > maxBytes {
		budget := maxBytes - len(truncatedSuffix)
		if budget < 0 {
			budget = 0
		}
		scrubbed = truncateUTF8(scrubbed, budget) + truncatedSuffix
		return scrubbed, true
	}
	if truncated {
		if maxBytes > 0 && len(scrubbed)+len(truncatedSuffix) > maxBytes {
			budget := maxBytes - len(truncatedSuffix)
			if budget < 0 {
				budget = 0
			}
			scrubbed = truncateUTF8(scrubbed, budget)
		}
		scrubbed += truncatedSuffix
	}
	return scrubbed, truncated
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
