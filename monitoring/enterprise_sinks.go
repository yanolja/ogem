package monitoring

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"go.uber.org/zap"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultGCSEndpoint          = "https://storage.googleapis.com"
	gcsReadWriteScope           = "https://www.googleapis.com/auth/devstorage.read_write"
	defaultBraintrustEndpoint   = "https://api.braintrust.dev"
	defaultHeliconeEndpoint     = "https://api.worker.helicone.ai"
	defaultPostHogEndpoint      = "https://us.i.posthog.com"
	defaultArizePhoenixEndpoint = "https://app.phoenix.arize.com"
	defaultArizeProjectName     = "ogem"
	ogemSignatureHeader         = "X-Ogem-Signature"
)

// ---------------------------------------------------------------------------
// Shared GCS / S3 Object Upload Helpers
// ---------------------------------------------------------------------------

type gcsTokenResolver struct {
	mu          sync.Mutex
	tokenSource oauth2.TokenSource
	credsJSON   string
}

func newGCSTokenResolver(cfg GCSExporterConfig) (*gcsTokenResolver, error) {
	if cfg.TokenSource != nil {
		return &gcsTokenResolver{tokenSource: cfg.TokenSource}, nil
	}
	if token := strings.TrimSpace(cfg.BearerToken); token != "" {
		if strings.ContainsAny(token, "\r\n") {
			return nil, errors.New("monitoring: gcs bearer_token contains invalid control characters")
		}
		return &gcsTokenResolver{
			tokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}),
		}, nil
	}
	return &gcsTokenResolver{
		credsJSON: strings.TrimSpace(cfg.CredentialsJSON),
	}, nil
}

func (r *gcsTokenResolver) token(ctx context.Context) (string, error) {
	r.mu.Lock()
	ts := r.tokenSource
	credsJSON := r.credsJSON
	r.mu.Unlock()

	if ts == nil {
		var (
			resolved oauth2.TokenSource
			err      error
		)
		if credsJSON != "" {
			creds, credErr := google.CredentialsFromJSONWithTypeAndParams(
				ctx,
				[]byte(credsJSON),
				google.ServiceAccount,
				google.CredentialsParams{Scopes: []string{gcsReadWriteScope}},
			)
			if credErr != nil {
				return "", fmt.Errorf("parse gcs service account credentials: %w", credErr)
			}
			resolved = creds.TokenSource
		} else {
			resolved, err = google.DefaultTokenSource(ctx, gcsReadWriteScope)
			if err != nil {
				return "", fmt.Errorf("resolve google default token source: %w", err)
			}
		}

		r.mu.Lock()
		if r.tokenSource == nil {
			r.tokenSource = resolved
		} else {
			resolved = r.tokenSource
		}
		r.mu.Unlock()
		ts = resolved
	}

	tok, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("obtain gcs oauth2 access token: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return "", errors.New("gcs oauth2 access token is empty")
	}
	return tok.AccessToken, nil
}

func gzipBytes(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func buildObjectName(prefix string, now time.Time, seq uint64, ext string) string {
	dateStr := now.UTC().Format("2006-01-02")
	fileName := fmt.Sprintf("%d-%d%s", now.UTC().UnixMilli(), seq, ext)
	cleanPrefix := strings.Trim(strings.TrimSpace(prefix), "/")
	if cleanPrefix == "" {
		return dateStr + "/" + fileName
	}
	return cleanPrefix + "/" + dateStr + "/" + fileName
}

func uploadGCSMedia(
	ctx context.Context,
	client *http.Client,
	resolver *gcsTokenResolver,
	endpoint string,
	bucket string,
	objectName string,
	contentType string,
	payload []byte,
	headers map[string]string,
) error {
	accessToken, err := resolver.token(ctx)
	if err != nil {
		return fmt.Errorf("gcs auth failed: %w", err)
	}

	q := url.Values{}
	q.Set("uploadType", "media")
	q.Set("name", objectName)
	targetURL := fmt.Sprintf("%s/upload/storage/v1/b/%s/o?%s", endpoint, url.PathEscape(bucket), q.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return nonRetriableExportError{err: fmt.Errorf("create gcs upload request: %w", err)}
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("gcs upload failed: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	statusErr := fmt.Errorf("gcs upload returned HTTP %d", resp.StatusCode)
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
		return nonRetriableExportError{err: statusErr}
	}
	return statusErr
}

// ---------------------------------------------------------------------------
// Google Cloud Storage (GCS) JSONL / Gzip Exporter
// ---------------------------------------------------------------------------

// GCSExporterConfig configures the batched Google Cloud Storage NDJSON/Gzip exporter.
type GCSExporterConfig struct {
	Enabled              bool               `yaml:"enabled" json:"enabled"`
	Bucket               string             `yaml:"bucket" json:"bucket"`
	Prefix               string             `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Endpoint             string             `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Gzip                 bool               `yaml:"gzip,omitempty" json:"gzip,omitempty"`
	BearerToken          string             `yaml:"bearer_token,omitempty" json:"-"`
	CredentialsJSON      string             `yaml:"credentials_json,omitempty" json:"-"`
	TokenSource          oauth2.TokenSource `yaml:"-" json:"-"`
	Headers              map[string]string  `yaml:"headers,omitempty" json:"headers,omitempty"`
	BufferSize           int                `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int                `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration      `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration      `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int                `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool               `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool               `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewGCSExporter constructs a batched async ExportSink that uploads plain or gzipped NDJSON
// batches to Google Cloud Storage via the JSON media upload API with SSRF protection.
func NewGCSExporter(cfg GCSExporterConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	bucket := strings.Trim(strings.TrimSpace(cfg.Bucket), "/")
	if bucket == "" {
		return nil, errors.New("monitoring: gcs exporter bucket is required")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultGCSEndpoint
	}
	if _, err := safenet.ValidateHTTPURL(endpoint, cfg.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("monitoring: invalid gcs endpoint: %w", err)
	}
	headers, err := validateHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}
	resolver, err := newGCSTokenResolver(cfg)
	if err != nil {
		return nil, err
	}

	client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
	var batchSeq atomic.Uint64

	sender := func(ctx context.Context, batch []ExportRecord) error {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		for _, rec := range batch {
			if encErr := enc.Encode(rec); encErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("encode gcs jsonl record: %w", encErr)}
			}
		}

		payload := buf.Bytes()
		ext := ".jsonl"
		contentType := "application/x-ndjson"
		if cfg.Gzip {
			gz, gzErr := gzipBytes(payload)
			if gzErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("gzip gcs payload: %w", gzErr)}
			}
			payload = gz
			ext = ".jsonl.gz"
			contentType = "application/gzip"
		}

		now := time.Now().UTC()
		seq := batchSeq.Add(1)
		objectName := buildObjectName(cfg.Prefix, now, seq, ext)
		return uploadGCSMedia(ctx, client, resolver, endpoint, bucket, objectName, contentType, payload, headers)
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "gcs",
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       transport.CloseIdleConnections,
	}, sender)
}

// ---------------------------------------------------------------------------
// CNCF FinOps FOCUS 1.0 Exporter
// ---------------------------------------------------------------------------

// FOCUSRecord represents a single row conforming to CNCF FinOps FOCUS 1.0 billing columns.
type FOCUSRecord struct {
	BillingPeriodStart string            `json:"BillingPeriodStart"`
	BillingPeriodEnd   string            `json:"BillingPeriodEnd"`
	ChargeCategory     string            `json:"ChargeCategory"`
	ProviderName       string            `json:"ProviderName"`
	ServiceName        string            `json:"ServiceName"`
	ResourceId         string            `json:"ResourceId"`
	ResourceName       string            `json:"ResourceName"`
	SubAccountId       string            `json:"SubAccountId"`
	SubAccountName     string            `json:"SubAccountName"`
	EffectiveCost      float64           `json:"EffectiveCost"`
	BilledCost         float64           `json:"BilledCost"`
	ConsumedQuantity   int64             `json:"ConsumedQuantity"`
	ConsumedUnit       string            `json:"ConsumedUnit"`
	PricingUnit        string            `json:"PricingUnit"`
	Tags               map[string]string `json:"Tags,omitempty"`
}

var focusCSVHeader = []string{
	"BillingPeriodStart",
	"BillingPeriodEnd",
	"ChargeCategory",
	"ProviderName",
	"ServiceName",
	"ResourceId",
	"ResourceName",
	"SubAccountId",
	"SubAccountName",
	"EffectiveCost",
	"BilledCost",
	"ConsumedQuantity",
	"ConsumedUnit",
	"PricingUnit",
	"Tags",
}

// BuildFOCUSRecord transforms an ExportRecord into a CNCF FinOps FOCUS 1.0 FOCUSRecord.
func BuildFOCUSRecord(rec ExportRecord) FOCUSRecord {
	ts := rec.Timestamp.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	periodStart := time.Date(ts.Year(), ts.Month(), 1, 0, 0, 0, 0, time.UTC)
	periodEnd := periodStart.AddDate(0, 1, 0)

	provider := strings.TrimSpace(rec.Provider)
	if provider == "" {
		provider = "unknown"
	}

	resourceID := strings.TrimSpace(rec.Model)
	if resourceID == "" {
		resourceID = strings.TrimSpace(rec.RequestedModel)
	}
	resourceName := strings.TrimSpace(rec.RequestedModel)
	if resourceName == "" {
		resourceName = resourceID
	}

	subAccountID := firstNonEmpty(rec.TeamID, rec.OrgID, rec.KeyID)
	subAccountName := firstNonEmpty(rec.KeyName, rec.TeamID, rec.OrgID)

	totalTokens := rec.TotalTokens
	if totalTokens == 0 && (rec.PromptTokens > 0 || rec.CompletionTokens > 0) {
		totalTokens = rec.PromptTokens + rec.CompletionTokens
	}

	tags := make(map[string]string)
	for k, v := range rec.Metadata {
		if strings.TrimSpace(k) != "" && v != "" {
			tags[k] = v
		}
	}
	setTagIfNonEmpty(tags, "org_id", rec.OrgID)
	setTagIfNonEmpty(tags, "team_id", rec.TeamID)
	setTagIfNonEmpty(tags, "user_id", rec.UserID)
	setTagIfNonEmpty(tags, "key_id", rec.KeyID)
	setTagIfNonEmpty(tags, "region", rec.Region)
	setTagIfNonEmpty(tags, "endpoint", rec.Endpoint)
	setTagIfNonEmpty(tags, "request_id", rec.RequestID)
	setTagIfNonEmpty(tags, "record_id", rec.ID)
	if rec.PromptTokens > 0 {
		tags["prompt_tokens"] = strconv.FormatInt(rec.PromptTokens, 10)
	}
	if rec.CompletionTokens > 0 {
		tags["completion_tokens"] = strconv.FormatInt(rec.CompletionTokens, 10)
	}
	if rec.CachedTokens > 0 {
		tags["cached_tokens"] = strconv.FormatInt(rec.CachedTokens, 10)
	}
	if rec.CacheHit {
		tags["cache_hit"] = "true"
	}
	if len(tags) == 0 {
		tags = nil
	}

	return FOCUSRecord{
		BillingPeriodStart: periodStart.Format(time.RFC3339),
		BillingPeriodEnd:   periodEnd.Format(time.RFC3339),
		ChargeCategory:     "Usage",
		ProviderName:       provider,
		ServiceName:        "LLM Inference",
		ResourceId:         resourceID,
		ResourceName:       resourceName,
		SubAccountId:       subAccountID,
		SubAccountName:     subAccountName,
		EffectiveCost:      rec.CostUSD,
		BilledCost:         rec.CostUSD,
		ConsumedQuantity:   totalTokens,
		ConsumedUnit:       "Tokens",
		PricingUnit:        "Tokens",
		Tags:               tags,
	}
}

func (f FOCUSRecord) csvRow() ([]string, error) {
	var tagsJSON string
	if len(f.Tags) > 0 {
		b, err := json.Marshal(f.Tags)
		if err != nil {
			return nil, err
		}
		tagsJSON = string(b)
	}
	return []string{
		f.BillingPeriodStart,
		f.BillingPeriodEnd,
		f.ChargeCategory,
		f.ProviderName,
		f.ServiceName,
		f.ResourceId,
		f.ResourceName,
		f.SubAccountId,
		f.SubAccountName,
		strconv.FormatFloat(f.EffectiveCost, 'f', -1, 64),
		strconv.FormatFloat(f.BilledCost, 'f', -1, 64),
		strconv.FormatInt(f.ConsumedQuantity, 10),
		f.ConsumedUnit,
		f.PricingUnit,
		tagsJSON,
	}, nil
}

func encodeFOCUSBatch(batch []ExportRecord, format string, includeCSVHeader bool) ([]byte, error) {
	var buf bytes.Buffer
	if format == "csv" {
		w := csv.NewWriter(&buf)
		if includeCSVHeader {
			if err := w.Write(focusCSVHeader); err != nil {
				return nil, err
			}
		}
		for _, rec := range batch {
			row, err := BuildFOCUSRecord(rec).csvRow()
			if err != nil {
				return nil, err
			}
			if err := w.Write(row); err != nil {
				return nil, err
			}
		}
		w.Flush()
		if err := w.Error(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	enc := json.NewEncoder(&buf)
	for _, rec := range batch {
		if err := enc.Encode(BuildFOCUSRecord(rec)); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// FOCUSExporterConfig configures the CNCF FinOps FOCUS 1.0 exporter.
type FOCUSExporterConfig struct {
	Enabled              bool                   `yaml:"enabled" json:"enabled"`
	Format               string                 `yaml:"format,omitempty" json:"format,omitempty"`           // "jsonl" (default) or "csv"
	Destination          string                 `yaml:"destination" json:"destination"`                     // "file", "webhook", "s3", or "gcs"
	FilePath             string                 `yaml:"file_path,omitempty" json:"file_path,omitempty"`     // for destination="file"
	WebhookURL           string                 `yaml:"webhook_url,omitempty" json:"webhook_url,omitempty"` // for destination="webhook"
	WebhookSecret        string                 `yaml:"webhook_secret,omitempty" json:"-"`                  // optional HMAC-SHA256 secret
	BearerToken          string                 `yaml:"bearer_token,omitempty" json:"-"`                    // optional Authorization Bearer token
	Headers              map[string]string      `yaml:"headers,omitempty" json:"headers,omitempty"`
	S3                   *S3JSONLExporterConfig `yaml:"s3,omitempty" json:"s3,omitempty"`   // for destination="s3"
	GCS                  *GCSExporterConfig     `yaml:"gcs,omitempty" json:"gcs,omitempty"` // for destination="gcs"
	BufferSize           int                    `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int                    `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration          `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration          `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int                    `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool                   `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool                   `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewFOCUSExporter creates a batched async ExportSink that emits CNCF FinOps FOCUS 1.0 records
// in JSONL or CSV format to a local append-only file, webhook endpoint, S3 bucket, or GCS bucket.
func NewFOCUSExporter(cfg FOCUSExporterConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	format := strings.ToLower(strings.TrimSpace(cfg.Format))
	if format == "" || format == "ndjson" {
		format = "jsonl"
	}
	if format != "jsonl" && format != "csv" {
		return nil, fmt.Errorf("monitoring: unsupported focus format %q (expected jsonl or csv)", cfg.Format)
	}

	dest := strings.ToLower(strings.TrimSpace(cfg.Destination))
	if dest == "" {
		return nil, errors.New("monitoring: focus exporter destination is required (file, webhook, s3, or gcs)")
	}

	contentType := "application/x-ndjson"
	fileExt := ".jsonl"
	if format == "csv" {
		contentType = "text/csv"
		fileExt = ".csv"
	}

	var (
		sender  BatchSender
		onClose func()
	)

	switch dest {
	case "file":
		cleanPath := filepath.Clean(strings.TrimSpace(cfg.FilePath))
		if cleanPath == "" || cleanPath == "." {
			return nil, errors.New("monitoring: focus file_path is required for file destination")
		}
		var fileMu sync.Mutex
		sender = func(_ context.Context, batch []ExportRecord) error {
			fileMu.Lock()
			defer fileMu.Unlock()

			if dir := filepath.Dir(cleanPath); dir != "" && dir != "." {
				if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
					return fmt.Errorf("create focus export directory: %w", mkErr)
				}
			}

			// #nosec G304 -- operator-configured FinOps FOCUS append-only export path
			f, openErr := os.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if openErr != nil {
				return fmt.Errorf("open focus export file: %w", openErr)
			}

			includeHeader := false
			if format == "csv" {
				info, statErr := f.Stat()
				if statErr != nil {
					_ = f.Close()
					return fmt.Errorf("stat focus export file: %w", statErr)
				}
				includeHeader = info.Size() == 0
			}

			payload, encErr := encodeFOCUSBatch(batch, format, includeHeader)
			if encErr != nil {
				_ = f.Close()
				return nonRetriableExportError{err: fmt.Errorf("encode focus batch: %w", encErr)}
			}

			if _, writeErr := f.Write(payload); writeErr != nil {
				_ = f.Close()
				return fmt.Errorf("write focus export file: %w", writeErr)
			}
			if closeErr := f.Close(); closeErr != nil {
				return fmt.Errorf("close focus export file: %w", closeErr)
			}
			return nil
		}

	case "webhook":
		targetURL := strings.TrimSpace(cfg.WebhookURL)
		if targetURL == "" {
			return nil, errors.New("monitoring: focus webhook_url is required for webhook destination")
		}
		if _, err := safenet.ValidateHTTPURL(targetURL, cfg.AllowPrivateNetworks); err != nil {
			return nil, fmt.Errorf("monitoring: invalid focus webhook_url: %w", err)
		}
		headers, err := validateHeaders(cfg.Headers)
		if err != nil {
			return nil, err
		}
		bearer := strings.TrimSpace(cfg.BearerToken)
		if strings.ContainsAny(bearer, "\r\n") {
			return nil, errors.New("monitoring: focus bearer_token contains invalid control characters")
		}
		client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)
		onClose = transport.CloseIdleConnections

		sender = func(ctx context.Context, batch []ExportRecord) error {
			payload, encErr := encodeFOCUSBatch(batch, format, format == "csv")
			if encErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("encode focus webhook batch: %w", encErr)}
			}
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
			if reqErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("create focus webhook request: %w", reqErr)}
			}
			req.ContentLength = int64(len(payload))
			req.Header.Set("Content-Type", contentType)
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			if cfg.WebhookSecret != "" {
				req.Header.Set(ogemSignatureHeader, ComputeWebhookSignature(cfg.WebhookSecret, payload))
			}
			for k, v := range headers {
				req.Header.Set(k, v)
			}

			// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
			resp, doErr := client.Do(req)
			if doErr != nil {
				return fmt.Errorf("focus webhook request failed: %w", doErr)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			statusErr := fmt.Errorf("focus webhook returned HTTP %d", resp.StatusCode)
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return nonRetriableExportError{err: statusErr}
			}
			return statusErr
		}

	case "s3":
		if cfg.S3 == nil {
			return nil, errors.New("monitoring: focus s3 configuration is required for s3 destination")
		}
		s3Cfg := *cfg.S3
		allowPrivate := cfg.AllowPrivateNetworks || s3Cfg.AllowPrivateNetworks
		endpoint := strings.TrimRight(strings.TrimSpace(s3Cfg.Endpoint), "/")
		if endpoint == "" {
			return nil, errors.New("monitoring: focus s3 endpoint is required")
		}
		if _, err := safenet.ValidateHTTPURL(endpoint, allowPrivate); err != nil {
			return nil, fmt.Errorf("monitoring: invalid focus s3 endpoint: %w", err)
		}
		headers, err := validateHeaders(s3Cfg.Headers)
		if err != nil {
			return nil, err
		}
		bucket := strings.Trim(strings.TrimSpace(s3Cfg.Bucket), "/")
		prefix := strings.Trim(strings.TrimSpace(s3Cfg.Prefix), "/")
		region := strings.TrimSpace(s3Cfg.Region)
		if region == "" {
			region = "us-east-1"
		}
		useSigV4 := strings.TrimSpace(s3Cfg.AccessKeyID) != "" && strings.TrimSpace(s3Cfg.SecretAccessKey) != ""
		var signer *v4.Signer
		if useSigV4 {
			signer = v4.NewSigner()
		}
		timeout := s3Cfg.Timeout
		if timeout <= 0 {
			timeout = cfg.Timeout
		}
		client, transport := newExporterHTTPClient(timeout, allowPrivate)
		onClose = transport.CloseIdleConnections
		var batchSeq atomic.Uint64

		sender = func(ctx context.Context, batch []ExportRecord) error {
			payload, encErr := encodeFOCUSBatch(batch, format, format == "csv")
			if encErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("encode focus s3 batch: %w", encErr)}
			}
			now := time.Now().UTC()
			seq := batchSeq.Add(1)

			var pathParts []string
			if bucket != "" {
				pathParts = append(pathParts, url.PathEscape(bucket))
			}
			if prefix != "" {
				for _, seg := range strings.Split(prefix, "/") {
					if seg != "" {
						pathParts = append(pathParts, url.PathEscape(seg))
					}
				}
			}
			pathParts = append(pathParts,
				now.Format("2006"),
				now.Format("01"),
				now.Format("02"),
				fmt.Sprintf("focus-%d-%d%s", now.UnixMilli(), seq, fileExt),
			)
			targetURL := endpoint + "/" + strings.Join(pathParts, "/")

			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, bytes.NewReader(payload))
			if reqErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("create focus s3 PUT request: %w", reqErr)}
			}
			req.ContentLength = int64(len(payload))
			req.Header.Set("Content-Type", contentType)
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			if s3Cfg.BearerToken != "" && !useSigV4 {
				req.Header.Set("Authorization", "Bearer "+s3Cfg.BearerToken)
			}
			if useSigV4 {
				sum := sha256.Sum256(payload)
				payloadHash := hex.EncodeToString(sum[:])
				req.Header.Set("X-Amz-Content-Sha256", payloadHash)
				creds := aws.Credentials{
					AccessKeyID:     s3Cfg.AccessKeyID,
					SecretAccessKey: s3Cfg.SecretAccessKey,
					SessionToken:    s3Cfg.SessionToken,
				}
				if signErr := signer.SignHTTP(ctx, creds, req, payloadHash, "s3", region, now); signErr != nil {
					return nonRetriableExportError{err: fmt.Errorf("sign focus s3 PUT request: %w", signErr)}
				}
			}

			// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
			resp, doErr := client.Do(req)
			if doErr != nil {
				return fmt.Errorf("focus s3 PUT failed: %w", doErr)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			statusErr := fmt.Errorf("focus s3 endpoint returned HTTP %d", resp.StatusCode)
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return nonRetriableExportError{err: statusErr}
			}
			return statusErr
		}

	case "gcs":
		if cfg.GCS == nil {
			return nil, errors.New("monitoring: focus gcs configuration is required for gcs destination")
		}
		gcsCfg := *cfg.GCS
		allowPrivate := cfg.AllowPrivateNetworks || gcsCfg.AllowPrivateNetworks
		bucket := strings.Trim(strings.TrimSpace(gcsCfg.Bucket), "/")
		if bucket == "" {
			return nil, errors.New("monitoring: focus gcs bucket is required")
		}
		endpoint := strings.TrimRight(strings.TrimSpace(gcsCfg.Endpoint), "/")
		if endpoint == "" {
			endpoint = defaultGCSEndpoint
		}
		if _, err := safenet.ValidateHTTPURL(endpoint, allowPrivate); err != nil {
			return nil, fmt.Errorf("monitoring: invalid focus gcs endpoint: %w", err)
		}
		headers, err := validateHeaders(gcsCfg.Headers)
		if err != nil {
			return nil, err
		}
		resolver, err := newGCSTokenResolver(gcsCfg)
		if err != nil {
			return nil, err
		}
		timeout := gcsCfg.Timeout
		if timeout <= 0 {
			timeout = cfg.Timeout
		}
		client, transport := newExporterHTTPClient(timeout, allowPrivate)
		onClose = transport.CloseIdleConnections
		var batchSeq atomic.Uint64

		sender = func(ctx context.Context, batch []ExportRecord) error {
			payload, encErr := encodeFOCUSBatch(batch, format, format == "csv")
			if encErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("encode focus gcs batch: %w", encErr)}
			}
			ext := fileExt
			ct := contentType
			if gcsCfg.Gzip {
				gz, gzErr := gzipBytes(payload)
				if gzErr != nil {
					return nonRetriableExportError{err: fmt.Errorf("gzip focus gcs batch: %w", gzErr)}
				}
				payload = gz
				ext += ".gz"
				ct = "application/gzip"
			}
			now := time.Now().UTC()
			seq := batchSeq.Add(1)
			objectName := buildObjectName(gcsCfg.Prefix, now, seq, ext)
			return uploadGCSMedia(ctx, client, resolver, endpoint, bucket, objectName, ct, payload, headers)
		}

	default:
		return nil, fmt.Errorf("monitoring: unsupported focus destination %q (expected file, webhook, s3, or gcs)", cfg.Destination)
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "focus_" + dest,
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       onClose,
	}, sender)
}

// ---------------------------------------------------------------------------
// Multi-Subscriber Webhook Fan-out with Tenant/Model Filtering & HMAC Signing
// ---------------------------------------------------------------------------

// ComputeWebhookSignature returns the canonical HMAC-SHA256 X-Ogem-Signature header value ("sha256=<hex>").
func ComputeWebhookSignature(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyWebhookSignature performs a constant-time HMAC-SHA256 verification against X-Ogem-Signature.
func VerifyWebhookSignature(secret string, payload []byte, signature string) bool {
	if secret == "" || signature == "" {
		return false
	}
	expected := ComputeWebhookSignature(secret, payload)
	return hmac.Equal([]byte(expected), []byte(strings.TrimSpace(signature)))
}

// WebhookSubscriber configures a single downstream webhook subscriber in a WebhookFanout.
type WebhookSubscriber struct {
	Name                 string            `yaml:"name" json:"name"`
	URL                  string            `yaml:"url" json:"url"`
	Secret               string            `yaml:"secret,omitempty" json:"-"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	OrgIDs               []string          `yaml:"org_ids,omitempty" json:"org_ids,omitempty"`
	TeamIDs              []string          `yaml:"team_ids,omitempty" json:"team_ids,omitempty"`
	Models               []string          `yaml:"models,omitempty" json:"models,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// WebhookFanoutConfig configures a multi-subscriber webhook fan-out ExportSink.
type WebhookFanoutConfig struct {
	Enabled              bool                `yaml:"enabled" json:"enabled"`
	Name                 string              `yaml:"name,omitempty" json:"name,omitempty"`
	Subscribers          []WebhookSubscriber `yaml:"subscribers" json:"subscribers"`
	BufferSize           int                 `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int                 `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration       `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration       `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int                 `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool                `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool                `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

type fanoutTarget struct {
	name     string
	orgSet   map[string]struct{}
	teamSet  map[string]struct{}
	models   []string
	exporter *BatchExporter
}

func (t *fanoutTarget) matches(rec ExportRecord) bool {
	if len(t.orgSet) > 0 {
		if _, ok := t.orgSet[rec.OrgID]; !ok {
			return false
		}
	}
	if len(t.teamSet) > 0 {
		if _, ok := t.teamSet[rec.TeamID]; !ok {
			return false
		}
	}
	if len(t.models) > 0 {
		matched := false
		for _, pattern := range t.models {
			if matchModelPattern(pattern, rec.Model) || (rec.RequestedModel != "" && matchModelPattern(pattern, rec.RequestedModel)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func matchModelPattern(pattern, model string) bool {
	if pattern == "" || model == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(model, prefix)
	}
	return pattern == model
}

// WebhookFanout implements ExportSink by independently batching and delivering filtered ExportRecords
// to multiple SSRF-hardened webhook subscribers with optional HMAC-SHA256 X-Ogem-Signature signing.
type WebhookFanout struct {
	name    string
	targets []*fanoutTarget
	closed  atomic.Bool
}

var _ ExportSink = (*WebhookFanout)(nil)

// NewWebhookFanout constructs a multi-subscriber WebhookFanout ExportSink.
func NewWebhookFanout(cfg WebhookFanoutConfig, logger *zap.SugaredLogger) (*WebhookFanout, error) {
	if len(cfg.Subscribers) == 0 {
		return nil, errors.New("monitoring: webhook fanout requires at least one subscriber")
	}

	fanoutName := strings.TrimSpace(cfg.Name)
	if fanoutName == "" {
		fanoutName = "webhook_fanout"
	}

	targets := make([]*fanoutTarget, 0, len(cfg.Subscribers))
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for _, t := range targets {
			_ = t.exporter.Shutdown(ctx)
		}
	}

	for i, sub := range cfg.Subscribers {
		subURL := strings.TrimSpace(sub.URL)
		if subURL == "" {
			cleanup()
			return nil, fmt.Errorf("monitoring: webhook subscriber %d url is required", i)
		}
		allowPrivate := cfg.AllowPrivateNetworks || sub.AllowPrivateNetworks
		if _, err := safenet.ValidateHTTPURL(subURL, allowPrivate); err != nil {
			cleanup()
			return nil, fmt.Errorf("monitoring: invalid webhook subscriber %d url: %w", i, err)
		}
		headers, err := validateHeaders(sub.Headers)
		if err != nil {
			cleanup()
			return nil, err
		}

		subName := strings.TrimSpace(sub.Name)
		if subName == "" {
			subName = fmt.Sprintf("%s_%d", fanoutName, i)
		}
		timeout := sub.Timeout
		if timeout <= 0 {
			timeout = cfg.Timeout
		}

		client, transport := newExporterHTTPClient(timeout, allowPrivate)
		secret := sub.Secret
		targetURL := subURL

		sender := func(ctx context.Context, batch []ExportRecord) error {
			bodyBytes, marshalErr := json.Marshal(map[string]any{
				"subscriber": subName,
				"count":      len(batch),
				"sent_at":    time.Now().UTC().Format(time.RFC3339Nano),
				"records":    batch,
			})
			if marshalErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("marshal webhook fanout batch: %w", marshalErr)}
			}

			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
			if reqErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("create webhook fanout request: %w", reqErr)}
			}
			req.ContentLength = int64(len(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			if secret != "" {
				req.Header.Set(ogemSignatureHeader, ComputeWebhookSignature(secret, bodyBytes))
			}
			for k, v := range headers {
				req.Header.Set(k, v)
			}

			// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
			resp, doErr := client.Do(req)
			if doErr != nil {
				return fmt.Errorf("webhook subscriber %q request failed: %w", subName, doErr)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			statusErr := fmt.Errorf("webhook subscriber %q returned HTTP %d", subName, resp.StatusCode)
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return nonRetriableExportError{err: statusErr}
			}
			return statusErr
		}

		exp, err := NewBatchExporter(BatchExporterOptions{
			Name:          subName,
			BufferSize:    cfg.BufferSize,
			BatchSize:     cfg.BatchSize,
			FlushInterval: cfg.FlushInterval,
			MaxRetries:    cfg.MaxRetries,
			DropOldest:    cfg.DropOldest,
			Logger:        logger,
			OnClose:       transport.CloseIdleConnections,
		}, sender)
		if err != nil {
			transport.CloseIdleConnections()
			cleanup()
			return nil, err
		}

		targets = append(targets, &fanoutTarget{
			name:     subName,
			orgSet:   toStringSet(sub.OrgIDs),
			teamSet:  toStringSet(sub.TeamIDs),
			models:   trimNonEmptySlice(sub.Models),
			exporter: exp,
		})
	}

	return &WebhookFanout{
		name:    fanoutName,
		targets: targets,
	}, nil
}

// Name returns the fanout sink name.
func (f *WebhookFanout) Name() string {
	if f == nil {
		return ""
	}
	return f.name
}

// Enqueue delivers record non-blockingly to every subscriber whose org/team/model filters match.
// Returns false if the fanout is shut down or if any matching subscriber dropped the record.
func (f *WebhookFanout) Enqueue(record ExportRecord) bool {
	if f == nil || f.closed.Load() {
		return false
	}
	allAccepted := true
	for _, t := range f.targets {
		if !t.matches(record) {
			continue
		}
		if !t.exporter.Enqueue(record) {
			allAccepted = false
		}
	}
	return allAccepted
}

// Flush drains all subscriber queues concurrently.
func (f *WebhookFanout) Flush(ctx context.Context) error {
	if f == nil {
		return nil
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, t := range f.targets {
		wg.Add(1)
		go func(target *fanoutTarget) {
			defer wg.Done()
			if err := target.exporter.Flush(ctx); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", target.name, err))
				mu.Unlock()
			}
		}(t)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Shutdown stops accepting new records and shuts down all subscriber exporters concurrently.
func (f *WebhookFanout) Shutdown(ctx context.Context) error {
	if f == nil {
		return nil
	}
	f.closed.Store(true)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, t := range f.targets {
		wg.Add(1)
		go func(target *fanoutTarget) {
			defer wg.Done()
			if err := target.exporter.Shutdown(ctx); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", target.name, err))
				mu.Unlock()
			}
		}(t)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Stats aggregates operational counters across all webhook subscribers.
func (f *WebhookFanout) Stats() ExporterStats {
	if f == nil {
		return ExporterStats{}
	}
	agg := ExporterStats{Name: f.name}
	for _, t := range f.targets {
		st := t.exporter.Stats()
		agg.Enqueued += st.Enqueued
		agg.Exported += st.Exported
		agg.Dropped += st.Dropped
		agg.FailedBatches += st.FailedBatches
		agg.Retries += st.Retries
		agg.BufferLen += st.BufferLen
		agg.BufferCap += st.BufferCap
		if st.LastFlushAt.After(agg.LastFlushAt) {
			agg.LastFlushAt = st.LastFlushAt
		}
		if st.LastError != "" {
			agg.LastError = st.LastError
		}
	}
	return agg
}

// SubscriberStats returns individual ExporterStats for every configured subscriber.
func (f *WebhookFanout) SubscriberStats() []ExporterStats {
	if f == nil {
		return nil
	}
	out := make([]ExporterStats, 0, len(f.targets))
	for _, t := range f.targets {
		out = append(out, t.exporter.Stats())
	}
	return out
}

// ---------------------------------------------------------------------------
// Braintrust Exporter (POST /v1/project_logs/{project_id}/insert)
// ---------------------------------------------------------------------------

// BraintrustConfig configures the batched Braintrust LLM observability exporter.
type BraintrustConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	Endpoint             string            `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	APIKey               string            `yaml:"api_key" json:"-"`
	ProjectID            string            `yaml:"project_id" json:"project_id"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	BufferSize           int               `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int               `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration     `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool              `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewBraintrustExporter constructs an SSRF-hardened batched async exporter targeting
// Braintrust's POST /v1/project_logs/{project_id}/insert endpoint.
func NewBraintrustExporter(cfg BraintrustConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("monitoring: braintrust api_key is required")
	}
	if strings.ContainsAny(apiKey, "\r\n") {
		return nil, errors.New("monitoring: braintrust api_key contains invalid control characters")
	}
	projectID := strings.TrimSpace(cfg.ProjectID)
	if projectID == "" {
		return nil, errors.New("monitoring: braintrust project_id is required")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultBraintrustEndpoint
	}
	targetURL := fmt.Sprintf("%s/v1/project_logs/%s/insert", endpoint, url.PathEscape(projectID))
	if _, err := safenet.ValidateHTTPURL(targetURL, cfg.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("monitoring: invalid braintrust endpoint: %w", err)
	}
	headers, err := validateHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)

	sender := func(ctx context.Context, batch []ExportRecord) error {
		events := make([]map[string]any, 0, len(batch))
		for _, rec := range batch {
			endTime := rec.Timestamp.UTC()
			startTime := endTime.Add(-time.Duration(rec.LatencyMs) * time.Millisecond)
			rootID := firstNonEmpty(rec.RequestID, rec.ID)

			meta := map[string]any{
				"provider":        rec.Provider,
				"model":           rec.Model,
				"requested_model": rec.RequestedModel,
				"region":          rec.Region,
				"endpoint":        rec.Endpoint,
				"status_code":     rec.StatusCode,
				"org_id":          rec.OrgID,
				"team_id":         rec.TeamID,
				"user_id":         rec.UserID,
				"key_id":          rec.KeyID,
				"cache_hit":       rec.CacheHit,
				"stream":          rec.Stream,
			}
			for k, v := range rec.Metadata {
				meta[k] = v
			}

			metrics := map[string]any{
				"start":                float64(startTime.UnixNano()) / 1e9,
				"end":                  float64(endTime.UnixNano()) / 1e9,
				"duration":             float64(rec.LatencyMs) / 1000.0,
				"prompt_tokens":        rec.PromptTokens,
				"completion_tokens":    rec.CompletionTokens,
				"tokens":               rec.TotalTokens,
				"prompt_cached_tokens": rec.CachedTokens,
				"estimated_cost":       rec.CostUSD,
			}
			if rec.TTFTMs > 0 {
				metrics["time_to_first_token"] = float64(rec.TTFTMs) / 1000.0
			}

			event := map[string]any{
				"id":           rec.ID,
				"span_id":      rec.ID,
				"root_span_id": rootID,
				"span_attributes": map[string]any{
					"name": "ogem.llm." + rec.Model,
					"type": "llm",
				},
				"metadata": meta,
				"metrics":  metrics,
			}
			if rec.ErrorMsg != "" {
				event["error"] = rec.ErrorMsg
			}
			events = append(events, event)
		}

		bodyBytes, marshalErr := json.Marshal(map[string]any{"events": events})
		if marshalErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("marshal braintrust batch: %w", marshalErr)}
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("create braintrust request: %w", reqErr)}
		}
		req.ContentLength = int64(len(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
		resp, doErr := client.Do(req)
		if doErr != nil {
			return fmt.Errorf("braintrust insert failed: %w", doErr)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		statusErr := fmt.Errorf("braintrust returned HTTP %d", resp.StatusCode)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return nonRetriableExportError{err: statusErr}
		}
		return statusErr
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "braintrust",
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       transport.CloseIdleConnections,
	}, sender)
}

// ---------------------------------------------------------------------------
// Helicone Exporter (POST /oai/v1/log)
// ---------------------------------------------------------------------------

// HeliconeConfig configures the batched Helicone async logging exporter.
type HeliconeConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	Endpoint             string            `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	APIKey               string            `yaml:"api_key" json:"-"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	BufferSize           int               `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int               `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration     `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool              `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewHeliconeExporter constructs an SSRF-hardened batched async exporter targeting
// Helicone's POST /oai/v1/log async logging endpoint.
func NewHeliconeExporter(cfg HeliconeConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("monitoring: helicone api_key is required")
	}
	if strings.ContainsAny(apiKey, "\r\n") {
		return nil, errors.New("monitoring: helicone api_key contains invalid control characters")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultHeliconeEndpoint
	}
	targetURL := endpoint + "/oai/v1/log"
	if _, err := safenet.ValidateHTTPURL(targetURL, cfg.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("monitoring: invalid helicone endpoint: %w", err)
	}
	headers, err := validateHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)

	sender := func(ctx context.Context, batch []ExportRecord) error {
		for _, rec := range batch {
			endTime := rec.Timestamp.UTC()
			startTime := endTime.Add(-time.Duration(rec.LatencyMs) * time.Millisecond)

			meta := map[string]string{}
			if rec.UserID != "" {
				meta["Helicone-User-Id"] = rec.UserID
			}
			if rec.OrgID != "" {
				meta["Helicone-Property-Org"] = rec.OrgID
			}
			if rec.TeamID != "" {
				meta["Helicone-Property-Team"] = rec.TeamID
			}
			if rec.Provider != "" {
				meta["Helicone-Property-Provider"] = rec.Provider
			}
			if rec.KeyID != "" {
				meta["Helicone-Property-Key"] = rec.KeyID
			}
			for k, v := range rec.Metadata {
				if k != "" && v != "" {
					meta["Helicone-Property-"+k] = v
				}
			}

			reqURL := rec.Endpoint
			if reqURL == "" {
				reqURL = "/v1/chat/completions"
			}
			respJSON := map[string]any{
				"id":    firstNonEmpty(rec.RequestID, rec.ID),
				"model": rec.Model,
				"usage": map[string]any{
					"prompt_tokens":     rec.PromptTokens,
					"completion_tokens": rec.CompletionTokens,
					"total_tokens":      rec.TotalTokens,
				},
			}
			if rec.ErrorMsg != "" {
				respJSON["error"] = map[string]any{"message": rec.ErrorMsg}
			}

			timing := map[string]any{
				"startTime": map[string]int64{
					"seconds":      startTime.Unix(),
					"milliseconds": int64(startTime.Nanosecond() / int(time.Millisecond)),
				},
				"endTime": map[string]int64{
					"seconds":      endTime.Unix(),
					"milliseconds": int64(endTime.Nanosecond() / int(time.Millisecond)),
				},
			}
			if rec.TTFTMs > 0 {
				timing["timeToFirstToken"] = rec.TTFTMs
			}

			payload := map[string]any{
				"providerRequest": map[string]any{
					"url":  reqURL,
					"json": map[string]any{"model": rec.Model, "stream": rec.Stream},
					"meta": meta,
				},
				"providerResponse": map[string]any{
					"json":    respJSON,
					"status":  rec.StatusCode,
					"headers": map[string]string{},
				},
				"timing": timing,
			}

			bodyBytes, marshalErr := json.Marshal(payload)
			if marshalErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("marshal helicone log record: %w", marshalErr)}
			}

			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
			if reqErr != nil {
				return nonRetriableExportError{err: fmt.Errorf("create helicone request: %w", reqErr)}
			}
			req.ContentLength = int64(len(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+apiKey)
			for k, v := range headers {
				req.Header.Set(k, v)
			}

			// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
			resp, doErr := client.Do(req)
			if doErr != nil {
				return fmt.Errorf("helicone log request failed: %w", doErr)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				continue
			}
			statusErr := fmt.Errorf("helicone returned HTTP %d", resp.StatusCode)
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return nonRetriableExportError{err: statusErr}
			}
			return statusErr
		}
		return nil
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "helicone",
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       transport.CloseIdleConnections,
	}, sender)
}

// ---------------------------------------------------------------------------
// PostHog LLM Analytics Exporter (POST /batch emitting $ai_generation)
// ---------------------------------------------------------------------------

// PostHogConfig configures the batched PostHog LLM Analytics exporter.
type PostHogConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	Endpoint             string            `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	APIKey               string            `yaml:"api_key" json:"-"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	BufferSize           int               `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int               `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration     `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool              `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewPostHogExporter constructs an SSRF-hardened batched async exporter that posts
// $ai_generation events to PostHog's POST /batch API.
func NewPostHogExporter(cfg PostHogConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("monitoring: posthog api_key is required")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultPostHogEndpoint
	}
	targetURL := endpoint + "/batch"
	if _, err := safenet.ValidateHTTPURL(targetURL, cfg.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("monitoring: invalid posthog endpoint: %w", err)
	}
	headers, err := validateHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)

	sender := func(ctx context.Context, batch []ExportRecord) error {
		events := make([]map[string]any, 0, len(batch))
		for _, rec := range batch {
			distinctID := firstNonEmpty(rec.UserID, rec.KeyID, rec.TeamID, rec.OrgID, "anonymous")
			traceID := firstNonEmpty(rec.RequestID, rec.ID)
			isError := rec.StatusCode >= 400 || rec.ErrorMsg != ""

			props := map[string]any{
				"$ai_trace_id":                traceID,
				"$ai_span_id":                 rec.ID,
				"$ai_provider":                rec.Provider,
				"$ai_model":                   rec.Model,
				"$ai_input_tokens":            rec.PromptTokens,
				"$ai_output_tokens":           rec.CompletionTokens,
				"$ai_total_tokens":            rec.TotalTokens,
				"$ai_cache_read_input_tokens": rec.CachedTokens,
				"$ai_latency":                 float64(rec.LatencyMs) / 1000.0,
				"$ai_total_cost_usd":          rec.CostUSD,
				"$ai_http_status":             rec.StatusCode,
				"$ai_is_error":                isError,
				"ogem_org_id":                 rec.OrgID,
				"ogem_team_id":                rec.TeamID,
				"ogem_key_id":                 rec.KeyID,
				"ogem_endpoint":               rec.Endpoint,
				"ogem_cache_hit":              rec.CacheHit,
				"ogem_stream":                 rec.Stream,
			}
			if rec.TTFTMs > 0 {
				props["$ai_time_to_first_token"] = float64(rec.TTFTMs) / 1000.0
			}
			if rec.ErrorMsg != "" {
				props["$ai_error"] = rec.ErrorMsg
			}
			for k, v := range rec.Metadata {
				if k != "" {
					props[k] = v
				}
			}

			events = append(events, map[string]any{
				"event":       "$ai_generation",
				"distinct_id": distinctID,
				"timestamp":   rec.Timestamp.UTC().Format(time.RFC3339Nano),
				"properties":  props,
			})
		}

		bodyBytes, marshalErr := json.Marshal(map[string]any{
			"api_key": apiKey,
			"batch":   events,
		})
		if marshalErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("marshal posthog batch: %w", marshalErr)}
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("create posthog request: %w", reqErr)}
		}
		req.ContentLength = int64(len(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
		resp, doErr := client.Do(req)
		if doErr != nil {
			return fmt.Errorf("posthog batch request failed: %w", doErr)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		statusErr := fmt.Errorf("posthog returned HTTP %d", resp.StatusCode)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return nonRetriableExportError{err: statusErr}
		}
		return statusErr
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "posthog",
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       transport.CloseIdleConnections,
	}, sender)
}

// ---------------------------------------------------------------------------
// Arize Phoenix Exporter (POST /v1/traces OTLP JSON with OpenInference llm.*)
// ---------------------------------------------------------------------------

// ArizePhoenixConfig configures the batched Arize Phoenix OpenInference OTLP exporter.
type ArizePhoenixConfig struct {
	Enabled              bool              `yaml:"enabled" json:"enabled"`
	Endpoint             string            `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	APIKey               string            `yaml:"api_key,omitempty" json:"-"`
	ProjectName          string            `yaml:"project_name,omitempty" json:"project_name,omitempty"`
	Headers              map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	BufferSize           int               `yaml:"buffer_size,omitempty" json:"buffer_size,omitempty"`
	BatchSize            int               `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	FlushInterval        time.Duration     `yaml:"flush_interval,omitempty" json:"flush_interval,omitempty"`
	Timeout              time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries           int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	DropOldest           bool              `yaml:"drop_oldest,omitempty" json:"drop_oldest,omitempty"`
	AllowPrivateNetworks bool              `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
}

// NewArizePhoenixExporter constructs an SSRF-hardened batched async exporter that sends
// OTLP JSON trace payloads annotated with OpenInference llm.* attributes to POST /v1/traces.
func NewArizePhoenixExporter(cfg ArizePhoenixConfig, logger *zap.SugaredLogger) (*BatchExporter, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if strings.ContainsAny(apiKey, "\r\n") {
		return nil, errors.New("monitoring: arize phoenix api_key contains invalid control characters")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultArizePhoenixEndpoint
	}
	targetURL := endpoint
	if !strings.HasSuffix(targetURL, "/v1/traces") {
		targetURL = endpoint + "/v1/traces"
	}
	if _, err := safenet.ValidateHTTPURL(targetURL, cfg.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("monitoring: invalid arize phoenix endpoint: %w", err)
	}
	headers, err := validateHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}

	projectName := strings.TrimSpace(cfg.ProjectName)
	if projectName == "" {
		projectName = defaultArizeProjectName
	}

	client, transport := newExporterHTTPClient(cfg.Timeout, cfg.AllowPrivateNetworks)

	sender := func(ctx context.Context, batch []ExportRecord) error {
		bodyBytes, marshalErr := buildOpenInferenceOTLPPayload(batch, projectName)
		if marshalErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("marshal arize phoenix OTLP payload: %w", marshalErr)}
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			return nonRetriableExportError{err: fmt.Errorf("create arize phoenix request: %w", reqErr)}
		}
		req.ContentLength = int64(len(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		// #nosec G704 -- URL validated with safenet.ValidateHTTPURL and dialed through safenet.SafeTransport
		resp, doErr := client.Do(req)
		if doErr != nil {
			return fmt.Errorf("arize phoenix OTLP export failed: %w", doErr)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		statusErr := fmt.Errorf("arize phoenix returned HTTP %d", resp.StatusCode)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return nonRetriableExportError{err: statusErr}
		}
		return statusErr
	}

	return NewBatchExporter(BatchExporterOptions{
		Name:          "arize_phoenix",
		BufferSize:    cfg.BufferSize,
		BatchSize:     cfg.BatchSize,
		FlushInterval: cfg.FlushInterval,
		MaxRetries:    cfg.MaxRetries,
		DropOldest:    cfg.DropOldest,
		Logger:        logger,
		OnClose:       transport.CloseIdleConnections,
	}, sender)
}

func buildOpenInferenceOTLPPayload(batch []ExportRecord, projectName string) ([]byte, error) {
	spans := make([]map[string]any, 0, len(batch))
	for _, rec := range batch {
		end := rec.Timestamp.UTC()
		start := end.Add(-time.Duration(rec.LatencyMs) * time.Millisecond)
		traceHash := sha256.Sum256([]byte(rec.ID + ":" + rec.RequestID))
		traceIDHex := hex.EncodeToString(traceHash[:16])
		spanIDHex := hex.EncodeToString(traceHash[16:24])

		attrs := []map[string]any{
			otlpStringAttr("openinference.span.kind", "LLM"),
			otlpStringAttr("llm.model_name", rec.Model),
			otlpStringAttr("llm.provider", rec.Provider),
			otlpStringAttr("llm.system", rec.Provider),
			otlpIntAttr("llm.token_count.prompt", rec.PromptTokens),
			otlpIntAttr("llm.token_count.completion", rec.CompletionTokens),
			otlpIntAttr("llm.token_count.total", rec.TotalTokens),
			otlpDoubleAttr("llm.cost.total", rec.CostUSD),
			otlpIntAttr("http.status_code", int64(rec.StatusCode)),
			otlpStringAttr("ogem.org_id", rec.OrgID),
			otlpStringAttr("ogem.team_id", rec.TeamID),
			otlpStringAttr("ogem.user_id", rec.UserID),
			otlpStringAttr("ogem.key_id", rec.KeyID),
			otlpStringAttr("ogem.endpoint", rec.Endpoint),
			otlpBoolAttr("ogem.cache_hit", rec.CacheHit),
			otlpBoolAttr("ogem.stream", rec.Stream),
		}
		if rec.CachedTokens > 0 {
			attrs = append(attrs, otlpIntAttr("llm.token_count.prompt_details.cache_read", rec.CachedTokens))
		}
		if rec.TTFTMs > 0 {
			attrs = append(attrs, otlpIntAttr("llm.latency.ttft_ms", rec.TTFTMs))
		}

		status := map[string]any{"code": 1}
		if rec.StatusCode >= 400 || rec.ErrorMsg != "" {
			status = map[string]any{
				"code":    2,
				"message": rec.ErrorMsg,
			}
		}

		spans = append(spans, map[string]any{
			"traceId":           traceIDHex,
			"spanId":            spanIDHex,
			"name":              "llm." + rec.Model,
			"kind":              3, // SPAN_KIND_CLIENT
			"startTimeUnixNano": strconv.FormatInt(start.UnixNano(), 10),
			"endTimeUnixNano":   strconv.FormatInt(end.UnixNano(), 10),
			"attributes":        attrs,
			"status":            status,
		})
	}

	payload := map[string]any{
		"resourceSpans": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						otlpStringAttr("service.name", "ogem"),
						otlpStringAttr("openinference.project.name", projectName),
					},
				},
				"scopeSpans": []map[string]any{
					{
						"scope": map[string]any{"name": "ogem.monitoring.openinference"},
						"spans": spans,
					},
				},
			},
		},
	}
	return json.Marshal(payload)
}

func otlpBoolAttr(key string, val bool) map[string]any {
	return map[string]any{"key": key, "value": map[string]any{"boolValue": val}}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func setTagIfNonEmpty(tags map[string]string, key, value string) {
	if strings.TrimSpace(value) != "" {
		tags[key] = value
	}
}

func toStringSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

func trimNonEmptySlice(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
