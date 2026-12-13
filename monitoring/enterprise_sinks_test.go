package monitoring

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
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
	"golang.org/x/oauth2"
)

func sampleExportRecord(id, org, team, model string, cost float64) ExportRecord {
	return ExportRecord{
		ID:               id,
		RequestID:        "req-" + id,
		Timestamp:        time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC),
		OrgID:            org,
		TeamID:           team,
		UserID:           "user-42",
		KeyID:            "key-99",
		KeyName:          "prod-app-key",
		Provider:         "openai",
		Region:           "us-east-1",
		Model:            model,
		RequestedModel:   model,
		Endpoint:         "/v1/chat/completions",
		Method:           http.MethodPost,
		StatusCode:       200,
		LatencyMs:        250,
		TTFTMs:           45,
		PromptTokens:     120,
		CompletionTokens: 80,
		TotalTokens:      200,
		CachedTokens:     20,
		CostUSD:          cost,
		CacheHit:         false,
		Stream:           true,
		Metadata:         map[string]string{"env": "prod"},
	}
}

func TestGCSExporter_PlainGzipAndSSRF(t *testing.T) {
	logger := zap.NewNop().Sugar()

	type uploadCapture struct {
		path        string
		uploadType  string
		objectName  string
		auth        string
		contentType string
		body        []byte
	}
	var (
		mu       sync.Mutex
		captures []uploadCapture
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		mu.Lock()
		captures = append(captures, uploadCapture{
			path:        r.URL.Path,
			uploadType:  r.URL.Query().Get("uploadType"),
			objectName:  r.URL.Query().Get("name"),
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			body:        body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// SSRF rejected when AllowPrivateNetworks is false.
	// #nosec G101 -- synthetic test token for mock GCS server
	_, err := NewGCSExporter(GCSExporterConfig{
		Bucket:      "my-bucket",
		Endpoint:    srv.URL,
		BearerToken: "gcs-test-tok",
	}, logger)
	require.Error(t, err)

	// 1. Plain NDJSON upload with static bearer token.
	// #nosec G101 -- synthetic test token for mock GCS server
	plainExp, err := NewGCSExporter(GCSExporterConfig{
		Bucket:               "analytics-bucket",
		Prefix:               "llm/spend",
		Endpoint:             srv.URL,
		BearerToken:          "gcs-static-token",
		BatchSize:            2,
		FlushInterval:        time.Second,
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)

	assert.True(t, plainExp.Enqueue(sampleExportRecord("g1", "org-1", "team-1", "gpt-5.4", 0.015)))
	assert.True(t, plainExp.Enqueue(sampleExportRecord("g2", "org-1", "team-1", "gpt-5.4", 0.025)))
	require.NoError(t, plainExp.Shutdown(context.Background()))

	// 2. Gzipped NDJSON upload with custom OAuth2 TokenSource.
	// #nosec G101 -- synthetic test OAuth2 token for mock GCS server
	oauthToken := &oauth2.Token{AccessToken: "oauth2-dynamic-token"}
	gzipExp, err := NewGCSExporter(GCSExporterConfig{
		Bucket:               "analytics-bucket",
		Prefix:               "llm/compressed",
		Endpoint:             srv.URL,
		Gzip:                 true,
		TokenSource:          oauth2.StaticTokenSource(oauthToken),
		BatchSize:            5,
		FlushInterval:        time.Second,
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)

	assert.True(t, gzipExp.Enqueue(sampleExportRecord("g3", "org-2", "team-2", "claude-sonnet-5-5", 0.04)))
	require.NoError(t, gzipExp.Shutdown(context.Background()))

	mu.Lock()
	require.Len(t, captures, 2)
	plainCap := captures[0]
	gzipCap := captures[1]
	mu.Unlock()

	assert.Equal(t, "/upload/storage/v1/b/analytics-bucket/o", plainCap.path)
	assert.Equal(t, "media", plainCap.uploadType)
	assert.True(t, strings.HasPrefix(plainCap.objectName, "llm/spend/"))
	assert.True(t, strings.HasSuffix(plainCap.objectName, ".jsonl"))
	assert.Equal(t, "Bearer gcs-static-token", plainCap.auth)
	assert.Equal(t, "application/x-ndjson", plainCap.contentType)
	lines := strings.Split(strings.TrimSpace(string(plainCap.body)), "\n")
	require.Len(t, lines, 2)
	var rec1 ExportRecord
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &rec1))
	assert.Equal(t, "g1", rec1.ID)

	assert.Equal(t, "/upload/storage/v1/b/analytics-bucket/o", gzipCap.path)
	assert.True(t, strings.HasPrefix(gzipCap.objectName, "llm/compressed/"))
	assert.True(t, strings.HasSuffix(gzipCap.objectName, ".jsonl.gz"))
	assert.Equal(t, "Bearer oauth2-dynamic-token", gzipCap.auth)
	assert.Equal(t, "application/gzip", gzipCap.contentType)

	gr, err := gzip.NewReader(bytes.NewReader(gzipCap.body))
	require.NoError(t, err)
	unzipped, err := io.ReadAll(gr)
	require.NoError(t, err)
	require.NoError(t, gr.Close())
	var rec3 ExportRecord
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(unzipped), &rec3))
	assert.Equal(t, "g3", rec3.ID)
}

func TestFOCUSExporter_RecordFormatAndDestinations(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// 1. Verify BuildFOCUSRecord conforms to CNCF FOCUS 1.0 columns.
	rec := sampleExportRecord("f1", "org-fin", "team-fin", "gpt-5.4", 0.1234)
	focus := BuildFOCUSRecord(rec)
	assert.Equal(t, "2026-06-01T00:00:00Z", focus.BillingPeriodStart)
	assert.Equal(t, "2026-07-01T00:00:00Z", focus.BillingPeriodEnd)
	assert.Equal(t, "Usage", focus.ChargeCategory)
	assert.Equal(t, "openai", focus.ProviderName)
	assert.Equal(t, "LLM Inference", focus.ServiceName)
	assert.Equal(t, "gpt-5.4", focus.ResourceId)
	assert.Equal(t, "gpt-5.4", focus.ResourceName)
	assert.Equal(t, "team-fin", focus.SubAccountId)
	assert.Equal(t, "prod-app-key", focus.SubAccountName)
	assert.InDelta(t, 0.1234, focus.EffectiveCost, 1e-9)
	assert.InDelta(t, 0.1234, focus.BilledCost, 1e-9)
	assert.Equal(t, int64(200), focus.ConsumedQuantity)
	assert.Equal(t, "Tokens", focus.ConsumedUnit)
	assert.Equal(t, "Tokens", focus.PricingUnit)
	assert.Equal(t, "org-fin", focus.Tags["org_id"])
	assert.Equal(t, "prod", focus.Tags["env"])

	// 2. File destination in JSONL mode (append-only across multiple flushes).
	tmpDir := t.TempDir()
	jsonlPath := filepath.Join(tmpDir, "nested", "focus.jsonl")
	jsonlExp, err := NewFOCUSExporter(FOCUSExporterConfig{
		Format:        "jsonl",
		Destination:   "file",
		FilePath:      jsonlPath,
		BatchSize:     10,
		FlushInterval: time.Hour,
	}, logger)
	require.NoError(t, err)

	jsonlExp.Enqueue(sampleExportRecord("fj1", "org-1", "team-1", "gpt-5.4", 0.01))
	require.NoError(t, jsonlExp.Flush(context.Background()))
	jsonlExp.Enqueue(sampleExportRecord("fj2", "org-1", "team-1", "gpt-5.4", 0.02))
	require.NoError(t, jsonlExp.Shutdown(context.Background()))

	rawJSONL, err := os.ReadFile(jsonlPath) // #nosec G304 -- test temp directory file
	require.NoError(t, err)
	jLines := strings.Split(strings.TrimSpace(string(rawJSONL)), "\n")
	require.Len(t, jLines, 2)
	var decodedFOCUS FOCUSRecord
	require.NoError(t, json.Unmarshal([]byte(jLines[1]), &decodedFOCUS))
	assert.InDelta(t, 0.02, decodedFOCUS.BilledCost, 1e-9)

	// 3. File destination in CSV mode (writes header exactly once across multiple flushes).
	csvPath := filepath.Join(tmpDir, "focus.csv")
	csvExp, err := NewFOCUSExporter(FOCUSExporterConfig{
		Format:        "csv",
		Destination:   "file",
		FilePath:      csvPath,
		BatchSize:     10,
		FlushInterval: time.Hour,
	}, logger)
	require.NoError(t, err)

	csvExp.Enqueue(sampleExportRecord("fc1", "org-1", "team-1", "gpt-5.4", 0.05))
	require.NoError(t, csvExp.Flush(context.Background()))
	csvExp.Enqueue(sampleExportRecord("fc2", "org-1", "team-2", "claude-sonnet-5-5", 0.08))
	require.NoError(t, csvExp.Shutdown(context.Background()))

	rawCSV, err := os.ReadFile(csvPath) // #nosec G304 -- test temp directory file
	require.NoError(t, err)
	rows, err := csv.NewReader(bytes.NewReader(rawCSV)).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 3) // 1 header + 2 data rows
	assert.Equal(t, focusCSVHeader, rows[0])
	assert.Equal(t, "gpt-5.4", rows[1][5])
	assert.Equal(t, "0.05", rows[1][9])
	assert.Equal(t, "claude-sonnet-5-5", rows[2][5])
	assert.Equal(t, "0.08", rows[2][10])

	// 4. Webhook destination in CSV format with HMAC signature + SSRF rejection.
	var (
		mu             sync.Mutex
		gotWebhookType string
		gotWebhookSig  string
		gotWebhookBody []byte
		gotS3Auth      string
		gotS3Path      string
		gotGCSPath     string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		switch {
		case r.URL.Path == "/focus-hook":
			gotWebhookType = r.Header.Get("Content-Type")
			gotWebhookSig = r.Header.Get(ogemSignatureHeader)
			gotWebhookBody = body
		case r.Method == http.MethodPut:
			gotS3Auth = r.Header.Get("Authorization")
			gotS3Path = r.URL.Path
		case strings.HasPrefix(r.URL.Path, "/upload/storage/v1/b/"):
			gotGCSPath = r.URL.Query().Get("name")
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// SSRF blocked when AllowPrivateNetworks is false.
	_, err = NewFOCUSExporter(FOCUSExporterConfig{
		Destination: "webhook",
		WebhookURL:  srv.URL + "/focus-hook",
	}, logger)
	require.Error(t, err)

	// #nosec G101 -- synthetic test HMAC secret
	const focusSecret = "focus-hmac-secret"
	whExp, err := NewFOCUSExporter(FOCUSExporterConfig{
		Format:               "csv",
		Destination:          "webhook",
		WebhookURL:           srv.URL + "/focus-hook",
		WebhookSecret:        focusSecret,
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)
	whExp.Enqueue(sampleExportRecord("fw1", "org-1", "team-1", "gpt-5.4", 0.03))
	require.NoError(t, whExp.Shutdown(context.Background()))

	mu.Lock()
	assert.Equal(t, "text/csv", gotWebhookType)
	assert.True(t, VerifyWebhookSignature(focusSecret, gotWebhookBody, gotWebhookSig))
	assert.Contains(t, string(gotWebhookBody), "BillingPeriodStart,BillingPeriodEnd")
	mu.Unlock()

	// 5. S3 and GCS FOCUS destinations.
	s3Exp, err := NewFOCUSExporter(FOCUSExporterConfig{
		Format:      "jsonl",
		Destination: "s3",
		S3: &S3JSONLExporterConfig{
			Endpoint:             srv.URL,
			Bucket:               "finops-bucket",
			Prefix:               "focus",
			Region:               "us-east-1",
			AccessKeyID:          "AKIAFOCUS",
			SecretAccessKey:      "focus-secret-key",
			AllowPrivateNetworks: true,
		},
	}, logger)
	require.NoError(t, err)
	s3Exp.Enqueue(sampleExportRecord("fs1", "org-1", "team-1", "gpt-5.4", 0.04))
	require.NoError(t, s3Exp.Shutdown(context.Background()))

	// #nosec G101 -- synthetic test token for mock GCS server
	gcsFocusCfg := &GCSExporterConfig{
		Endpoint:             srv.URL,
		Bucket:               "finops-gcs",
		Prefix:               "focus-reports",
		Gzip:                 true,
		BearerToken:          "gcs-focus-tok",
		AllowPrivateNetworks: true,
	}
	gcsExp, err := NewFOCUSExporter(FOCUSExporterConfig{
		Format:      "csv",
		Destination: "gcs",
		GCS:         gcsFocusCfg,
	}, logger)
	require.NoError(t, err)
	gcsExp.Enqueue(sampleExportRecord("fg1", "org-1", "team-1", "gpt-5.4", 0.06))
	require.NoError(t, gcsExp.Shutdown(context.Background()))

	mu.Lock()
	assert.True(t, strings.HasPrefix(gotS3Auth, "AWS4-HMAC-SHA256 Credential=AKIAFOCUS/"))
	assert.True(t, strings.HasPrefix(gotS3Path, "/finops-bucket/focus/"))
	assert.True(t, strings.HasSuffix(gotS3Path, ".jsonl"))
	assert.True(t, strings.HasPrefix(gotGCSPath, "focus-reports/"))
	assert.True(t, strings.HasSuffix(gotGCSPath, ".csv.gz"))
	mu.Unlock()
}

func TestWebhookFanout_FilteringHMACAndIsolation(t *testing.T) {
	logger := zap.NewNop().Sugar()

	type delivery struct {
		sub    string
		sig    string
		header string
		body   []byte
		ids    []string
	}
	var (
		mu         sync.Mutex
		deliveries []delivery
		failHits   atomic.Int64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			failHits.Add(1)
			w.WriteHeader(http.StatusBadRequest) // non-retriable 400
			return
		}
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Subscriber string         `json:"subscriber"`
			Records    []ExportRecord `json:"records"`
		}
		_ = json.Unmarshal(body, &payload)
		ids := make([]string, 0, len(payload.Records))
		for _, rec := range payload.Records {
			ids = append(ids, rec.ID)
		}
		mu.Lock()
		deliveries = append(deliveries, delivery{
			sub:    r.URL.Path,
			sig:    r.Header.Get(ogemSignatureHeader),
			header: r.Header.Get("X-Tenant-Hook"),
			body:   body,
			ids:    ids,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// SSRF rejected when AllowPrivateNetworks is false.
	_, err := NewWebhookFanout(WebhookFanoutConfig{
		Subscribers: []WebhookSubscriber{{Name: "blocked", URL: srv.URL + "/sub1"}},
	}, logger)
	require.Error(t, err)

	// #nosec G101 -- synthetic test HMAC secret
	const sub1Secret = "sub1-hmac-signing-secret"
	fanout, err := NewWebhookFanout(WebhookFanoutConfig{
		Name:          "tenant_fanout",
		BatchSize:     10,
		FlushInterval: time.Hour,
		MaxRetries:    1,
		Subscribers: []WebhookSubscriber{
			{
				Name:                 "org-alpha-gpt",
				URL:                  srv.URL + "/sub1",
				Secret:               sub1Secret,
				Headers:              map[string]string{"X-Tenant-Hook": "alpha"},
				OrgIDs:               []string{"org-alpha"},
				Models:               []string{"gpt-*"},
				AllowPrivateNetworks: true,
			},
			{
				Name:                 "team-beta-all",
				URL:                  srv.URL + "/sub2",
				TeamIDs:              []string{"team-beta"},
				AllowPrivateNetworks: true,
			},
			{
				Name:                 "failing-subscriber",
				URL:                  srv.URL + "/broken",
				AllowPrivateNetworks: true,
			},
		},
	}, logger)
	require.NoError(t, err)
	assert.Equal(t, "tenant_fanout", fanout.Name())

	// Matches sub1 (org-alpha + gpt-5.4) + broken.
	assert.True(t, fanout.Enqueue(sampleExportRecord("w1", "org-alpha", "team-1", "gpt-5.4", 0.01)))
	// Does NOT match sub1 (wrong model claude-*), matches sub2 (team-beta) + broken.
	assert.True(t, fanout.Enqueue(sampleExportRecord("w2", "org-alpha", "team-beta", "claude-sonnet-5-5", 0.02)))
	// Matches sub1 AND sub2 AND broken.
	assert.True(t, fanout.Enqueue(sampleExportRecord("w3", "org-alpha", "team-beta", "gpt-5.4-mini", 0.03)))

	_ = fanout.Flush(context.Background())
	require.NoError(t, fanout.Shutdown(context.Background()))

	mu.Lock()
	var sub1Deliveries, sub2Deliveries []delivery
	for _, d := range deliveries {
		switch d.sub {
		case "/sub1":
			sub1Deliveries = append(sub1Deliveries, d)
		case "/sub2":
			sub2Deliveries = append(sub2Deliveries, d)
		}
	}
	mu.Unlock()

	require.Len(t, sub1Deliveries, 1)
	assert.Equal(t, []string{"w1", "w3"}, sub1Deliveries[0].ids)
	assert.Equal(t, "alpha", sub1Deliveries[0].header)
	assert.True(t, VerifyWebhookSignature(sub1Secret, sub1Deliveries[0].body, sub1Deliveries[0].sig))
	assert.False(t, VerifyWebhookSignature(sub1Secret, append(sub1Deliveries[0].body, 'x'), sub1Deliveries[0].sig))
	assert.False(t, VerifyWebhookSignature("wrong-secret", sub1Deliveries[0].body, sub1Deliveries[0].sig))

	require.Len(t, sub2Deliveries, 1)
	assert.Equal(t, []string{"w2", "w3"}, sub2Deliveries[0].ids)
	assert.Empty(t, sub2Deliveries[0].sig)

	assert.Equal(t, int64(1), failHits.Load(), "broken subscriber failure must not block or duplicate healthy subscribers")
	subStats := fanout.SubscriberStats()
	require.Len(t, subStats, 3)
	assert.Equal(t, int64(2), subStats[0].Exported)
	assert.Equal(t, int64(2), subStats[1].Exported)
	assert.Equal(t, int64(1), subStats[2].FailedBatches)

	agg := fanout.Stats()
	assert.Equal(t, int64(4), agg.Exported)
	assert.Equal(t, int64(1), agg.FailedBatches)
}

func TestTurnkeyObservabilityExporters(t *testing.T) {
	logger := zap.NewNop().Sugar()

	var (
		mu             sync.Mutex
		braintrustPath string
		braintrustAuth string
		braintrustBody map[string]any

		heliconePath  string
		heliconeAuth  string
		heliconeCount int
		heliconeBody  map[string]any

		posthogPath string
		posthogBody map[string]any

		phoenixPath string
		phoenixAuth string
		phoenixBody map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/project_logs/"):
			braintrustPath = r.URL.Path
			braintrustAuth = r.Header.Get("Authorization")
			_ = json.Unmarshal(body, &braintrustBody)
		case r.URL.Path == "/oai/v1/log":
			heliconePath = r.URL.Path
			heliconeAuth = r.Header.Get("Authorization")
			heliconeCount++
			_ = json.Unmarshal(body, &heliconeBody)
		case r.URL.Path == "/batch":
			posthogPath = r.URL.Path
			_ = json.Unmarshal(body, &posthogBody)
		case r.URL.Path == "/v1/traces":
			phoenixPath = r.URL.Path
			phoenixAuth = r.Header.Get("Authorization")
			_ = json.Unmarshal(body, &phoenixBody)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// SSRF rejected by default across all 4 observability sinks.
	// #nosec G101 -- synthetic test keys for mock observability servers
	_, err := NewBraintrustExporter(BraintrustConfig{Endpoint: srv.URL, APIKey: "bt-key", ProjectID: "proj-1"}, logger)
	require.Error(t, err)
	// #nosec G101 -- synthetic test keys for mock observability servers
	_, err = NewHeliconeExporter(HeliconeConfig{Endpoint: srv.URL, APIKey: "hc-key"}, logger)
	require.Error(t, err)
	// #nosec G101 -- synthetic test keys for mock observability servers
	_, err = NewPostHogExporter(PostHogConfig{Endpoint: srv.URL, APIKey: "phc-key"}, logger)
	require.Error(t, err)
	_, err = NewArizePhoenixExporter(ArizePhoenixConfig{Endpoint: srv.URL}, logger)
	require.Error(t, err)

	rec := sampleExportRecord("obs-1", "org-obs", "team-obs", "gpt-5.4", 0.042)

	// 1. Braintrust.
	// #nosec G101 -- synthetic test key
	btExp, err := NewBraintrustExporter(BraintrustConfig{
		Endpoint:             srv.URL,
		APIKey:               "bt-secret-key",
		ProjectID:            "proj-llm-prod",
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)
	assert.True(t, btExp.Enqueue(rec))
	require.NoError(t, btExp.Shutdown(context.Background()))

	// 2. Helicone.
	// #nosec G101 -- synthetic test key
	hcExp, err := NewHeliconeExporter(HeliconeConfig{
		Endpoint:             srv.URL,
		APIKey:               "hc-secret-key",
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)
	assert.True(t, hcExp.Enqueue(rec))
	assert.True(t, hcExp.Enqueue(sampleExportRecord("obs-2", "org-obs", "team-obs", "claude-sonnet-5-5", 0.05)))
	require.NoError(t, hcExp.Shutdown(context.Background()))

	// 3. PostHog.
	// #nosec G101 -- synthetic test key
	phExp, err := NewPostHogExporter(PostHogConfig{
		Endpoint:             srv.URL,
		APIKey:               "phc-secret-key",
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)
	assert.True(t, phExp.Enqueue(rec))
	require.NoError(t, phExp.Shutdown(context.Background()))

	// 4. Arize Phoenix.
	// #nosec G101 -- synthetic test key
	pxExp, err := NewArizePhoenixExporter(ArizePhoenixConfig{
		Endpoint:             srv.URL,
		APIKey:               "px-secret-key",
		ProjectName:          "ogem-gateway",
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)
	assert.True(t, pxExp.Enqueue(rec))
	require.NoError(t, pxExp.Shutdown(context.Background()))

	mu.Lock()
	defer mu.Unlock()

	// Assert Braintrust payload.
	assert.Equal(t, "/v1/project_logs/proj-llm-prod/insert", braintrustPath)
	assert.Equal(t, "Bearer bt-secret-key", braintrustAuth)
	btEvents, ok := braintrustBody["events"].([]any)
	require.True(t, ok)
	require.Len(t, btEvents, 1)
	btEv := btEvents[0].(map[string]any)
	btMetrics := btEv["metrics"].(map[string]any)
	assert.InDelta(t, 0.042, btMetrics["estimated_cost"], 1e-9)
	assert.InDelta(t, 200.0, btMetrics["tokens"], 1e-9)

	// Assert Helicone payload.
	assert.Equal(t, "/oai/v1/log", heliconePath)
	assert.Equal(t, "Bearer hc-secret-key", heliconeAuth)
	assert.Equal(t, 2, heliconeCount)
	assert.NotNil(t, heliconeBody["providerRequest"])
	assert.NotNil(t, heliconeBody["providerResponse"])
	assert.NotNil(t, heliconeBody["timing"])

	// Assert PostHog payload ($ai_generation).
	assert.Equal(t, "/batch", posthogPath)
	assert.Equal(t, "phc-secret-key", posthogBody["api_key"])
	phBatch, ok := posthogBody["batch"].([]any)
	require.True(t, ok)
	require.Len(t, phBatch, 1)
	phEv := phBatch[0].(map[string]any)
	assert.Equal(t, "$ai_generation", phEv["event"])
	assert.Equal(t, "user-42", phEv["distinct_id"])
	phProps := phEv["properties"].(map[string]any)
	assert.Equal(t, "openai", phProps["$ai_provider"])
	assert.Equal(t, "gpt-5.4", phProps["$ai_model"])
	assert.InDelta(t, 0.042, phProps["$ai_total_cost_usd"], 1e-9)

	// Assert Arize Phoenix OTLP OpenInference llm.* attributes.
	assert.Equal(t, "/v1/traces", phoenixPath)
	assert.Equal(t, "Bearer px-secret-key", phoenixAuth)
	resSpans, ok := phoenixBody["resourceSpans"].([]any)
	require.True(t, ok)
	require.Len(t, resSpans, 1)
	rs := resSpans[0].(map[string]any)
	resAttrs := rs["resource"].(map[string]any)["attributes"].([]any)
	assert.True(t, hasOTLPStringAttr(resAttrs, "openinference.project.name", "ogem-gateway"))

	scopeSpans := rs["scopeSpans"].([]any)
	spans := scopeSpans[0].(map[string]any)["spans"].([]any)
	require.Len(t, spans, 1)
	spanAttrs := spans[0].(map[string]any)["attributes"].([]any)
	assert.True(t, hasOTLPStringAttr(spanAttrs, "openinference.span.kind", "LLM"))
	assert.True(t, hasOTLPStringAttr(spanAttrs, "llm.model_name", "gpt-5.4"))
	assert.True(t, hasOTLPStringAttr(spanAttrs, "llm.provider", "openai"))
	assert.True(t, hasOTLPIntAttr(spanAttrs, "llm.token_count.prompt", "120"))
	assert.True(t, hasOTLPIntAttr(spanAttrs, "llm.token_count.completion", "80"))
	assert.True(t, hasOTLPIntAttr(spanAttrs, "llm.token_count.total", "200"))
}

func hasOTLPStringAttr(attrs []any, key, want string) bool {
	for _, raw := range attrs {
		m, ok := raw.(map[string]any)
		if !ok || m["key"] != key {
			continue
		}
		val, ok := m["value"].(map[string]any)
		if ok && val["stringValue"] == want {
			return true
		}
	}
	return false
}

func hasOTLPIntAttr(attrs []any, key, want string) bool {
	for _, raw := range attrs {
		m, ok := raw.(map[string]any)
		if !ok || m["key"] != key {
			continue
		}
		val, ok := m["value"].(map[string]any)
		if ok && val["intValue"] == want {
			return true
		}
	}
	return false
}
