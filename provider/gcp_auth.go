package provider

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// CloudPlatformOAuthScope is the standard GCP OAuth2 scope for Vertex AI and GCS APIs.
const CloudPlatformOAuthScope = "https://www.googleapis.com/auth/cloud-platform"

// NormalizeVertexRegion trims whitespace and lowercases multi-regional and global
// Vertex AI location identifiers ("global", "us", "eu") so URL construction never
// produces invalid hosts such as "GLOBAL-aiplatform.googleapis.com".
func NormalizeVertexRegion(region string) string {
	trimmed := strings.TrimSpace(region)
	lower := strings.ToLower(trimmed)
	switch lower {
	case "global", "us", "eu":
		return lower
	default:
		return trimmed
	}
}

// VertexAIBaseURL returns the canonical Vertex AI HTTPS origin (without trailing slash
// or API version path) for region:
//   - "global" -> "https://aiplatform.googleapis.com"
//   - "us"     -> "https://aiplatform.us.rep.googleapis.com"
//   - "eu"     -> "https://aiplatform.eu.rep.googleapis.com"
//   - regional -> "https://<region>-aiplatform.googleapis.com"
func VertexAIBaseURL(region string) string {
	loc := NormalizeVertexRegion(region)
	switch loc {
	case "global":
		return "https://aiplatform.googleapis.com"
	case "us":
		return "https://aiplatform.us.rep.googleapis.com"
	case "eu":
		return "https://aiplatform.eu.rep.googleapis.com"
	default:
		return fmt.Sprintf("https://%s-aiplatform.googleapis.com", loc)
	}
}

var (
	sharedGCPAuthMu       sync.RWMutex
	sharedGCPCredsByKey   map[string]*google.Credentials
	sharedGCPTransByKey   map[string]*oauth2.Transport
	sharedGCPTransByCreds map[*google.Credentials]*oauth2.Transport

	// findDefaultGoogleCreds is replaced in unit tests to verify caching without real ADC.
	findDefaultGoogleCreds = google.FindDefaultCredentials
)

func normalizeGoogleScopes(scopes []string) (string, []string) {
	if len(scopes) == 0 {
		return CloudPlatformOAuthScope, []string{CloudPlatformOAuthScope}
	}
	if len(scopes) == 1 {
		s := strings.TrimSpace(scopes[0])
		if s == "" {
			return CloudPlatformOAuthScope, []string{CloudPlatformOAuthScope}
		}
		return s, []string{s}
	}
	cleaned := make([]string, 0, len(scopes))
	for _, s := range scopes {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return CloudPlatformOAuthScope, []string{CloudPlatformOAuthScope}
	}
	sort.Strings(cleaned)
	dedup := cleaned[:0]
	for _, s := range cleaned {
		if len(dedup) == 0 || dedup[len(dedup)-1] != s {
			dedup = append(dedup, s)
		}
	}
	return strings.Join(dedup, "\x00"), dedup
}

// SharedGoogleCredentials returns process-wide cached GCP Application Default Credentials
// keyed by normalized OAuth2 scopes. Concurrent callers coalesce onto a single credential
// discovery and share the resulting thread-safe TokenSource across all Vertex AI regions.
func SharedGoogleCredentials(ctx context.Context, scopes ...string) (*google.Credentials, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	key, normScopes := normalizeGoogleScopes(scopes)

	sharedGCPAuthMu.RLock()
	if creds := sharedGCPCredsByKey[key]; creds != nil {
		sharedGCPAuthMu.RUnlock()
		return creds, nil
	}
	sharedGCPAuthMu.RUnlock()

	sharedGCPAuthMu.Lock()
	defer sharedGCPAuthMu.Unlock()

	if creds := sharedGCPCredsByKey[key]; creds != nil {
		return creds, nil
	}

	// Bind a non-canceling background context carrying our tuned HTTP client so
	// future background OAuth2 token refreshes never inherit a short-lived request ctx.
	authCtx := context.WithValue(context.Background(), oauth2.HTTPClient, NewHTTPClient())
	creds, err := findDefaultGoogleCreds(authCtx, normScopes...)
	if err != nil {
		return nil, fmt.Errorf("failed to find default credentials: %w", err)
	}
	if creds == nil || creds.TokenSource == nil {
		return nil, fmt.Errorf("failed to find default credentials: empty token source")
	}

	if sharedGCPCredsByKey == nil {
		sharedGCPCredsByKey = make(map[string]*google.Credentials)
	}
	if sharedGCPTransByKey == nil {
		sharedGCPTransByKey = make(map[string]*oauth2.Transport)
	}
	if sharedGCPTransByCreds == nil {
		sharedGCPTransByCreds = make(map[*google.Credentials]*oauth2.Transport)
	}

	sharedGCPCredsByKey[key] = creds
	tr := &oauth2.Transport{
		Base:   SharedDefaultTransport(),
		Source: creds.TokenSource,
	}
	sharedGCPTransByKey[key] = tr
	sharedGCPTransByCreds[creds] = tr
	return creds, nil
}

// SharedGoogleTokenSource returns the process-wide cached oauth2.TokenSource for scopes.
func SharedGoogleTokenSource(ctx context.Context, scopes ...string) (oauth2.TokenSource, error) {
	creds, err := SharedGoogleCredentials(ctx, scopes...)
	if err != nil {
		return nil, err
	}
	return creds.TokenSource, nil
}

// SharedGoogleOAuthTransport returns a process-wide cached *oauth2.Transport backed by
// SharedDefaultTransport() and the cached ADC TokenSource for scopes.
func SharedGoogleOAuthTransport(ctx context.Context, scopes ...string) (*oauth2.Transport, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	key, _ := normalizeGoogleScopes(scopes)

	sharedGCPAuthMu.RLock()
	if tr := sharedGCPTransByKey[key]; tr != nil {
		sharedGCPAuthMu.RUnlock()
		return tr, nil
	}
	sharedGCPAuthMu.RUnlock()

	if _, err := SharedGoogleCredentials(ctx, scopes...); err != nil {
		return nil, err
	}

	sharedGCPAuthMu.RLock()
	tr := sharedGCPTransByKey[key]
	sharedGCPAuthMu.RUnlock()
	return tr, nil
}

// NewGoogleAuthorizedHTTPClient returns a hardened *http.Client sharing the process-wide
// cached OAuth2 transport and SharedDefaultTransport() for scopes.
func NewGoogleAuthorizedHTTPClient(ctx context.Context, scopes ...string) (*http.Client, error) {
	tr, err := SharedGoogleOAuthTransport(ctx, scopes...)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: RejectCrossOriginRedirects,
	}, nil
}

// WrapHTTPClientWithGoogleCredentials returns an *http.Client that attaches OAuth2
// credentials from creds without mutating client. When client uses SharedDefaultTransport()
// and creds came from SharedGoogleCredentials, the cached *oauth2.Transport is reused so
// multiple Vertex AI regions do not allocate duplicate OAuth transports.
func WrapHTTPClientWithGoogleCredentials(client *http.Client, creds *google.Credentials) *http.Client {
	if client == nil {
		client = NewHTTPClient()
	}
	if creds == nil || creds.TokenSource == nil {
		return client
	}

	base := client.Transport
	if base == nil {
		base = SharedDefaultTransport()
	}
	if existing, ok := base.(*oauth2.Transport); ok && existing != nil && tokenSourcesEqual(existing.Source, creds.TokenSource) {
		return client
	}

	var wrappedTransport http.RoundTripper
	if base == SharedDefaultTransport() {
		sharedGCPAuthMu.RLock()
		if cached := sharedGCPTransByCreds[creds]; cached != nil {
			wrappedTransport = cached
		}
		sharedGCPAuthMu.RUnlock()
	}
	if wrappedTransport == nil {
		wrappedTransport = &oauth2.Transport{
			Base:   base,
			Source: creds.TokenSource,
		}
	}

	cp := *client
	cp.Transport = wrappedTransport
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = RejectCrossOriginRedirects
	}
	return &cp
}

func tokenSourcesEqual(a, b oauth2.TokenSource) bool {
	if a == nil || b == nil {
		return a == b
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	return ta == tb && ta.Comparable() && a == b
}
