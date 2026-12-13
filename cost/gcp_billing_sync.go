package cost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/utils/safenet"
)

const (
	// DefaultGCPBillingServiceID is the Google Cloud Billing Catalog service ID for Vertex AI.
	DefaultGCPBillingServiceID = "C7E2-9256-1C43"

	// DefaultGCPBillingBaseURL is the base URL for the Google Cloud Billing API.
	DefaultGCPBillingBaseURL = "https://cloudbilling.googleapis.com"

	// DefaultGCPBillingSyncInterval is the default polling interval between live GCP billing refreshes.
	DefaultGCPBillingSyncInterval = 6 * time.Hour

	// DefaultGCPBillingSyncTimeout is the default HTTP request timeout for GCP billing API calls.
	DefaultGCPBillingSyncTimeout = 30 * time.Second

	// DefaultGCPBillingFallbackRegionalMultiplier is the fallback Vertex regional surcharge multiplier.
	DefaultGCPBillingFallbackRegionalMultiplier = 1.10

	// GCPBillingModeRatio derives live per-model and median Regional/Global multipliers from
	// Cloud Billing Catalog v1 while preserving Ogem's base/promotional Global rates.
	GCPBillingModeRatio = "ratio"

	// GCPBillingModeCatalog publishes both live multipliers and exact Global/Regional public
	// list prices from Cloud Billing Catalog v1.
	GCPBillingModeCatalog = "catalog"

	// GCPBillingModeAccount combines Catalog v1 SKU metadata with customer-specific effective
	// prices (including active promos and enterprise discounts) from Cloud Billing Pricing API v1beta.
	GCPBillingModeAccount = "account"

	// gcpSKUEmDashSep is the Unicode U+2014 separator used in GCP Claude-on-Vertex SKU descriptions.
	gcpSKUEmDashSep = "\u2014"

	gcpBillingPageSize         = 5000
	maxGCPBillingPages         = 50
	maxGCPBillingResponseBytes = 64 << 20 // 64 MiB per page
	maxGCPBillingRedirects     = 3
	gcpAccountFetchConcurrency = 8
)

var (
	// ErrInvalidGCPBillingConfig indicates an invalid GCP Cloud Billing sync configuration.
	ErrInvalidGCPBillingConfig = errors.New("invalid GCP billing sync configuration")

	// ErrGCPBillingNoPairedSKUs indicates the GCP billing response yielded no usable Vertex SKUs.
	ErrGCPBillingNoPairedSKUs = errors.New("GCP billing sync found no usable Vertex AI SKUs")
)

// GCPBillingSyncConfig configures live synchronization against the GCP Cloud Billing Catalog v1
// and Pricing v1beta APIs to keep Vertex AI regional multipliers and SKU prices up to date.
type GCPBillingSyncConfig struct {
	Enabled                    bool          `yaml:"enabled" json:"enabled"`
	Mode                       string        `yaml:"mode,omitempty" json:"mode,omitempty"`
	ServiceID                  string        `yaml:"service_id,omitempty" json:"service_id,omitempty"`
	BillingAccount             string        `yaml:"billing_account,omitempty" json:"billing_account,omitempty"`
	QuotaProject               string        `yaml:"quota_project,omitempty" json:"quota_project,omitempty"`
	APIKey                     string        `yaml:"-" json:"-"`
	BaseURL                    string        `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	Interval                   time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	Timeout                    time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	AllowPrivateNetworks       bool          `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	FallbackRegionalMultiplier float64       `yaml:"fallback_regional_multiplier,omitempty" json:"fallback_regional_multiplier,omitempty"`
}

// DefaultGCPBillingSyncConfig returns safe production defaults for GCP Cloud Billing sync.
func DefaultGCPBillingSyncConfig() GCPBillingSyncConfig {
	return GCPBillingSyncConfig{
		Enabled:                    false,
		Mode:                       GCPBillingModeRatio,
		ServiceID:                  DefaultGCPBillingServiceID,
		BaseURL:                    DefaultGCPBillingBaseURL,
		Interval:                   DefaultGCPBillingSyncInterval,
		Timeout:                    DefaultGCPBillingSyncTimeout,
		AllowPrivateNetworks:       false,
		FallbackRegionalMultiplier: DefaultGCPBillingFallbackRegionalMultiplier,
	}
}

// GCPBillingSyncStatus reports the current synchronization state for admin/health inspection.
type GCPBillingSyncStatus struct {
	Enabled                   bool               `json:"enabled"`
	Mode                      string             `json:"mode"`
	ServiceID                 string             `json:"service_id"`
	BillingAccountConfigured  bool               `json:"billing_account_configured"`
	LastSyncTime              time.Time          `json:"last_sync_time,omitempty"`
	LastAttemptTime           time.Time          `json:"last_attempt_time,omitempty"`
	PairedModels              int                `json:"paired_models"`
	DerivedRegionalMultiplier float64            `json:"derived_regional_multiplier"`
	ModelMultipliers          map[string]float64 `json:"model_multipliers,omitempty"`
	RegionalPricingOverrides  int                `json:"regional_pricing_overrides"`
	LastError                 string             `json:"last_error,omitempty"`
	SyncCount                 int64              `json:"sync_count"`
	Running                   bool               `json:"running"`
}

// GCPBillingSyncOption customizes GCPBillingSyncer construction (primarily for testing).
type GCPBillingSyncOption func(*gcpBillingSyncOptions)

type gcpBillingSyncOptions struct {
	tokenSource oauth2.TokenSource
	httpClient  *http.Client
}

// WithGCPTokenSource injects a custom OAuth2 TokenSource instead of Application Default Credentials.
func WithGCPTokenSource(ts oauth2.TokenSource) GCPBillingSyncOption {
	return func(o *gcpBillingSyncOptions) {
		o.tokenSource = ts
	}
}

// WithGCPHTTPClient injects a custom HTTP client for GCP billing API calls.
func WithGCPHTTPClient(client *http.Client) GCPBillingSyncOption {
	return func(o *gcpBillingSyncOptions) {
		o.httpClient = client
	}
}

// GCPBillingSyncer periodically fetches live Vertex AI Global and Regional SKU pricing
// from Google Cloud Billing APIs and publishes immutable lock-free pricing snapshots.
type GCPBillingSyncer struct {
	cfg        GCPBillingSyncConfig
	httpClient *http.Client

	tokenMu     sync.Mutex
	tokenSource oauth2.TokenSource

	syncMu sync.Mutex // serializes SyncNow executions

	mu                        sync.RWMutex
	lastSyncTime              time.Time
	lastAttemptTime           time.Time
	pairedModels              int
	derivedRegionalMultiplier float64
	modelMultipliers          map[string]float64
	regionalPricingOverrides  int
	lastError                 string
	syncCount                 int64

	loopMu sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func validateGCPResourceSegment(name, val string) error {
	if val == "" {
		return fmt.Errorf("%w: %s must not be empty", ErrInvalidGCPBillingConfig, name)
	}
	if strings.ContainsAny(val, "/?#\\ \t\r\n") {
		return fmt.Errorf("%w: %s contains invalid characters", ErrInvalidGCPBillingConfig, name)
	}
	return nil
}

// NewGCPBillingSyncer validates cfg, applies safe defaults, and creates a GCPBillingSyncer.
func NewGCPBillingSyncer(cfg GCPBillingSyncConfig, opts ...GCPBillingSyncOption) (*GCPBillingSyncer, error) {
	norm := cfg

	norm.BillingAccount = strings.TrimSpace(norm.BillingAccount)
	norm.BillingAccount = strings.TrimPrefix(norm.BillingAccount, "billingAccounts/")
	if norm.BillingAccount != "" {
		if err := validateGCPResourceSegment("billing_account", norm.BillingAccount); err != nil {
			return nil, err
		}
	}

	norm.Mode = strings.ToLower(strings.TrimSpace(norm.Mode))
	if norm.Mode == "" {
		if norm.BillingAccount != "" {
			norm.Mode = GCPBillingModeAccount
		} else {
			norm.Mode = GCPBillingModeRatio
		}
	}
	switch norm.Mode {
	case GCPBillingModeRatio, GCPBillingModeCatalog:
	case GCPBillingModeAccount:
		if norm.BillingAccount == "" {
			return nil, fmt.Errorf("%w: billing_account is required when mode is %q", ErrInvalidGCPBillingConfig, GCPBillingModeAccount)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q (expected ratio, catalog, or account)", ErrInvalidGCPBillingConfig, norm.Mode)
	}

	norm.ServiceID = strings.TrimSpace(norm.ServiceID)
	norm.ServiceID = strings.TrimPrefix(norm.ServiceID, "services/")
	if norm.ServiceID == "" {
		norm.ServiceID = DefaultGCPBillingServiceID
	}
	if err := validateGCPResourceSegment("service_id", norm.ServiceID); err != nil {
		return nil, err
	}

	norm.QuotaProject = strings.TrimSpace(norm.QuotaProject)
	if strings.ContainsAny(norm.QuotaProject, "\r\n") {
		return nil, fmt.Errorf("%w: quota_project contains invalid control characters", ErrInvalidGCPBillingConfig)
	}
	norm.APIKey = strings.TrimSpace(norm.APIKey)
	if strings.ContainsAny(norm.APIKey, "\r\n") {
		return nil, fmt.Errorf("%w: api_key contains invalid control characters", ErrInvalidGCPBillingConfig)
	}

	norm.BaseURL = strings.TrimRight(strings.TrimSpace(norm.BaseURL), "/")
	if norm.BaseURL == "" {
		norm.BaseURL = DefaultGCPBillingBaseURL
	}
	if _, err := safenet.ValidateHTTPURL(norm.BaseURL, norm.AllowPrivateNetworks); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBlockedRemoteURL, err)
	}

	if norm.Interval <= 0 {
		norm.Interval = DefaultGCPBillingSyncInterval
	}
	if norm.Timeout <= 0 {
		norm.Timeout = DefaultGCPBillingSyncTimeout
	}
	if norm.FallbackRegionalMultiplier == 0 {
		norm.FallbackRegionalMultiplier = DefaultGCPBillingFallbackRegionalMultiplier
	}
	if !isValidRegionalMultiplier(norm.FallbackRegionalMultiplier) {
		return nil, fmt.Errorf(
			"%w: fallback_regional_multiplier %v must be within [%.1f, %.1f]",
			ErrInvalidGCPBillingConfig, norm.FallbackRegionalMultiplier, minValidRegionalMultiplier, maxValidRegionalMultiplier,
		)
	}

	var sOpts gcpBillingSyncOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&sOpts)
		}
	}

	httpClient := sOpts.httpClient
	if httpClient == nil {
		transport := safenet.SafeTransport(norm.AllowPrivateNetworks)
		transport.MaxIdleConns = 32
		transport.MaxIdleConnsPerHost = 16
		transport.ResponseHeaderTimeout = norm.Timeout
		if norm.AllowPrivateNetworks {
			transport.Proxy = http.ProxyFromEnvironment
		} else {
			transport.Proxy = nil
		}
		httpClient = safenet.SafeHTTPClient(
			norm.Timeout,
			norm.AllowPrivateNetworks,
			safenet.WithMaxRedirects(maxGCPBillingRedirects),
			safenet.WithRejectCrossOriginRedirects(true),
			safenet.WithTransport(transport),
		)
	}

	return &GCPBillingSyncer{
		cfg:                       norm,
		httpClient:                httpClient,
		tokenSource:               sOpts.tokenSource,
		derivedRegionalMultiplier: norm.FallbackRegionalMultiplier,
	}, nil
}

// SyncNow fetches live Vertex AI SKU pricing from GCP Cloud Billing and atomically publishes
// updated regional multipliers and (in catalog/account mode) exact pricing overrides.
// Previously synced data is preserved if the fetch or parse fails.
func (s *GCPBillingSyncer) SyncNow(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("GCP billing syncer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	attemptAt := time.Now().UTC()

	catalogSKUs, err := s.fetchCatalogSKUs(ctx)
	if err != nil {
		s.recordError(attemptAt, err)
		return err
	}

	var accountPrices map[string]gcpAccountSKUPrice
	if s.cfg.Mode == GCPBillingModeAccount {
		matchedSKUIDs := collectMatchedVertexSKUIDs(catalogSKUs)
		if len(matchedSKUIDs) == 0 {
			s.recordError(attemptAt, ErrGCPBillingNoPairedSKUs)
			return ErrGCPBillingNoPairedSKUs
		}
		accountPrices, err = s.fetchAccountPricesForSKUs(ctx, matchedSKUIDs)
		if err != nil {
			s.recordError(attemptAt, err)
			return err
		}
	}

	snap, summary, err := buildVertexRegionalSnapshot(s.cfg.Mode, s.cfg.FallbackRegionalMultiplier, catalogSKUs, accountPrices)
	if err != nil {
		s.recordError(attemptAt, err)
		return err
	}

	swapVertexRegionalPricing(snap)

	multipliersCopy := make(map[string]float64, len(snap.modelMultipliers))
	for k, v := range snap.modelMultipliers {
		multipliersCopy[k] = v
	}

	derived := snap.defaultMultiplier
	if !isValidRegionalMultiplier(derived) {
		derived = snap.fallbackMultiplier
	}

	s.mu.Lock()
	s.lastAttemptTime = attemptAt
	s.lastSyncTime = attemptAt
	s.pairedModels = summary.pairedModels
	s.derivedRegionalMultiplier = derived
	s.modelMultipliers = multipliersCopy
	s.regionalPricingOverrides = len(snap.regionalOverrides)
	s.lastError = ""
	s.syncCount++
	s.mu.Unlock()

	return nil
}

// Start launches the non-blocking background refresh loop when Enabled is true.
// Safe to call multiple times (idempotent).
func (s *GCPBillingSyncer) Start(ctx context.Context) {
	if s == nil || !s.cfg.Enabled {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.loopMu.Lock()
	if s.cancel != nil {
		s.loopMu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.cancel = cancel
	s.done = done
	s.loopMu.Unlock()

	go func() {
		defer close(done)
		_ = s.SyncNow(loopCtx)

		ticker := time.NewTicker(s.cfg.Interval)
		defer ticker.Stop()

		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				_ = s.SyncNow(loopCtx)
			}
		}
	}()
}

// Stop gracefully terminates any running background sync loop and waits for exit.
// Safe to call multiple times or when Start was never called.
func (s *GCPBillingSyncer) Stop() {
	if s == nil {
		return
	}
	s.loopMu.Lock()
	cancel := s.cancel
	done := s.done
	s.cancel = nil
	s.done = nil
	s.loopMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// Status returns a concurrency-safe snapshot of the syncer's latest state.
func (s *GCPBillingSyncer) Status() GCPBillingSyncStatus {
	if s == nil {
		return GCPBillingSyncStatus{}
	}
	s.loopMu.Lock()
	running := s.cancel != nil
	s.loopMu.Unlock()

	s.mu.RLock()
	var multipliersCopy map[string]float64
	if len(s.modelMultipliers) > 0 {
		multipliersCopy = make(map[string]float64, len(s.modelMultipliers))
		for k, v := range s.modelMultipliers {
			multipliersCopy[k] = v
		}
	}
	st := GCPBillingSyncStatus{
		Enabled:                   s.cfg.Enabled,
		Mode:                      s.cfg.Mode,
		ServiceID:                 s.cfg.ServiceID,
		BillingAccountConfigured:  s.cfg.BillingAccount != "",
		LastSyncTime:              s.lastSyncTime,
		LastAttemptTime:           s.lastAttemptTime,
		PairedModels:              s.pairedModels,
		DerivedRegionalMultiplier: s.derivedRegionalMultiplier,
		ModelMultipliers:          multipliersCopy,
		RegionalPricingOverrides:  s.regionalPricingOverrides,
		LastError:                 s.lastError,
		SyncCount:                 s.syncCount,
		Running:                   running,
	}
	s.mu.RUnlock()
	return st
}

func (s *GCPBillingSyncer) recordError(at time.Time, err error) {
	s.mu.Lock()
	s.lastAttemptTime = at
	if err != nil {
		s.lastError = err.Error()
	}
	s.mu.Unlock()
}

func (s *GCPBillingSyncer) resolveTokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.tokenSource != nil {
		return s.tokenSource, nil
	}
	ts, err := google.DefaultTokenSource(
		ctx,
		"https://www.googleapis.com/auth/cloud-billing.readonly",
		"https://www.googleapis.com/auth/cloud-platform",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve GCP default credentials: %w", err)
	}
	s.tokenSource = ts
	return ts, nil
}

func (s *GCPBillingSyncer) applyAuthHeaders(ctx context.Context, req *http.Request, allowAPIKey bool) error {
	if allowAPIKey && s.cfg.APIKey != "" {
		req.Header.Set("X-Goog-Api-Key", s.cfg.APIKey)
		return nil
	}
	ts, err := s.resolveTokenSource(ctx)
	if err != nil {
		return err
	}
	tok, err := ts.Token()
	if err != nil {
		return fmt.Errorf("failed to obtain GCP OAuth2 token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	if s.cfg.QuotaProject != "" {
		req.Header.Set("X-Goog-User-Project", s.cfg.QuotaProject)
	}
	return nil
}

func (s *GCPBillingSyncer) doBillingGET(ctx context.Context, targetURL string, allowAPIKey bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build GCP billing request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if err := s.applyAuthHeaders(ctx, req, allowAPIKey); err != nil {
		return nil, err
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GCP billing request failed: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GCP billing API returned HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPBillingResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read GCP billing response: %w", err)
	}
	if int64(len(data)) > maxGCPBillingResponseBytes {
		return nil, fmt.Errorf("GCP billing response page exceeds maximum allowed size (%d bytes)", maxGCPBillingResponseBytes)
	}
	return data, nil
}

type gcpCatalogSKUsResponse struct {
	SKUs          []gcpCatalogSKU `json:"skus"`
	NextPageToken string          `json:"nextPageToken"`
}

type gcpCatalogSKU struct {
	Name        string           `json:"name"`
	SKUID       string           `json:"skuId"`
	Description string           `json:"description"`
	PricingInfo []gcpPricingInfo `json:"pricingInfo"`
}

type gcpPricingInfo struct {
	EffectiveTime     string               `json:"effectiveTime"`
	PricingExpression gcpPricingExpression `json:"pricingExpression"`
}

type gcpPricingExpression struct {
	UsageUnit                string               `json:"usageUnit"`
	BaseUnitConversionFactor float64              `json:"baseUnitConversionFactor"`
	TieredRates              []gcpPricingTierRate `json:"tieredRates"`
}

type gcpPricingTierRate struct {
	StartUsageAmount float64  `json:"startUsageAmount"`
	UnitPrice        gcpMoney `json:"unitPrice"`
}

type gcpMoney struct {
	CurrencyCode string          `json:"currencyCode"`
	Units        json.RawMessage `json:"units"`
	Nanos        int64           `json:"nanos"`
}

func (m gcpMoney) toUSD() (float64, bool) {
	if m.CurrencyCode != "" && !strings.EqualFold(m.CurrencyCode, "USD") {
		return 0, false
	}
	var units int64
	if len(m.Units) > 0 {
		raw := strings.TrimSpace(string(m.Units))
		if raw != "" && raw != "null" {
			if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
				raw = raw[1 : len(raw)-1]
			}
			if raw != "" {
				parsed, err := strconv.ParseInt(raw, 10, 64)
				if err != nil {
					return 0, false
				}
				units = parsed
			}
		}
	}
	val := float64(units) + float64(m.Nanos)/1e9
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, false
	}
	return val, true
}

func extractCatalogSKUPricePer1M(sku gcpCatalogSKU) (float64, float64, bool) {
	if len(sku.PricingInfo) == 0 {
		return 0, 0, false
	}
	info := sku.PricingInfo[len(sku.PricingInfo)-1]
	expr := info.PricingExpression
	conv := expr.BaseUnitConversionFactor
	if conv <= 0 {
		conv = 1
	}

	var chosen float64
	var found bool
	for _, tier := range expr.TieredRates {
		unitUSD, ok := tier.UnitPrice.toUSD()
		if !ok {
			continue
		}
		if tier.StartUsageAmount == 0 && unitUSD > 0 {
			chosen = unitUSD
			found = true
			break
		}
		if !found && unitUSD > 0 {
			chosen = unitUSD
			found = true
		}
	}
	if !found || chosen <= 0 {
		return 0, conv, false
	}
	pricePer1M := (chosen / conv) * tokensPerMillion
	if math.IsNaN(pricePer1M) || math.IsInf(pricePer1M, 0) || pricePer1M <= 0 {
		return 0, conv, false
	}
	return pricePer1M, conv, true
}

func (s *GCPBillingSyncer) fetchCatalogSKUs(ctx context.Context) ([]gcpCatalogSKU, error) {
	baseEndpoint := fmt.Sprintf("%s/v1/services/%s/skus", s.cfg.BaseURL, url.PathEscape(s.cfg.ServiceID))
	var all []gcpCatalogSKU
	pageToken := ""

	for page := 0; page < maxGCPBillingPages; page++ {
		q := url.Values{}
		q.Set("pageSize", strconv.Itoa(gcpBillingPageSize))
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		reqURL := baseEndpoint + "?" + q.Encode()

		data, err := s.doBillingGET(ctx, reqURL, true)
		if err != nil {
			return nil, fmt.Errorf("fetch GCP billing catalog page %d: %w", page+1, err)
		}

		var resp gcpCatalogSKUsResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("decode GCP billing catalog page %d: %w", page+1, err)
		}
		all = append(all, resp.SKUs...)

		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}

	return all, nil
}

type gcpDecimal struct {
	Value string `json:"value"`
}

func (d *gcpDecimal) float64() (float64, bool) {
	if d == nil {
		return 0, false
	}
	s := strings.TrimSpace(d.Value)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

type gcpV1BetaPrice struct {
	Name         string         `json:"name"`
	CurrencyCode string         `json:"currencyCode"`
	ValueType    string         `json:"valueType"`
	Rate         *gcpV1BetaRate `json:"rate"`
}

type gcpV1BetaRate struct {
	UnitInfo *gcpV1BetaUnitInfo  `json:"unitInfo"`
	Tiers    []gcpV1BetaRateTier `json:"tiers"`
}

type gcpV1BetaUnitInfo struct {
	Unit            string      `json:"unit"`
	UnitDescription string      `json:"unitDescription"`
	UnitQuantity    *gcpDecimal `json:"unitQuantity"`
}

type gcpV1BetaRateTier struct {
	StartAmount              *gcpDecimal `json:"startAmount"`
	ContractPrice            *gcpMoney   `json:"contractPrice"`
	EffectivePrice           *gcpMoney   `json:"effectivePrice"`
	ListPrice                *gcpMoney   `json:"listPrice"`
	EffectiveDiscountPercent *gcpDecimal `json:"effectiveDiscountPercent"`
}

type gcpAccountSKUPrice struct {
	unitPriceUSD float64
	unitQuantity float64
}

func extractSKUIDFromResourceName(name string) string {
	// Handles "billingAccounts/{acct}/skus/{skuID}/price", "skus/{skuID}/price",
	// and "services/{svc}/skus/{skuID}".
	idx := strings.Index(name, "/skus/")
	var rest string
	if idx >= 0 {
		rest = name[idx+len("/skus/"):]
	} else if strings.HasPrefix(name, "skus/") {
		rest = name[len("skus/"):]
	} else {
		return ""
	}
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	return strings.TrimSpace(rest)
}

func extractV1BetaTierPriceUSD(tier gcpV1BetaRateTier) (float64, bool) {
	// Live GCP Cloud Billing Pricing API v1beta exposes customer pricing under contractPrice;
	// fall back to effectivePrice (custom proxies) and finally listPrice (applying optional discount).
	if tier.ContractPrice != nil {
		if v, ok := tier.ContractPrice.toUSD(); ok && v > 0 {
			return v, true
		}
	}
	if tier.EffectivePrice != nil {
		if v, ok := tier.EffectivePrice.toUSD(); ok && v > 0 {
			return v, true
		}
	}
	if tier.ListPrice != nil {
		if v, ok := tier.ListPrice.toUSD(); ok && v > 0 {
			if disc, hasDisc := tier.EffectiveDiscountPercent.float64(); hasDisc && disc > 0 && disc < 100 {
				v *= 1.0 - disc/100.0
			}
			if v > 0 {
				return v, true
			}
		}
	}
	return 0, false
}

func collectMatchedVertexSKUIDs(catalogSKUs []gcpCatalogSKU) []string {
	seen := make(map[string]struct{}, 64)
	out := make([]string, 0, 64)
	for _, sku := range catalogSKUs {
		if _, ok := parseGCPVertexSKUDescription(sku.Description); !ok {
			continue
		}
		skuID := strings.TrimSpace(sku.SKUID)
		if skuID == "" {
			skuID = extractSKUIDFromResourceName(sku.Name)
		}
		if skuID == "" {
			continue
		}
		if _, dup := seen[skuID]; dup {
			continue
		}
		seen[skuID] = struct{}{}
		out = append(out, skuID)
	}
	return out
}

func parseV1BetaSKUPrice(entry gcpV1BetaPrice) (gcpAccountSKUPrice, bool) {
	if entry.CurrencyCode != "" && !strings.EqualFold(entry.CurrencyCode, "USD") {
		return gcpAccountSKUPrice{}, false
	}
	if entry.Rate == nil || len(entry.Rate.Tiers) == 0 {
		return gcpAccountSKUPrice{}, false
	}

	var unitQty float64
	if entry.Rate.UnitInfo != nil {
		if qv, ok := entry.Rate.UnitInfo.UnitQuantity.float64(); ok && qv > 0 {
			unitQty = qv
		}
	}

	var chosen float64
	var found bool
	for _, tier := range entry.Rate.Tiers {
		usd, ok := extractV1BetaTierPriceUSD(tier)
		if !ok {
			continue
		}
		startVal, hasStart := tier.StartAmount.float64()
		if (!hasStart || startVal == 0) && usd > 0 {
			chosen = usd
			found = true
			break
		}
		if !found && usd > 0 {
			chosen = usd
			found = true
		}
	}
	if !found || chosen <= 0 {
		return gcpAccountSKUPrice{}, false
	}
	return gcpAccountSKUPrice{
		unitPriceUSD: chosen,
		unitQuantity: unitQty,
	}, true
}

func (s *GCPBillingSyncer) fetchAccountPriceForSKU(ctx context.Context, skuID string) (gcpAccountSKUPrice, bool, error) {
	reqURL := fmt.Sprintf(
		"%s/v1beta/billingAccounts/%s/skus/%s/price?currencyCode=USD",
		s.cfg.BaseURL,
		url.PathEscape(s.cfg.BillingAccount),
		url.PathEscape(skuID),
	)
	data, err := s.doBillingGET(ctx, reqURL, false)
	if err != nil {
		return gcpAccountSKUPrice{}, false, fmt.Errorf("fetch GCP account price for SKU %s: %w", skuID, err)
	}
	var entry gcpV1BetaPrice
	if err := json.Unmarshal(data, &entry); err != nil {
		return gcpAccountSKUPrice{}, false, fmt.Errorf("decode GCP account price for SKU %s: %w", skuID, err)
	}
	p, ok := parseV1BetaSKUPrice(entry)
	return p, ok, nil
}

// fetchAccountPricesForSKUs fetches customer-specific contract prices for ONLY the
// matched Vertex AI SKUs via GET /v1beta/billingAccounts/{acct}/skus/{skuId}/price?currencyCode=USD
// using a bounded worker pool (8 workers), avoiding the slow 50,000+ SKU full-account scan.
func (s *GCPBillingSyncer) fetchAccountPricesForSKUs(ctx context.Context, skuIDs []string) (map[string]gcpAccountSKUPrice, error) {
	workers := min(gcpAccountFetchConcurrency, len(skuIDs))
	if workers < 1 {
		return map[string]gcpAccountSKUPrice{}, nil
	}

	jobs := make(chan string, len(skuIDs))
	for _, id := range skuIDs {
		jobs <- id
	}
	close(jobs)

	var (
		mu       sync.Mutex
		prices   = make(map[string]gcpAccountSKUPrice, len(skuIDs))
		firstErr error
		errCount int
		wg       sync.WaitGroup
	)

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for skuID := range jobs {
				if ctx.Err() != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = ctx.Err()
					}
					errCount++
					mu.Unlock()
					return
				}
				p, ok, err := s.fetchAccountPriceForSKU(ctx, skuID)
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errCount++
					mu.Unlock()
					continue
				}
				if ok {
					mu.Lock()
					prices[skuID] = p
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	if len(prices) == 0 && firstErr != nil {
		return nil, firstErr
	}
	if errCount == len(skuIDs) && firstErr != nil {
		return nil, firstErr
	}
	return prices, nil
}

type gcpParsedSKU struct {
	model     string
	scope     string // "global" or "regional"
	tokenKind string // "input", "output", "cached_input", "cache_creation"
}

var geminiExcludedSKUSubstrings = []string{
	"batch",
	"flex",
	"priority",
	"off-peak",
	"offpeak",
	"deferred",
	"tuned",
	"tuning",
	"cyber",
	"codemender",
	"audio",
	"image",
	"video",
	"storage",
	"provisioned",
	"grounding",
	"web search",
	"fine-tun",
	"live",
	"tts",
	"long context",
	"(long)",
	"embedding",
	">200",
	"exceeding 200",
}

var claudeExcludedSKUSubstrings = []string{
	"(fast)",
	"200001 to 1000000",
	"3600 seconds",
	"web search",
	"batch",
}

func containsAnySubstring(s string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func normalizeGCPGeminiModelName(raw string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(raw)))
	if len(fields) < 2 || fields[0] != "gemini" {
		return ""
	}
	return strings.Join(fields, "-")
}

func normalizeGCPClaudeModelName(raw string) string {
	cleaned := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), ".", " ")
	fields := strings.Fields(cleaned)
	if len(fields) < 2 || fields[0] != "claude" {
		return ""
	}
	return strings.Join(fields, "-")
}

// parseGCPVertexSKUDescription classifies a GCP Cloud Billing SKU description for
// Vertex AI Gemini online text or Claude-on-Vertex token billing.
func parseGCPVertexSKUDescription(desc string) (gcpParsedSKU, bool) {
	trimmed := strings.TrimSpace(desc)
	if trimmed == "" {
		return gcpParsedSKU{}, false
	}
	lower := strings.ToLower(trimmed)

	// 1. Gemini online text SKUs.
	if strings.HasPrefix(lower, "gemini ") {
		if containsAnySubstring(lower, geminiExcludedSKUSubstrings) {
			return gcpParsedSKU{}, false
		}

		var (
			modelRaw string
			rest     string
			scope    string
		)
		if idx := strings.Index(lower, " global "); idx > 0 {
			modelRaw = trimmed[:idx]
			rest = lower[idx+len(" global "):]
			scope = "global"
		} else if idx := strings.Index(lower, " regional "); idx > 0 {
			modelRaw = trimmed[:idx]
			rest = lower[idx+len(" regional "):]
			scope = "regional"
		} else {
			return gcpParsedSKU{}, false
		}

		if !strings.Contains(rest, "text") {
			return gcpParsedSKU{}, false
		}

		var tokenKind string
		switch {
		case strings.Contains(rest, "cache write") || strings.Contains(rest, "caching write"):
			tokenKind = "cache_creation"
		case strings.Contains(rest, "caching") || strings.Contains(rest, "cache read"):
			tokenKind = "cached_input"
		case strings.Contains(rest, "input"):
			tokenKind = "input"
		case strings.Contains(rest, "output"):
			tokenKind = "output"
		default:
			return gcpParsedSKU{}, false
		}

		model := normalizeGCPGeminiModelName(modelRaw)
		if model == "" {
			return gcpParsedSKU{}, false
		}
		return gcpParsedSKU{
			model:     model,
			scope:     scope,
			tokenKind: tokenKind,
		}, true
	}

	// 2. Claude-on-Vertex SKUs separated by Unicode U+2014.
	if strings.HasPrefix(lower, "claude ") && strings.Contains(trimmed, gcpSKUEmDashSep) {
		if containsAnySubstring(lower, claudeExcludedSKUSubstrings) {
			return gcpParsedSKU{}, false
		}
		parts := strings.Split(trimmed, gcpSKUEmDashSep)
		if len(parts) < 3 {
			return gcpParsedSKU{}, false
		}

		model := normalizeGCPClaudeModelName(parts[0])
		if model == "" {
			return gcpParsedSKU{}, false
		}

		kindPart := strings.ToLower(strings.TrimSpace(parts[1]))
		var tokenKind string
		switch {
		case strings.Contains(kindPart, "cache read"):
			tokenKind = "cached_input"
		case strings.Contains(kindPart, "cache write"):
			tokenKind = "cache_creation"
		case strings.Contains(kindPart, "input"):
			tokenKind = "input"
		case strings.Contains(kindPart, "output"):
			tokenKind = "output"
		default:
			return gcpParsedSKU{}, false
		}

		scopePart := strings.ToLower(strings.TrimSpace(parts[2]))
		var scope string
		switch scopePart {
		case "":
			return gcpParsedSKU{}, false
		case "global":
			scope = "global"
		default:
			scope = "regional"
		}

		return gcpParsedSKU{
			model:     model,
			scope:     scope,
			tokenKind: tokenKind,
		}, true
	}

	return gcpParsedSKU{}, false
}

type modelScopedPrices struct {
	global   ModelPricing
	regional ModelPricing
}

type vertexRegionalBuildSummary struct {
	pairedModels int
}

func applyParsedTokenPrice(dst *ModelPricing, tokenKind string, pricePer1M float64) {
	switch tokenKind {
	case "input":
		dst.InputTokenPrice = pricePer1M
	case "output":
		dst.OutputTokenPrice = pricePer1M
	case "cached_input":
		dst.CachedInputTokenCost = pricePer1M
	case "cache_creation":
		dst.CacheCreationTokenCost = pricePer1M
	}
}

func roundMultiplier(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

func medianFloat64(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := make([]float64, len(values))
	copy(sorted, values)
	slices.Sort(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return roundMultiplier(sorted[mid])
	}
	return roundMultiplier((sorted[mid-1] + sorted[mid]) / 2.0)
}

func enrichSyncedOverride(model string, p ModelPricing) ModelPricing {
	if base, ok := lookupPricingValue("vertex", model); ok {
		if p.ContextWindow == 0 {
			p.ContextWindow = base.ContextWindow
		}
		if p.MaxOutputTokens == 0 {
			p.MaxOutputTokens = base.MaxOutputTokens
		}
	}
	return p
}

func buildVertexRegionalSnapshot(
	mode string,
	fallbackMultiplier float64,
	catalogSKUs []gcpCatalogSKU,
	accountPrices map[string]gcpAccountSKUPrice,
) (*vertexRegionalPricingSnapshot, vertexRegionalBuildSummary, error) {
	byModel := make(map[string]*modelScopedPrices)

	for _, sku := range catalogSKUs {
		parsed, ok := parseGCPVertexSKUDescription(sku.Description)
		if !ok {
			continue
		}

		catalogPrice, catalogConv, hasCatalogPrice := extractCatalogSKUPricePer1M(sku)
		pricePer1M := catalogPrice
		hasPrice := hasCatalogPrice

		if mode == GCPBillingModeAccount && len(accountPrices) > 0 {
			skuID := strings.TrimSpace(sku.SKUID)
			if skuID == "" {
				skuID = extractSKUIDFromResourceName(sku.Name)
			}
			if acctPrice, found := accountPrices[skuID]; found {
				conv := acctPrice.unitQuantity
				if conv <= 0 {
					conv = catalogConv
				}
				if conv <= 0 {
					conv = 1
				}
				candidate := acctPrice.unitPriceUSD * (tokensPerMillion / conv)
				if !math.IsNaN(candidate) && !math.IsInf(candidate, 0) && candidate > 0 {
					pricePer1M = candidate
					hasPrice = true
				}
			}
		}

		if !hasPrice || pricePer1M <= 0 {
			continue
		}

		entry := byModel[parsed.model]
		if entry == nil {
			entry = &modelScopedPrices{}
			byModel[parsed.model] = entry
		}
		if parsed.scope == "global" {
			applyParsedTokenPrice(&entry.global, parsed.tokenKind, pricePer1M)
		} else {
			applyParsedTokenPrice(&entry.regional, parsed.tokenKind, pricePer1M)
		}
	}

	modelMultipliers := make(map[string]float64)
	ratios := make([]float64, 0, len(byModel))
	var (
		globalOverrides   map[string]ModelPricing
		regionalOverrides map[string]ModelPricing
	)
	if mode == GCPBillingModeCatalog || mode == GCPBillingModeAccount {
		globalOverrides = make(map[string]ModelPricing)
		regionalOverrides = make(map[string]ModelPricing)
	}

	for model, scoped := range byModel {
		var ratio float64
		switch {
		case scoped.global.InputTokenPrice > 0 && scoped.regional.InputTokenPrice > 0:
			ratio = scoped.regional.InputTokenPrice / scoped.global.InputTokenPrice
		case scoped.global.OutputTokenPrice > 0 && scoped.regional.OutputTokenPrice > 0:
			ratio = scoped.regional.OutputTokenPrice / scoped.global.OutputTokenPrice
		case scoped.global.CachedInputTokenCost > 0 && scoped.regional.CachedInputTokenCost > 0:
			ratio = scoped.regional.CachedInputTokenCost / scoped.global.CachedInputTokenCost
		}
		if isValidRegionalMultiplier(ratio) {
			rounded := roundMultiplier(ratio)
			modelMultipliers[model] = rounded
			ratios = append(ratios, rounded)
		}

		if mode == GCPBillingModeCatalog || mode == GCPBillingModeAccount {
			if scoped.global.InputTokenPrice > 0 && scoped.global.OutputTokenPrice > 0 {
				gp := enrichSyncedOverride(model, scoped.global)
				if err := validateModelPricing(model, gp); err == nil {
					globalOverrides[model] = gp
				}
			}
			if scoped.regional.InputTokenPrice > 0 && scoped.regional.OutputTokenPrice > 0 {
				rp := enrichSyncedOverride(model, scoped.regional)
				if err := validateModelPricing(model, rp); err == nil {
					regionalOverrides[model] = rp
				}
			}
		}
	}

	if len(modelMultipliers) == 0 && len(globalOverrides) == 0 && len(regionalOverrides) == 0 {
		return nil, vertexRegionalBuildSummary{}, ErrGCPBillingNoPairedSKUs
	}

	snap := &vertexRegionalPricingSnapshot{
		fallbackMultiplier: fallbackMultiplier,
		defaultMultiplier:  medianFloat64(ratios),
		modelMultipliers:   modelMultipliers,
		globalOverrides:    globalOverrides,
		regionalOverrides:  regionalOverrides,
	}
	return snap, vertexRegionalBuildSummary{pairedModels: len(modelMultipliers)}, nil
}
