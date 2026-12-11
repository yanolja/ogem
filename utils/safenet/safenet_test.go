package safenet

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsBlockedAddr(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"10.0.0.1",
		"10.255.255.254",
		"100.64.0.1",
		"100.127.255.254",
		"127.0.0.1",
		"127.0.0.53",
		"169.254.169.254",
		"169.254.0.1",
		"172.16.0.1",
		"172.31.255.254",
		"192.0.0.1",
		"192.0.2.1",
		"192.168.0.1",
		"192.168.1.100",
		"198.18.0.1",
		"198.19.255.254",
		"198.51.100.1",
		"203.0.113.1",
		"224.0.0.1",
		"239.255.255.250",
		"240.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"fc00::1",
		"fd12:3456:789a::1",
		"fe80::1",
		"fe80::1%eth0",
		"ff02::1",
		"ff01::1",
		"100::1",
		"2001:db8::1",
		"64:ff9b::169.254.169.254",
		"64:ff9b:1::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:10.0.0.1",
		"::ffff:172.16.0.1",
		"::ffff:192.168.1.1",
		"::ffff:0.0.0.0",
	}

	for _, raw := range blocked {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("failed to parse test addr %q: %v", raw, err)
		}
		if !IsBlockedAddr(addr) {
			t.Errorf("expected IsBlockedAddr(%q) == true, got false", raw)
		}
	}

	if !IsBlockedAddr(netip.Addr{}) {
		t.Errorf("expected invalid netip.Addr{} to be blocked")
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"172.32.0.1",
		"192.167.1.1",
		"100.128.0.1",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
		"::ffff:93.184.216.34",
	}

	for _, raw := range allowed {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("failed to parse test addr %q: %v", raw, err)
		}
		if IsBlockedAddr(addr) {
			t.Errorf("expected IsBlockedAddr(%q) == false, got true", raw)
		}
	}
}

func TestIsBlockedHostname(t *testing.T) {
	blocked := []string{
		"",
		"   ",
		"localhost",
		"LOCALHOST",
		"localhost.",
		"api.localhost",
		"sub.api.localhost.",
		"local",
		"printer.local",
		"my-service.local.",
		"internal",
		"service.internal",
		"metadata",
		"metadata.",
		"metadata.google.internal",
		"METADATA.GOOGLE.INTERNAL.",
		"foo.metadata.google.internal",
		"metadata.goog",
	}
	for _, host := range blocked {
		if !IsBlockedHostname(host) {
			t.Errorf("expected IsBlockedHostname(%q) == true, got false", host)
		}
	}

	allowed := []string{
		"example.com",
		"api.openai.com",
		"mylocalhost.com",
		"local.example.com",
		"internal.example.com",
		"metadata.example.com",
	}
	for _, host := range allowed {
		if IsBlockedHostname(host) {
			t.Errorf("expected IsBlockedHostname(%q) == false, got true", host)
		}
	}
}

func TestValidateHTTPURLAndValidateURL(t *testing.T) {
	blockedHTTP := []string{
		"",
		"   ",
		"ftp://example.com/file",
		"file:///etc/passwd",
		"ws://example.com/ws",
		"http://user:pass@example.com/path",
		"https:///missing-host",
		"http://127.0.0.1:8080/admin",
		"http://0.0.0.0:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:8080/",
		"http://[::ffff:127.0.0.1]/",
		"http://[::ffff:169.254.169.254]/",
		"http://localhost/admin",
		"http://sub.localhost/admin",
		"http://service.local/api",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://metadata/latest/meta-data/",
		"http://db.internal:5432/",
	}
	for _, raw := range blockedHTTP {
		u, err := ValidateHTTPURL(raw, false)
		if err == nil {
			t.Errorf("expected ValidateHTTPURL(%q, false) to fail, got %v", raw, u)
			continue
		}
		if !errors.Is(err, ErrBlockedURL) {
			t.Errorf("expected ErrBlockedURL for %q, got %v", raw, err)
		}
	}

	// Blocked IP literals must wrap both ErrBlockedURL and ErrBlockedIP.
	_, err := ValidateHTTPURL("http://169.254.169.254/latest/meta-data/", false)
	if !errors.Is(err, ErrBlockedIP) || !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected both ErrBlockedIP and ErrBlockedURL, got %v", err)
	}

	// Public HTTP/HTTPS URLs succeed.
	u, err := ValidateHTTPURL("HTTPS://api.openai.com/v1/chat/completions", false)
	if err != nil {
		t.Fatalf("unexpected error for public URL: %v", err)
	}
	if u.Scheme != "https" || u.Hostname() != "api.openai.com" {
		t.Errorf("unexpected parsed URL: %+v", u)
	}

	// allowPrivate=true permits private IPs and localhost, while still blocking bad schemes/userinfo.
	if _, err := ValidateHTTPURL("http://127.0.0.1:8080/v1", true); err != nil {
		t.Errorf("expected loopback allowed when allowPrivate=true, got %v", err)
	}
	if _, err := ValidateHTTPURL("http://localhost:8080/v1", true); err != nil {
		t.Errorf("expected localhost allowed when allowPrivate=true, got %v", err)
	}
	if _, err := ValidateHTTPURL("http://user:pass@127.0.0.1:8080/v1", true); !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected userinfo rejected even with allowPrivate=true, got %v", err)
	}
	if _, err := ValidateHTTPURL("ftp://127.0.0.1/file", true); !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected ftp rejected even with allowPrivate=true, got %v", err)
	}

	// ValidateURL with AllowUserInfo=true.
	if _, err := ValidateURL("https://user:pass@api.example.com/v1", URLOptions{
		AllowUserInfo: true,
	}); err != nil {
		t.Errorf("expected userinfo allowed when AllowUserInfo=true, got %v", err)
	}

	// WebSocket schemes (ws / wss).
	wsOpts := URLOptions{AllowedSchemes: []string{"ws", "wss"}}
	wsURL, err := ValidateURL("WSS://api.openai.com/v1/realtime", wsOpts)
	if err != nil {
		t.Fatalf("expected wss URL to pass: %v", err)
	}
	if wsURL.Scheme != "wss" {
		t.Errorf("expected normalized lowercase scheme wss, got %q", wsURL.Scheme)
	}
	if _, err := ValidateURL("ws://169.254.169.254/latest", wsOpts); !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected ws IMDS URL to be blocked, got %v", err)
	}
	if _, err := ValidateURL("https://api.openai.com/v1", wsOpts); !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected https rejected when only ws/wss allowed, got %v", err)
	}
	if _, err := ValidateURL("ws://127.0.0.1:9000/ws", URLOptions{
		AllowedSchemes: []string{"ws", "wss"},
		AllowPrivate:   true,
	}); err != nil {
		t.Errorf("expected ws loopback allowed with AllowPrivate=true, got %v", err)
	}
}

func TestDialControl(t *testing.T) {
	strict := DialControl(false)
	for _, addr := range []string{
		"127.0.0.1:8080",
		"0.0.0.0:80",
		"169.254.169.254:80",
		"10.0.0.1:443",
		"[::1]:8080",
		"[::ffff:127.0.0.1]:80",
		"[::ffff:10.0.0.1]:443",
		"[64:ff9b::169.254.169.254]:80",
		"invalid-no-port",
		"not-an-ip:80",
	} {
		err := strict("tcp", addr, nil)
		if !errors.Is(err, ErrBlockedIP) || !errors.Is(err, ErrBlockedURL) {
			t.Errorf("DialControl(false) on %q: expected ErrBlockedIP+ErrBlockedURL, got %v", addr, err)
		}
	}

	if err := strict("tcp4", "93.184.216.34:443", nil); err != nil {
		t.Errorf("DialControl(false) should allow public IP, got %v", err)
	}

	permissive := DialControl(true)
	if permissive == nil {
		t.Fatal("DialControl(true) must return a non-nil no-op callback")
	}
	if err := permissive("tcp4", "127.0.0.1:8080", nil); err != nil {
		t.Errorf("DialControl(true) should allow loopback, got %v", err)
	}
}

func TestSafeTransportAndSafeHTTPClient(t *testing.T) {
	tr := SafeTransport(false)
	if tr.Proxy != nil {
		t.Errorf("expected SafeTransport Proxy to be nil")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("expected TLS MinVersion >= 1.2")
	}

	// Loopback server MUST NOT be reachable when allowPrivate=false.
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Store(true)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	strictClient := SafeHTTPClient(5*time.Second, false)
	resp, err := strictClient.Get(srv.URL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatalf("expected strict SafeHTTPClient to block loopback server")
	}
	if !errors.Is(err, ErrBlockedIP) {
		t.Errorf("expected ErrBlockedIP, got %v", err)
	}
	if hit.Load() {
		t.Errorf("SSRF-blocked request must never reach loopback handler")
	}

	// Loopback server IS reachable when allowPrivate=true.
	privateClient := SafeHTTPClient(5*time.Second, true)
	resp, err = privateClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected allowPrivate=true client to reach loopback server: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !hit.Load() {
		t.Errorf("expected 200 OK from loopback server")
	}
}

func TestSafeHTTPClient_Redirects(t *testing.T) {
	// Test max redirect enforcement (default 5 redirects allowed, 6th blocked).
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hop int
		_, _ = fmt.Sscanf(r.URL.Path, "/hop/%d", &hop)
		if hop > 0 {
			http.Redirect(w, r, fmt.Sprintf("/hop/%d", hop-1), http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectSrv.Close()

	client := SafeHTTPClient(5*time.Second, true)

	// 5 redirects should succeed.
	resp, err := client.Get(redirectSrv.URL + "/hop/5")
	if err != nil {
		t.Fatalf("expected 5 redirects to succeed, got %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 OK after 5 redirects, got %d", resp.StatusCode)
	}

	// 6 redirects should fail.
	resp, err = client.Get(redirectSrv.URL + "/hop/6")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected 6th redirect to fail with ErrBlockedURL, got %v", err)
	}

	// Custom WithMaxRedirects(0) rejects even a single redirect.
	noRedirectClient := SafeHTTPClient(5*time.Second, true, WithMaxRedirects(0))
	resp, err = noRedirectClient.Get(redirectSrv.URL + "/hop/1")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected WithMaxRedirects(0) to block redirect with ErrBlockedURL, got %v", err)
	}

	// Cross-origin redirect rejection.
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/dest", http.StatusFound)
	}))
	defer originSrv.Close()

	sameOriginClient := SafeHTTPClient(5*time.Second, true, WithRejectCrossOriginRedirects(true))
	resp, err = sameOriginClient.Get(originSrv.URL + "/start")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected cross-origin redirect to be rejected with ErrBlockedURL, got %v", err)
	}

	// Redirect to disallowed scheme (e.g. http when only https allowed) or userinfo is rejected.
	badRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://user:pass@127.0.0.1/secret", http.StatusFound)
	}))
	defer badRedirectSrv.Close()

	resp, err = client.Get(badRedirectSrv.URL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedURL) {
		t.Errorf("expected redirect containing userinfo to fail with ErrBlockedURL, got %v", err)
	}

	// Redirect from a public URL to an IMDS IP is blocked by CheckRedirect when allowPrivate=false.
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "public.example.com" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://169.254.169.254/latest/meta-data/"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		t.Fatalf("blocked redirect target %s must never be dialed", req.URL)
		return nil, nil
	})
	strictRedirectClient := SafeHTTPClient(5*time.Second, false, WithTransport(rt), WithAllowedSchemes("http", "https"))
	resp, err = strictRedirectClient.Get("https://public.example.com/start")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedURL) || !errors.Is(err, ErrBlockedIP) {
		t.Errorf("expected redirect to IMDS to fail with ErrBlockedURL+ErrBlockedIP, got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
