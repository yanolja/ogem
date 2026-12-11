package monitoring

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestBatchExporter_RingBufferNonBlockingDropAndConcurrency(t *testing.T) {
	gate := make(chan struct{})
	var exported atomic.Int64

	exp, err := NewBatchExporter(BatchExporterOptions{
		Name:          "ring_test",
		BufferSize:    4,
		BatchSize:     4,
		FlushInterval: time.Hour, // Manual flush control
		MaxRetries:    0,
	}, func(ctx context.Context, batch []ExportRecord) error {
		<-gate
		exported.Add(int64(len(batch)))
		return nil
	})
	require.NoError(t, err)

	// Fill buffer beyond capacity without blocking; excess records must be dropped immediately.
	accepted := 0
	dropped := 0
	for i := 0; i < 12; i++ {
		ok := exp.Enqueue(ExportRecord{
			Provider:   "openai",
			Model:      "gpt-5.4",
			StatusCode: 200,
			CostUSD:    0.01,
		})
		if ok {
			accepted++
		} else {
			dropped++
		}
	}
	assert.GreaterOrEqual(t, accepted, 4)
	assert.Greater(t, dropped, 0)

	close(gate)
	require.NoError(t, exp.Shutdown(context.Background()))

	stats := exp.Stats()
	assert.Equal(t, int64(accepted), stats.Enqueued)
	assert.Equal(t, int64(accepted), stats.Exported)
	assert.Equal(t, int64(dropped), stats.Dropped)
	assert.Equal(t, 0, stats.BufferLen)

	// Enqueue after shutdown returns false and increments Dropped.
	assert.False(t, exp.Enqueue(ExportRecord{Provider: "openai", Model: "gpt-5.4"}))
	assert.Equal(t, int64(dropped+1), exp.Stats().Dropped)
}

func TestLangfuseExporter_IngestionAndOTLPModes(t *testing.T) {
	logger := zap.NewNop().Sugar()
	var (
		mu             sync.Mutex
		ingestionPaths []string
		authHeaders    []string
		ingestionBody  map[string]any
		otlpBody       map[string]any
		attempts       atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		ingestionPaths = append(ingestionPaths, r.URL.Path)
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/public/ingestion":
			// Return 503 on first attempt to verify retry/backoff.
			if attempts.Add(1) == 1 {
				mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.Unmarshal(body, &ingestionBody)
		case "/api/public/otel/v1/traces":
			_ = json.Unmarshal(body, &otlpBody)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// 1. Ingestion mode.
	// #nosec G101 -- synthetic test keys for mock Langfuse server
	expIng, err := NewLangfuseExporter(LangfuseExporterConfig{
		Enabled:              true,
		Endpoint:             srv.URL,
		PublicKey:            "pk-lf-test",
		SecretKey:            "sk-lf-test",
		BatchSize:            2,
		FlushInterval:        time.Second,
		MaxRetries:           2,
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)

	assert.True(t, expIng.Enqueue(ExportRecord{
		ID:               "r1",
		RequestID:        "req-1",
		Provider:         "openai",
		Model:            "gpt-5.4",
		Endpoint:         "/v1/chat/completions",
		StatusCode:       200,
		LatencyMs:        150,
		TTFTMs:           40,
		PromptTokens:     100,
		CompletionTokens: 50,
		TotalTokens:      150,
		CostUSD:          0.02,
		UserID:           "alice",
	}))
	require.NoError(t, expIng.Flush(context.Background()))
	require.NoError(t, expIng.Shutdown(context.Background()))

	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-test:sk-lf-test"))
	mu.Lock()
	assert.Contains(t, authHeaders, expectedAuth)
	batchEvents, ok := ingestionBody["batch"].([]any)
	require.True(t, ok)
	assert.Len(t, batchEvents, 2) // trace-create + generation-create
	mu.Unlock()
	assert.Equal(t, int64(1), expIng.Stats().Exported)
	assert.Equal(t, int64(1), expIng.Stats().Retries)

	// 2. OTLP mode.
	// #nosec G101 -- synthetic test keys for mock Langfuse server
	expOTLP, err := NewLangfuseExporter(LangfuseExporterConfig{
		Enabled:              true,
		Endpoint:             srv.URL,
		PublicKey:            "pk-lf-test",
		SecretKey:            "sk-lf-test",
		Mode:                 "otlp",
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)

	assert.True(t, expOTLP.Enqueue(ExportRecord{
		ID:           "r2",
		Provider:     "anthropic",
		Model:        "claude-sonnet-5-5",
		StatusCode:   200,
		PromptTokens: 20,
		TotalTokens:  30,
		CostUSD:      0.01,
	}))
	require.NoError(t, expOTLP.Shutdown(context.Background()))

	mu.Lock()
	assert.NotEmpty(t, otlpBody["resourceSpans"])
	mu.Unlock()

	// 3. SSRF rejection when AllowPrivateNetworks is false.
	_, err = NewLangfuseExporter(LangfuseExporterConfig{
		Enabled:   true,
		Endpoint:  "http://127.0.0.1:8080",
		PublicKey: "pk",
		SecretKey: "sk",
	}, logger)
	require.Error(t, err)
}

func TestClickHouseExporter_JSONEachRowAndIdentifierValidation(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Reject SQL injection attempts in database/table identifiers.
	_, err := NewClickHouseExporter(ClickHouseExporterConfig{
		Enabled:              true,
		Endpoint:             "http://127.0.0.1:8123",
		Table:                "logs; DROP TABLE users",
		AllowPrivateNetworks: true,
	}, logger)
	require.Error(t, err)

	var (
		mu       sync.Mutex
		gotQuery string
		gotUser  string
		gotKey   string
		gotBody  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotQuery = r.URL.Query().Get("query")
		gotUser = r.Header.Get("X-ClickHouse-User")
		gotKey = r.Header.Get("X-ClickHouse-Key")
		gotBody = string(body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	exp, err := NewClickHouseExporter(ClickHouseExporterConfig{
		Enabled:              true,
		Endpoint:             srv.URL,
		Database:             "analytics",
		Table:                "ogem_spend_logs",
		Username:             "ogem",
		Password:             "ch-pass",
		AllowPrivateNetworks: true,
	}, logger)
	require.NoError(t, err)

	exp.Enqueue(ExportRecord{ID: "ch1", Provider: "openai", Model: "gpt-5.4", CostUSD: 0.05, CacheHit: true})
	exp.Enqueue(ExportRecord{ID: "ch2", Provider: "anthropic", Model: "claude-sonnet-5-5", CostUSD: 0.12, Stream: true})
	require.NoError(t, exp.Shutdown(context.Background()))

	mu.Lock()
	assert.Equal(t, "INSERT INTO analytics.ogem_spend_logs FORMAT JSONEachRow", gotQuery)
	assert.Equal(t, "ogem", gotUser)
	assert.Equal(t, "ch-pass", gotKey)
	lines := strings.Split(strings.TrimSpace(gotBody), "\n")
	require.Len(t, lines, 2)
	var row map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &row))
	assert.Equal(t, "ch1", row["id"])
	assert.Equal(t, float64(1), row["cache_hit"])
	mu.Unlock()
}

func TestS3JSONLExporter_HTTPPutSigV4AndManagerWiring(t *testing.T) {
	logger := zap.NewNop().Sugar()

	var (
		mu      sync.Mutex
		gotPath string
		gotAuth string
		gotHash string
		gotBody string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotHash = r.Header.Get("X-Amz-Content-Sha256")
		gotBody = string(body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mgr, err := NewMonitoringManager(&MonitoringConfig{
		Enabled: true,
		S3JSONL: &S3JSONLExporterConfig{
			Enabled:              true,
			Endpoint:             srv.URL,
			Bucket:               "ogem-logs",
			Prefix:               "spend/prod",
			Region:               "us-east-1",
			AccessKeyID:          "test-access-key-id",
			SecretAccessKey:      "test-secret-access-key-value",
			BatchSize:            5,
			FlushInterval:        time.Second,
			AllowPrivateNetworks: true,
		},
	}, logger)
	require.NoError(t, err)

	require.NoError(t, mgr.RecordRequestMetrics(&RequestMetrics{
		Provider:     "openai",
		Model:        "gpt-5.4",
		Endpoint:     "/v1/chat/completions",
		Method:       http.MethodPost,
		StatusCode:   200,
		Duration:     90 * time.Millisecond,
		InputTokens:  40,
		OutputTokens: 20,
		TotalTokens:  60,
		Cost:         0.004,
		TeamID:       "team-1",
	}))
	require.NoError(t, mgr.Shutdown(context.Background()))

	mu.Lock()
	assert.True(t, strings.HasPrefix(gotPath, "/ogem-logs/spend/prod/"))
	assert.True(t, strings.HasSuffix(gotPath, ".jsonl"))
	assert.True(t, strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=test-access-key-id/"))
	assert.Len(t, gotHash, 64)
	lines := strings.Split(strings.TrimSpace(gotBody), "\n")
	require.Len(t, lines, 1)
	var rec ExportRecord
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &rec))
	assert.Equal(t, "gpt-5.4", rec.Model)
	assert.Equal(t, int64(60), rec.TotalTokens)
	mu.Unlock()
}
