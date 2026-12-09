package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	maxRecordedBodyBytes = 16 << 20 // 16 MiB cap for request ledger snapshots
	proxyReadHdrTimeout  = 10 * time.Second
	proxyHandshakeLimit  = 10 * time.Second
)

// RecordedRequest captures an upstream wire request intercepted by SandboxProxy.
type RecordedRequest struct {
	Method   string
	Host     string
	Path     string
	RawQuery string
	Headers  http.Header
	Body     []byte
}

// SandboxProxy is an air-gapped, fail-closed MITM HTTP/HTTPS/WSS CONNECT proxy.
// It terminates TLS using an ephemeral ECDSA Root CA and dispatches every request
// strictly to in-memory stubs without ever dialing external networks.
type SandboxProxy struct {
	caCert *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caFile string

	certMu    sync.Mutex
	leafCerts map[string]tls.Certificate

	listener net.Listener
	outerSrv *http.Server
	proxyURL string

	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.RWMutex
	handlers   map[string]http.Handler
	ledger     []RecordedRequest
	unexpected []RecordedRequest

	connMu      sync.Mutex
	activeConns map[net.Conn]struct{}
	innerSrvs   map[*http.Server]struct{}

	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newSandboxProxy(t testing.TB) *SandboxProxy {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate sandbox CA key: %v", err)
	}

	serial, err := randomSerial()
	if err != nil {
		t.Fatalf("generate sandbox CA serial: %v", err)
	}

	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "Ogem E2E Sandbox Root CA",
			Organization: []string{"Ogem E2E Sandbox"},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}

	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create sandbox CA cert: %v", err)
	}

	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse sandbox CA cert: %v", err)
	}

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(t.TempDir(), "sandbox-ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("write sandbox CA PEM: %v", err)
	}

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen sandbox proxy: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &SandboxProxy{
		caCert:      caCert,
		caKey:       caKey,
		caFile:      caFile,
		leafCerts:   make(map[string]tls.Certificate),
		listener:    ln,
		proxyURL:    "http://" + ln.Addr().String(),
		ctx:         ctx,
		cancel:      cancel,
		handlers:    make(map[string]http.Handler),
		activeConns: make(map[net.Conn]struct{}),
		innerSrvs:   make(map[*http.Server]struct{}),
	}

	p.outerSrv = &http.Server{
		Handler:           http.HandlerFunc(p.handleOuter),
		ReadHeaderTimeout: proxyReadHdrTimeout,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		TLSNextProto:      make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
	}

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		_ = p.outerSrv.Serve(ln)
	}()

	t.Cleanup(p.Close)
	return p
}

// RegisterHost binds a deterministic stub handler to an upstream hostname.
func (p *SandboxProxy) RegisterHost(host string, handler http.Handler) {
	normalized := normalizeSandboxHost(host)
	p.mu.Lock()
	p.handlers[normalized] = handler
	p.mu.Unlock()
}

// Env returns proxy and root CA environment variables for sandboxed subprocesses.
func (p *SandboxProxy) Env() []string {
	return []string{
		"HTTPS_PROXY=" + p.proxyURL,
		"HTTP_PROXY=" + p.proxyURL,
		"NO_PROXY=127.0.0.1,localhost",
		"SSL_CERT_FILE=" + p.caFile,
	}
}

// ProxyURL returns the http://127.0.0.1:<port> URL of the MITM proxy.
func (p *SandboxProxy) ProxyURL() string {
	return p.proxyURL
}

// CAFile returns the absolute path to the ephemeral Root CA PEM file.
func (p *SandboxProxy) CAFile() string {
	return p.caFile
}

// Requests returns a snapshot copy of every intercepted upstream request.
func (p *SandboxProxy) Requests() []RecordedRequest {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]RecordedRequest, len(p.ledger))
	for i, rec := range p.ledger {
		out[i] = cloneRecordedRequest(rec)
	}
	return out
}

// RequestsForHost returns all intercepted requests directed to host.
func (p *SandboxProxy) RequestsForHost(host string) []RecordedRequest {
	target := normalizeSandboxHost(host)
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []RecordedRequest
	for _, rec := range p.ledger {
		if rec.Host == target {
			out = append(out, cloneRecordedRequest(rec))
		}
	}
	return out
}

// ResetLedger clears recorded and unexpected requests between subtests.
func (p *SandboxProxy) ResetLedger() {
	p.mu.Lock()
	p.ledger = nil
	p.unexpected = nil
	p.mu.Unlock()
}

// RecordUnexpected records an unhandled path on a registered host and writes 502.
func (p *SandboxProxy) RecordUnexpected(w http.ResponseWriter, r *http.Request, host string) {
	rec := RecordedRequest{
		Method:   r.Method,
		Host:     normalizeSandboxHost(host),
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Headers:  r.Header.Clone(),
	}
	p.mu.Lock()
	p.unexpected = append(p.unexpected, rec)
	p.mu.Unlock()
	writeSandboxBadGateway(w, fmt.Sprintf("unhandled sandbox route: %s %s%s", r.Method, rec.Host, r.URL.RequestURI()))
}

// AssertNoUnexpectedEgress fails t if any request hit an unregistered host or unhandled path.
func (p *SandboxProxy) AssertNoUnexpectedEgress(t testing.TB) {
	t.Helper()
	p.mu.RLock()
	bad := make([]RecordedRequest, len(p.unexpected))
	copy(bad, p.unexpected)
	p.mu.RUnlock()

	if len(bad) > 0 {
		var sb strings.Builder
		sb.WriteString("unexpected sandbox egress detected:\n")
		for _, rec := range bad {
			_, _ = fmt.Fprintf(&sb, "  - %s %s%s", rec.Method, rec.Host, rec.Path)
			if rec.RawQuery != "" {
				_, _ = fmt.Fprintf(&sb, "?%s", rec.RawQuery)
			}
			sb.WriteByte('\n')
		}
		t.Fatal(sb.String())
	}
}

// Close shuts down the outer proxy server, drains all active MITM TLS connections,
// and waits for every proxy goroutine to exit cleanly.
func (p *SandboxProxy) Close() {
	p.closeOnce.Do(func() {
		p.cancel()

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = p.outerSrv.Shutdown(shutdownCtx)
		shutdownCancel()
		_ = p.listener.Close()

		p.connMu.Lock()
		conns := make([]net.Conn, 0, len(p.activeConns))
		for c := range p.activeConns {
			conns = append(conns, c)
		}
		srvs := make([]*http.Server, 0, len(p.innerSrvs))
		for s := range p.innerSrvs {
			srvs = append(srvs, s)
		}
		p.connMu.Unlock()

		for _, s := range srvs {
			_ = s.Close()
		}
		for _, c := range conns {
			_ = c.Close()
		}

		p.wg.Wait()
	})
}

func (p *SandboxProxy) handleOuter(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	targetHost := r.URL.Host
	if strings.TrimSpace(targetHost) == "" {
		targetHost = r.Host
	}
	p.dispatch(targetHost, w, r)
}

func (p *SandboxProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(r.Host)
	if target == "" {
		target = strings.TrimSpace(r.URL.Host)
	}
	targetHost := normalizeSandboxHost(target)
	if targetHost == "" {
		writeSandboxBadGateway(w, "missing CONNECT target host")
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		writeSandboxBadGateway(w, "proxy connection hijacking unsupported")
		return
	}
	rawConn, bufRW, err := hj.Hijack()
	if err != nil {
		return
	}

	if _, err := io.WriteString(rawConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = rawConn.Close()
		return
	}

	// Preserve any early TLS ClientHello bytes already buffered by net/http's reader.
	baseConn := rawConn
	if bufRW != nil && bufRW.Reader.Buffered() > 0 {
		baseConn = &bufferedConn{Conn: rawConn, r: bufRW.Reader}
	}

	leafCert, err := p.leafCertForHost(targetHost)
	if err != nil {
		_ = baseConn.Close()
		return
	}

	tlsConn := tls.Server(baseConn, &tls.Config{
		Certificates: []tls.Certificate{leafCert},
		NextProtos:   []string{"http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.serveInterceptedTLS(targetHost, tlsConn)
	}()
}

func (p *SandboxProxy) serveInterceptedTLS(targetHost string, tlsConn *tls.Conn) {
	hsCtx, hsCancel := context.WithTimeout(p.ctx, proxyHandshakeLimit)
	err := tlsConn.HandshakeContext(hsCtx)
	hsCancel()
	if err != nil {
		_ = tlsConn.Close()
		return
	}

	done := make(chan struct{})
	tConn := &trackedConn{
		Conn: tlsConn,
		onClose: func() {
			p.untrackConn(tlsConn)
			close(done)
		},
	}
	p.trackConn(tlsConn)

	// If proxy closed concurrently while registering, tear down immediately.
	if p.ctx.Err() != nil {
		_ = tConn.Close()
		return
	}

	ln := &singleConnListener{
		conn: tConn,
		done: done,
		ctx:  p.ctx,
		addr: p.listener.Addr(),
	}

	innerSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p.dispatch(targetHost, w, r)
		}),
		ReadHeaderTimeout: proxyReadHdrTimeout,
		BaseContext:       func(net.Listener) context.Context { return p.ctx },
		TLSNextProto:      make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
	}

	p.trackInnerServer(innerSrv)
	defer p.untrackInnerServer(innerSrv)

	_ = innerSrv.Serve(ln)
	_ = tConn.Close()
}

func (p *SandboxProxy) dispatch(targetHost string, w http.ResponseWriter, r *http.Request) {
	host := normalizeSandboxHost(targetHost)
	isWS := strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")

	var bodyBytes []byte
	if !isWS && r.Body != nil {
		limited := io.LimitReader(r.Body, maxRecordedBodyBytes+1)
		data, err := io.ReadAll(limited)
		_ = r.Body.Close()
		if err != nil {
			writeSandboxBadGateway(w, "failed to read proxied request body")
			return
		}
		if int64(len(data)) > maxRecordedBodyBytes {
			writeSandboxBadGateway(w, "proxied request body exceeded sandbox limit")
			return
		}
		bodyBytes = data
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	rec := RecordedRequest{
		Method:   r.Method,
		Host:     host,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Headers:  r.Header.Clone(),
		Body:     append([]byte(nil), bodyBytes...),
	}

	p.mu.Lock()
	p.ledger = append(p.ledger, rec)
	handler, ok := p.handlers[host]
	if !ok {
		p.unexpected = append(p.unexpected, rec)
	}
	p.mu.Unlock()

	if !ok {
		writeSandboxBadGateway(w, fmt.Sprintf("air-gap blocked unregistered host: %s %s%s", r.Method, host, r.URL.RequestURI()))
		return
	}

	handler.ServeHTTP(w, r)
}

func (p *SandboxProxy) leafCertForHost(host string) (tls.Certificate, error) {
	p.certMu.Lock()
	defer p.certMu.Unlock()

	if cert, ok := p.leafCerts[host]; ok {
		return cert, nil
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := randomSerial()
	if err != nil {
		return tls.Certificate{}, err
	}

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: host,
		},
		NotBefore:   now.Add(-5 * time.Minute),
		NotAfter:    now.Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}

	leafDER, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &leafKey.PublicKey, p.caKey)
	if err != nil {
		return tls.Certificate{}, err
	}

	leafCert := tls.Certificate{
		Certificate: [][]byte{leafDER, p.caCert.Raw},
		PrivateKey:  leafKey,
	}
	p.leafCerts[host] = leafCert
	return leafCert, nil
}

func (p *SandboxProxy) trackConn(c net.Conn) {
	p.connMu.Lock()
	p.activeConns[c] = struct{}{}
	p.connMu.Unlock()
}

func (p *SandboxProxy) untrackConn(c net.Conn) {
	p.connMu.Lock()
	delete(p.activeConns, c)
	p.connMu.Unlock()
}

func (p *SandboxProxy) trackInnerServer(s *http.Server) {
	p.connMu.Lock()
	p.innerSrvs[s] = struct{}{}
	p.connMu.Unlock()
}

func (p *SandboxProxy) untrackInnerServer(s *http.Server) {
	p.connMu.Lock()
	delete(p.innerSrvs, s)
	p.connMu.Unlock()
}

func normalizeSandboxHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	return strings.ToLower(strings.Trim(trimmed, "[]"))
}

func cloneRecordedRequest(rec RecordedRequest) RecordedRequest {
	return RecordedRequest{
		Method:   rec.Method,
		Host:     rec.Host,
		Path:     rec.Path,
		RawQuery: rec.RawQuery,
		Headers:  rec.Headers.Clone(),
		Body:     append([]byte(nil), rec.Body...),
	}
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, err
	}
	if n.Sign() <= 0 {
		n.SetInt64(1)
	}
	return n, nil
}

func writeSandboxBadGateway(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": msg,
			"type":    "sandbox_airgap_error",
		},
	})
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

type trackedConn struct {
	net.Conn
	closeOnce sync.Once
	onClose   func()
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return err
}

// singleConnListener yields one TLS connection to an inner http.Server, then blocks
// until that connection closes (including after a WebSocket hijack) or ctx cancels.
type singleConnListener struct {
	mu       sync.Mutex
	conn     net.Conn
	accepted bool
	closed   bool
	done     <-chan struct{}
	ctx      context.Context
	addr     net.Addr
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.accepted && !l.closed && l.conn != nil {
		l.accepted = true
		c := l.conn
		l.conn = nil
		l.mu.Unlock()
		return c, nil
	}
	l.mu.Unlock()

	select {
	case <-l.done:
		return nil, net.ErrClosed
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}

func (l *singleConnListener) Close() error {
	l.mu.Lock()
	l.closed = true
	c := l.conn
	l.conn = nil
	l.mu.Unlock()
	if c != nil {
		return c.Close()
	}
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	if l.addr != nil {
		return l.addr
	}
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

func TestSandboxProxy_FailClosedAirGap(t *testing.T) {
	sandbox := newSandboxProxy(t)

	caPEM, err := os.ReadFile(sandbox.CAFile())
	if err != nil {
		t.Fatalf("read CA file: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("failed to parse sandbox CA PEM")
	}

	proxyURL, err := url.Parse(sandbox.ProxyURL())
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				MinVersion: tls.VersionTLS12,
			},
		},
		Timeout: 5 * time.Second,
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://unregistered.invalid/v1/secret", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	// #nosec G704 -- routed strictly through local loopback MITM SandboxProxy
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxied request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway for unregistered host, got %d", resp.StatusCode)
	}

	sandbox.mu.RLock()
	unexpLen := len(sandbox.unexpected)
	sandbox.mu.RUnlock()
	if unexpLen != 1 {
		t.Fatalf("expected 1 unexpected egress entry, got %d", unexpLen)
	}
}
