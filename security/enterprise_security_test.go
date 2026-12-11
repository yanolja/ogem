package security

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/store"
	"github.com/yanolja/ogem/utils"
)

func TestAuditLogger_FileOCSFWebhookSyslogAndSQLSink(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop().Sugar()

	// 1. Set up a webhook test server that returns 503 once then 200 OK (verifies retry/backoff + headers + OCSF).
	var (
		webhookAttempts atomic.Int32
		webhookMu       sync.Mutex
		webhookHeaders  http.Header
		webhookPayload  map[string]interface{}
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := webhookAttempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		webhookMu.Lock()
		webhookHeaders = r.Header.Clone()
		webhookPayload = body
		webhookMu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer webhookSrv.Close()

	// 2. Set up a local UDP syslog receiver.
	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = udpConn.Close() }()
	udpReceived := make(chan string, 4)
	go func() {
		buf := make([]byte, 8192)
		for {
			n, _, readErr := udpConn.ReadFrom(buf)
			if readErr != nil {
				return
			}
			udpReceived <- string(buf[:n])
		}
	}()

	// 3. Set up a local TCP syslog receiver.
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = tcpLn.Close() }()
	tcpReceived := make(chan string, 4)
	go func() {
		for {
			conn, accErr := tcpLn.Accept()
			if accErr != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			_ = conn.Close()
			if line != "" {
				tcpReceived <- line
			}
		}
	}()

	// 4. Open SQLite store for tamper-evident audit_logs sink.
	st, err := store.Open(store.Config{Driver: "sqlite", DSN: ":memory:"})
	require.NoError(t, err)
	defer func() { _ = st.Close() }()

	tmpDir := t.TempDir()
	ndjsonPath := filepath.Join(tmpDir, "audit.ndjson")
	ocsfPath := filepath.Join(tmpDir, "audit.ocsf.ndjson")

	auditor := NewAuditLogger(&AuditConfig{
		Enabled:           true,
		MinSeverity:       AuditSeverityInfo,
		IncludeClientInfo: true,
		FlushInterval:     15 * time.Millisecond,
		Destinations: []AuditDestination{
			{Name: "ndjson_file", Type: "file", Endpoint: ndjsonPath, Format: "json"},
			{Name: "ocsf_file", Type: "file", Endpoint: ocsfPath, Format: "ocsf"},
			{
				Name:                 "siem_webhook",
				Type:                 "webhook",
				Endpoint:             webhookSrv.URL + "/ingest",
				Format:               "ocsf",
				Headers:              map[string]string{"X-SIEM-Token": "tok-123"},
				AllowPrivateNetworks: true,
				MaxRetries:           2,
			},
			{Name: "udp_syslog", Type: "syslog", Endpoint: "udp://" + udpConn.LocalAddr().String(), Format: "json"},
			{Name: "tcp_syslog", Type: "syslog", Endpoint: "tcp://" + tcpLn.Addr().String(), Format: "json"},
		},
	}, logger)
	auditor.SetStore(st)

	auditor.LogAuthentication(ctx, "alice", "oidc", true, "verified")
	auditor.LogSecurityEvent(ctx, "key_blocked", "blocked compromised key", AuditSeverityCritical, map[string]interface{}{"key_id": "key_1"})
	require.NoError(t, auditor.Close())

	// Verify file permissions (0600) and NDJSON contents.
	info, err := os.Stat(ndjsonPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	//nolint:gosec // G304: reading test temp NDJSON audit file
	rawNDJSON, err := os.ReadFile(ndjsonPath)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(rawNDJSON)), "\n")
	require.Len(t, lines, 2)
	var parsedEvent AuditEvent
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &parsedEvent))
	assert.Equal(t, AuditEventAuthentication, parsedEvent.Type)

	// Verify OCSF JSON file contents.
	//nolint:gosec // G304: reading test temp OCSF audit file
	rawOCSF, err := os.ReadFile(ocsfPath)
	require.NoError(t, err)
	ocsfLines := strings.Split(strings.TrimSpace(string(rawOCSF)), "\n")
	require.Len(t, ocsfLines, 2)
	var ocsfMap map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(ocsfLines[0]), &ocsfMap))
	assert.Equal(t, float64(3002), ocsfMap["class_uid"])
	assert.Equal(t, "Authentication", ocsfMap["class_name"])

	// Verify webhook received retried OCSF delivery + custom header.
	assert.GreaterOrEqual(t, webhookAttempts.Load(), int32(2))
	webhookMu.Lock()
	assert.Equal(t, "tok-123", webhookHeaders.Get("X-SIEM-Token"))
	assert.NotEmpty(t, webhookHeaders.Get("X-Ogem-Event-ID"))
	assert.NotNil(t, webhookPayload["class_uid"])
	webhookMu.Unlock()

	// Verify UDP & TCP RFC 5424 syslog messages arrived.
	select {
	case msg := <-udpReceived:
		assert.True(t, strings.HasPrefix(msg, "<"))
		assert.Contains(t, msg, " ogem - ")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for UDP syslog message")
	}
	select {
	case msg := <-tcpReceived:
		assert.True(t, strings.HasPrefix(msg, "<"))
		assert.Contains(t, msg, " ogem - ")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TCP syslog message")
	}

	// Verify tamper-evident SQL audit_logs persistence & hash chain integrity!
	sqlLogs, total, err := st.QueryAuditLogs(ctx, store.AuditFilter{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Len(t, sqlLogs, 2)

	chain, err := st.VerifyAuditChain(ctx)
	require.NoError(t, err)
	assert.True(t, chain.Valid)
	assert.Equal(t, int64(2), chain.EntriesChecked)

	// Verify SSRF blocking when AllowPrivateNetworks is false.
	ssrfAuditor := NewAuditLogger(&AuditConfig{Enabled: false}, logger)
	defer func() { _ = ssrfAuditor.Close() }()
	ssrfErr := ssrfAuditor.sendWebhook(AuditEvent{ID: "ev1", Message: "test"}, AuditDestination{
		Name:                 "ssrf",
		Type:                 "webhook",
		Endpoint:             "http://127.0.0.1:9999/hook",
		AllowPrivateNetworks: false,
	})
	require.Error(t, ssrfErr)
	assert.Contains(t, ssrfErr.Error(), "SSRF")
}

func TestContentFilter_RegexRedactLogAndExternalModeration(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Mock OpenAI-compatible Moderation API server.
	modSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer mod-secret", r.Header.Get("Authorization"))
		var req openAIModerationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		flagged := strings.Contains(strings.ToLower(req.Input), "forbidden-by-mod")
		score := 0.05
		if flagged {
			score = 0.94
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "modr-1",
			"model": req.Model,
			"results": []map[string]any{
				{
					"flagged": flagged,
					"categories": map[string]bool{
						"violence": flagged,
					},
					"category_scores": map[string]float64{
						"violence": score,
					},
				},
			},
		})
	}))
	defer modSrv.Close()

	mgr, err := NewSecurityManager(&SecurityConfig{
		Enabled: true,
		ContentFiltering: &ContentFilteringConfig{
			Enabled:            true,
			BlockInappropriate: false,
			BlockHarmful:       true,
			CustomKeywords:     []string{"bannedphrase"},
			CustomRules: []ContentFilterRule{
				{
					Name:        "internal_code_redact",
					Pattern:     `INTERNAL-\d{4}`,
					IsRegex:     true,
					Action:      "redact",
					Replacement: "[INTERNAL_REDACTED]",
					Description: "Redacted internal project code",
					Confidence:  0.95,
				},
				{
					Name:        "audit_watch",
					Pattern:     `watchword`,
					IsRegex:     true,
					Action:      "log",
					Description: "Logged watchword",
					Confidence:  0.7,
				},
			},
			ModerationAPI: &ModerationAPIConfig{
				Enabled:              true,
				Endpoint:             modSrv.URL + "/v1/moderations",
				APIKey:               "mod-secret",
				ConfidenceThreshold:  0.8,
				Categories:           []string{"violence"},
				AllowPrivateNetworks: true,
				FailClosed:           true,
			},
		},
	}, logger)
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()

	// 1. Regex redact action modifies cloned request without mutating original.
	origText := "Please summarize INTERNAL-4821 and mention watchword"
	reqRedact := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr(origText)}},
		},
	}
	outReq, res, err := mgr.ValidateAndSecureRequest(ctx, reqRedact, "u1", "/v1/chat/completions", "gpt-5.4")
	require.NoError(t, err)
	assert.True(t, res.Allowed)
	assert.Equal(t, origText, *reqRedact.Messages[0].Content.String) // original untouched
	assert.Contains(t, *outReq.Messages[0].Content.String, "[INTERNAL_REDACTED]")
	assert.NotContains(t, *outReq.Messages[0].Content.String, "INTERNAL-4821")

	// 2. Custom keyword blocks request.
	reqKW := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("Contains BannedPhrase here")}},
		},
	}
	_, res, err = mgr.ValidateAndSecureRequest(ctx, reqKW, "u1", "/v1/chat/completions", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)

	// 3. External moderation API flags and blocks request.
	reqMod := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("This has forbidden-by-mod text")}},
		},
	}
	_, res, err = mgr.ValidateAndSecureRequest(ctx, reqMod, "u1", "/v1/chat/completions", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)
	cfRes, ok := res.Detections["content_filtering"].(*ContentFilterResult)
	require.True(t, ok)
	assert.Equal(t, "violence", cfRes.Category)
	assert.InDelta(t, 0.94, cfRes.Confidence, 1e-6)

	// 4. Invalid strict regex fails manager construction.
	_, err = NewSecurityManager(&SecurityConfig{
		Enabled: true,
		ContentFiltering: &ContentFilteringConfig{
			Enabled: true,
			CustomRules: []ContentFilterRule{
				{Name: "bad_re", Pattern: "[unclosed", IsRegex: true, Action: "block"},
			},
		},
	}, logger)
	require.Error(t, err)
}

func TestAES256GCMFieldEncryption(t *testing.T) {
	keyRaw := make([]byte, 32)
	_, err := rand.Read(keyRaw)
	require.NoError(t, err)

	b64Key := base64.StdEncoding.EncodeToString(keyRaw)
	hexKey := hex.EncodeToString(keyRaw)

	// 1. Fails closed when enabled with no key.
	t.Setenv(DefaultEncryptionKeyEnvVar, "")
	_, err = NewFieldEncryptor(&EncryptionConfig{Enabled: true, Algorithm: "AES-256-GCM"})
	require.Error(t, err)

	// 2. Fails closed on short key.
	_, err = NewFieldEncryptor(&EncryptionConfig{Enabled: true, Key: base64.StdEncoding.EncodeToString([]byte("short"))})
	require.Error(t, err)

	// 3. Base64 key round-trip through SecurityManager with unique nonces.
	mgr, err := NewSecurityManager(&SecurityConfig{
		Enabled: true,
		Encryption: &EncryptionConfig{
			Enabled:   true,
			Algorithm: "AES-256-GCM",
			Key:       b64Key,
		},
	}, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	ct1, err := mgr.EncryptField("sk-secret-value-123")
	require.NoError(t, err)
	ct2, err := mgr.EncryptField("sk-secret-value-123")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(ct1, "enc:v1:"))
	assert.NotEqual(t, ct1, ct2, "fresh random nonces must yield distinct ciphertexts")

	pt, err := mgr.DecryptField(ct1)
	require.NoError(t, err)
	assert.Equal(t, "sk-secret-value-123", pt)

	// Tampered ciphertext rejected.
	tampered := ct1[:len(ct1)-2] + "AA"
	_, err = mgr.DecryptField(tampered)
	require.Error(t, err)

	// 4. Env var hex key + AAD verification.
	t.Setenv("TEST_OGEM_ENC_KEY", hexKey)
	enc, err := NewFieldEncryptor(&EncryptionConfig{
		Enabled:   true,
		KeyEnvVar: "TEST_OGEM_ENC_KEY",
	})
	require.NoError(t, err)

	sealed, err := enc.EncryptBytes([]byte("payload"), []byte("tenant:org-1"))
	require.NoError(t, err)
	opened, err := enc.DecryptBytes(sealed, []byte("tenant:org-1"))
	require.NoError(t, err)
	assert.Equal(t, []byte("payload"), opened)

	_, err = enc.DecryptBytes(sealed, []byte("tenant:org-2"))
	require.Error(t, err)

	// 5. Verify FieldCipher-compatible Encrypt/Decrypt methods directly.
	var cipherAdapter store.FieldCipher = enc
	encVal, err := cipherAdapter.Encrypt("secret-meta")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(encVal, "enc:v1:"))
	decVal, err := cipherAdapter.Decrypt(encVal)
	require.NoError(t, err)
	assert.Equal(t, "secret-meta", decVal)
}

func TestAuditLogger_ElasticsearchDestination(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("JSON payload with @timestamp, custom index, ApiKey auth, and 429/5xx retry", func(t *testing.T) {
		var (
			attempts atomic.Int32
			mu       sync.Mutex
			gotPath  string
			gotHdr   http.Header
			gotBody  map[string]interface{}
		)
		esSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if n == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var doc map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&doc)
			mu.Lock()
			gotPath = r.URL.Path
			gotHdr = r.Header.Clone()
			gotBody = doc
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"result":"created"}`))
		}))
		defer esSrv.Close()

		auditor := NewAuditLogger(&AuditConfig{Enabled: false}, logger)
		defer func() { _ = auditor.Close() }()

		ev := AuditEvent{
			ID:        "evt-es-1",
			Timestamp: time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC),
			Type:      AuditEventAuthentication,
			Severity:  AuditSeverityInfo,
			UserID:    "alice",
			Message:   "user login succeeded",
		}
		err := auditor.sendToDestination(ev, AuditDestination{
			Name:                 "es-prod",
			Type:                 "elasticsearch",
			Endpoint:             esSrv.URL + "/prefix/",
			Format:               "json",
			Headers:              map[string]string{"X-Cluster-Tenant": "acme"},
			Options:              map[string]string{"index": "ogem-audit-2026.12", "api_key": "es-api-key-token"},
			AllowPrivateNetworks: true,
			MaxRetries:           3,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(3), attempts.Load())

		mu.Lock()
		assert.Equal(t, "/prefix/ogem-audit-2026.12/_doc", gotPath)
		assert.Equal(t, "ApiKey es-api-key-token", gotHdr.Get("Authorization"))
		assert.Equal(t, "acme", gotHdr.Get("X-Cluster-Tenant"))
		assert.Equal(t, "evt-es-1", gotHdr.Get("X-Ogem-Event-ID"))
		assert.Equal(t, "2026-12-11T15:00:00Z", gotBody["@timestamp"])
		assert.Equal(t, "alice", gotBody["user_id"])
		assert.Equal(t, "user login succeeded", gotBody["message"])
		mu.Unlock()
	})

	t.Run("OCSF payload with default index and explicit Authorization header", func(t *testing.T) {
		var (
			mu      sync.Mutex
			gotPath string
			gotHdr  http.Header
			gotBody map[string]interface{}
		)
		esSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var doc map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&doc)
			mu.Lock()
			gotPath = r.URL.Path
			gotHdr = r.Header.Clone()
			gotBody = doc
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		}))
		defer esSrv.Close()

		auditor := NewAuditLogger(&AuditConfig{Enabled: false}, logger)
		defer func() { _ = auditor.Close() }()

		ev := AuditEvent{
			ID:       "evt-es-ocsf",
			Type:     AuditEventSecurityEvent,
			Severity: AuditSeverityCritical,
			UserID:   "bob",
			Message:  "blocked suspicious payload",
		}
		err := auditor.sendToDestination(ev, AuditDestination{
			Name:                 "es-ocsf",
			Type:                 "elasticsearch",
			Endpoint:             esSrv.URL,
			Format:               "ocsf",
			Headers:              map[string]string{"Authorization": "Basic dXNlcjpwYXNz"},
			AllowPrivateNetworks: true,
		})
		require.NoError(t, err)

		mu.Lock()
		assert.Equal(t, "/ogem-audit/_doc", gotPath)
		assert.Equal(t, "Basic dXNlcjpwYXNz", gotHdr.Get("Authorization"))
		assert.Equal(t, float64(2001), gotBody["class_uid"])
		assert.Equal(t, "Security Finding", gotBody["class_name"])
		assert.NotEmpty(t, gotBody["@timestamp"])
		mu.Unlock()
	})

	t.Run("4xx non-429 fails immediately without retries, bad index & SSRF rejected", func(t *testing.T) {
		var attempts atomic.Int32
		esSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer esSrv.Close()

		auditor := NewAuditLogger(&AuditConfig{Enabled: false}, logger)
		defer func() { _ = auditor.Close() }()

		err := auditor.sendElasticsearch(AuditEvent{ID: "ev-400", Message: "bad"}, AuditDestination{
			Name:                 "es-400",
			Type:                 "elasticsearch",
			Endpoint:             esSrv.URL,
			AllowPrivateNetworks: true,
			MaxRetries:           3,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP 400")
		assert.Equal(t, int32(1), attempts.Load())

		// Invalid index names rejected before making any network request.
		for _, badIdx := range []string{"../evil", "UPPERCASE", "-leading-dash", "_internal", "bad/slash"} {
			idxErr := auditor.sendElasticsearch(AuditEvent{ID: "ev-idx"}, AuditDestination{
				Name:                 "es-bad-idx",
				Type:                 "elasticsearch",
				Endpoint:             esSrv.URL,
				Options:              map[string]string{"index": badIdx},
				AllowPrivateNetworks: true,
			})
			require.Error(t, idxErr, "expected error for index %q", badIdx)
		}

		// SSRF blocked when AllowPrivateNetworks is false.
		ssrfErr := auditor.sendElasticsearch(AuditEvent{ID: "ev-ssrf"}, AuditDestination{
			Name:                 "es-ssrf",
			Type:                 "elasticsearch",
			Endpoint:             "http://127.0.0.1:9200",
			AllowPrivateNetworks: false,
		})
		require.Error(t, ssrfErr)
		assert.Contains(t, ssrfErr.Error(), "SSRF")
	})
}
