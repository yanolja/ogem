package guardrails

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/store"
	"github.com/yanolja/ogem/utils/safenet"
)

// ExecutionMode identifies when and how a guardrail policy executes in the request lifecycle.
type ExecutionMode string

const (
	// ModePreCall evaluates requests synchronously before invoking the upstream model.
	ModePreCall ExecutionMode = "pre_call"

	// ModePostCall evaluates model responses synchronously after the upstream call completes.
	ModePostCall ExecutionMode = "post_call"

	// ModeDuringCall evaluates requests concurrently with the upstream call and cancels upstream on block.
	ModeDuringCall ExecutionMode = "during_call"

	// ModeLoggingOnly evaluates requests in shadow mode, logging and reporting detections without blocking traffic.
	ModeLoggingOnly ExecutionMode = "logging_only"

	// ModePreMCPCall evaluates tool inputs before dispatching an MCP tool invocation.
	ModePreMCPCall ExecutionMode = "pre_mcp_call"

	// ModePostMCPCall evaluates tool outputs after receiving an MCP tool response.
	ModePostMCPCall ExecutionMode = "post_mcp_call"
)

// String returns the canonical wire name for ExecutionMode.
func (m ExecutionMode) String() string {
	return string(m)
}

// IsValid reports whether m is one of the supported ExecutionMode values.
func (m ExecutionMode) IsValid() bool {
	switch m {
	case ModePreCall, ModePostCall, ModeDuringCall, ModeLoggingOnly, ModePreMCPCall, ModePostMCPCall:
		return true
	default:
		return false
	}
}

// Phase maps an ExecutionMode to the closest EvaluationInput Phase.
func (m ExecutionMode) Phase() Phase {
	switch m {
	case ModePostCall, ModePostMCPCall:
		return PhasePostCall
	default:
		return PhasePreCall
	}
}

// ParseExecutionMode parses a case-insensitive ExecutionMode string.
func ParseExecutionMode(raw string) (ExecutionMode, error) {
	mode := ExecutionMode(strings.ToLower(strings.TrimSpace(raw)))
	if !mode.IsValid() {
		return "", fmt.Errorf("%w: invalid execution mode %q", ErrInvalidConfig, raw)
	}
	return mode, nil
}

// EvaluateDuringCall executes pipeline.Evaluate concurrently with upstreamFn.
// If the guardrail pipeline blocks, flags, or returns a fail-closed error before upstreamFn finishes,
// EvaluateDuringCall immediately cancels the upstream context and returns the blocked decision.
// If the guardrail finishes after upstreamFn, the upstream result is withheld until evaluation completes
// and is dropped if blocked or flagged. When the guardrail allows before upstream returns, zero latency
// is added to the happy path.
func EvaluateDuringCall[T any](
	ctx context.Context,
	pipeline *Pipeline,
	input EvaluationInput,
	upstreamFn func(ctx context.Context) (T, error),
) (T, EvaluationResult, error) {
	var zero T
	if upstreamFn == nil {
		return zero, EvaluationResult{Action: ActionAllow}, fmt.Errorf("%w: upstream function must not be nil", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if pipeline == nil || pipeline.Len() == 0 {
		val, err := upstreamFn(ctx)
		return val, EvaluationResult{Action: ActionAllow}, err
	}

	upstreamCtx, cancelUpstream := context.WithCancel(ctx)
	defer cancelUpstream()

	guardrailCtx, cancelGuardrail := context.WithCancel(ctx)
	defer cancelGuardrail()

	type guardOutcome struct {
		res EvaluationResult
		err error
	}
	type upstreamOutcome struct {
		val T
		err error
	}

	guardCh := make(chan guardOutcome, 1)
	upstreamCh := make(chan upstreamOutcome, 1)

	go func() {
		res, err := pipeline.Evaluate(guardrailCtx, input)
		guardCh <- guardOutcome{res: res, err: err}
	}()

	go func() {
		val, err := upstreamFn(upstreamCtx)
		upstreamCh <- upstreamOutcome{val: val, err: err}
	}()

	select {
	case g := <-guardCh:
		if isDuringCallBlock(g.res, g.err) {
			cancelUpstream()
			return zero, normalizeDuringCallBlock(g.res), g.err
		}
		u := <-upstreamCh
		return u.val, g.res, u.err

	case u := <-upstreamCh:
		if u.err != nil {
			select {
			case g := <-guardCh:
				if isDuringCallBlock(g.res, g.err) {
					return zero, normalizeDuringCallBlock(g.res), g.err
				}
				return u.val, g.res, u.err
			default:
				cancelGuardrail()
				return u.val, EvaluationResult{Action: ActionAllow}, u.err
			}
		}
		g := <-guardCh
		if isDuringCallBlock(g.res, g.err) {
			return zero, normalizeDuringCallBlock(g.res), g.err
		}
		return u.val, g.res, nil
	}
}

func isDuringCallBlock(res EvaluationResult, err error) bool {
	return err != nil || res.Action == ActionBlock || res.Action == ActionFlag
}

func normalizeDuringCallBlock(res EvaluationResult) EvaluationResult {
	if res.Action == ActionFlag {
		res.Action = ActionBlock
		if res.Reason == "" {
			res.Reason = "flagged by during_call guardrail"
		}
	} else if res.Action != ActionBlock {
		res.Action = ActionBlock
	}
	return res
}

// ShadowCallback receives the evaluation input and the underlying guardrail result recorded in logging_only mode.
type ShadowCallback func(input EvaluationInput, result EvaluationResult)

// ShadowStats reports atomic counters observed by a ShadowGuardrail.
type ShadowStats struct {
	Evaluations int64 `json:"evaluations"`
	WouldBlock  int64 `json:"would_block"`
	WouldMask   int64 `json:"would_mask"`
	WouldFlag   int64 `json:"would_flag"`
	Allowed     int64 `json:"allowed"`
	Errors      int64 `json:"errors"`
}

// ShadowGuardrail wraps an inner Guardrail for logging_only execution mode.
// It runs the inner guardrail, records logs, metrics, and callback observations,
// and always returns ActionAllow with a nil error so live traffic is never blocked.
type ShadowGuardrail struct {
	inner    Guardrail
	logger   *zap.SugaredLogger
	callback ShadowCallback

	evaluations atomic.Int64
	wouldBlock  atomic.Int64
	wouldMask   atomic.Int64
	wouldFlag   atomic.Int64
	allowed     atomic.Int64
	errors      atomic.Int64
}

// NewShadowGuardrail wraps inner so detections are observed without blocking or mutating live traffic.
func NewShadowGuardrail(inner Guardrail, logger *zap.SugaredLogger, callback ShadowCallback) *ShadowGuardrail {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	return &ShadowGuardrail{
		inner:    inner,
		logger:   logger,
		callback: callback,
	}
}

// Name returns the wrapped guardrail identifier.
func (s *ShadowGuardrail) Name() string {
	if s == nil || s.inner == nil {
		return "shadow"
	}
	return s.inner.Name()
}

// Inner returns the underlying wrapped Guardrail.
func (s *ShadowGuardrail) Inner() Guardrail {
	if s == nil {
		return nil
	}
	return s.inner
}

// Evaluate invokes the inner guardrail, records the verdict via logger/metrics/callback,
// and always returns ActionAllow so requests proceed unhindered.
func (s *ShadowGuardrail) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if s == nil || s.inner == nil {
		return EvaluationResult{Action: ActionAllow, Guardrail: s.Name()}, nil
	}

	s.evaluations.Add(1)
	railName := s.inner.Name()

	res, err := s.inner.Evaluate(ctx, input)
	if res.Guardrail == "" {
		res.Guardrail = railName
	}
	res.Score = clampScore(res.Score)
	res.Reason = sanitizeReason(res.Reason)

	if err != nil {
		s.errors.Add(1)
		s.logger.Warnw("shadow guardrail evaluation error (traffic allowed)",
			"guardrail", railName,
			"phase", input.Phase.String(),
			"model", input.Model,
			"tenant_id", input.TenantID,
			"error", sanitizeReason(err.Error()),
		)
		if res.Reason == "" {
			res.Reason = sanitizeReason(err.Error())
		}
		if s.callback != nil {
			s.callback(input, res)
		}
		return EvaluationResult{
			Action:    ActionAllow,
			Guardrail: railName,
			Score:     res.Score,
		}, nil
	}

	switch res.Action {
	case ActionBlock:
		s.wouldBlock.Add(1)
		s.logger.Infow("shadow guardrail would block (traffic allowed)",
			"guardrail", railName,
			"phase", input.Phase.String(),
			"model", input.Model,
			"tenant_id", input.TenantID,
			"reason", res.Reason,
			"score", res.Score,
		)
	case ActionMask:
		s.wouldMask.Add(1)
		s.logger.Infow("shadow guardrail would mask (traffic allowed)",
			"guardrail", railName,
			"phase", input.Phase.String(),
			"model", input.Model,
			"tenant_id", input.TenantID,
			"reason", res.Reason,
			"score", res.Score,
		)
	case ActionFlag:
		s.wouldFlag.Add(1)
		s.logger.Infow("shadow guardrail flagged (traffic allowed)",
			"guardrail", railName,
			"phase", input.Phase.String(),
			"model", input.Model,
			"tenant_id", input.TenantID,
			"reason", res.Reason,
			"score", res.Score,
		)
	default:
		s.allowed.Add(1)
	}

	if s.callback != nil {
		s.callback(input, res)
	}

	return EvaluationResult{
		Action:    ActionAllow,
		Guardrail: railName,
		Score:     res.Score,
	}, nil
}

// Stats returns a point-in-time snapshot of shadow guardrail metrics.
func (s *ShadowGuardrail) Stats() ShadowStats {
	if s == nil {
		return ShadowStats{}
	}
	return ShadowStats{
		Evaluations: s.evaluations.Load(),
		WouldBlock:  s.wouldBlock.Load(),
		WouldMask:   s.wouldMask.Load(),
		WouldFlag:   s.wouldFlag.Load(),
		Allowed:     s.allowed.Load(),
		Errors:      s.errors.Load(),
	}
}

// Close releases resources held by the wrapped guardrail if it implements io.Closer.
func (s *ShadowGuardrail) Close() error {
	if s == nil || s.inner == nil {
		return nil
	}
	if closer, ok := s.inner.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// ScopedPolicy binds a Guardrail to an ExecutionMode and an optional org/team/key tenant scope.
// Empty scope fields act as wildcards (all empty = global policy).
type ScopedPolicy struct {
	ID          string
	Name        string
	Mode        ExecutionMode
	ScopeOrgID  string
	ScopeTeamID string
	ScopeKeyID  string
	FailureMode FailureMode
	HasFailMode bool
	Guardrail   Guardrail
}

func (p ScopedPolicy) specificity() int {
	if p.ScopeKeyID != "" {
		return 3
	}
	if p.ScopeTeamID != "" {
		return 2
	}
	if p.ScopeOrgID != "" {
		return 1
	}
	return 0
}

func (p ScopedPolicy) matches(orgID, teamID, keyID string, mode ExecutionMode) bool {
	if p.Mode != mode {
		return false
	}
	if p.ScopeOrgID != "" && p.ScopeOrgID != orgID {
		return false
	}
	if p.ScopeTeamID != "" && p.ScopeTeamID != teamID {
		return false
	}
	if p.ScopeKeyID != "" && p.ScopeKeyID != keyID {
		return false
	}
	return true
}

type policySnapshot struct {
	policies []ScopedPolicy
}

// PolicyRouter manages global, per-org, per-team, and per-key guardrail policies
// with lock-free atomic snapshot reads and dynamic reloading from store.GuardrailPolicyRecord slices.
type PolicyRouter struct {
	mu                 sync.Mutex
	defaultFailureMode FailureMode
	logger             *zap.SugaredLogger
	shadowCallback     ShadowCallback
	staticPolicies     []ScopedPolicy
	dynamicPolicies    []ScopedPolicy
	snapshot           atomic.Pointer[policySnapshot]
}

// NewPolicyRouter constructs a thread-safe PolicyRouter with defaultFailureMode for resolved pipelines.
func NewPolicyRouter(defaultFailureMode FailureMode, logger *zap.SugaredLogger) *PolicyRouter {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	r := &PolicyRouter{
		defaultFailureMode: normalizeFailureMode(defaultFailureMode),
		logger:             logger,
	}
	r.snapshot.Store(&policySnapshot{})
	return r
}

// SetLogger updates the logger attached to resolved pipelines and shadow guardrails.
func (r *PolicyRouter) SetLogger(logger *zap.SugaredLogger) {
	if r == nil {
		return
	}
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	r.mu.Lock()
	r.logger = logger
	r.mu.Unlock()
}

// SetShadowCallback registers the callback invoked by logging_only policies created via Reload or AddPolicy.
func (r *PolicyRouter) SetShadowCallback(cb ShadowCallback) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.shadowCallback = cb
	r.mu.Unlock()
}

// AddPolicy registers a programmatic scoped policy on the router.
// Policies with ModeLoggingOnly are automatically wrapped in ShadowGuardrail unless already wrapped.
func (r *PolicyRouter) AddPolicy(policy ScopedPolicy) error {
	if r == nil {
		return fmt.Errorf("%w: policy router is nil", ErrInvalidConfig)
	}
	if policy.Guardrail == nil {
		return fmt.Errorf("%w: policy guardrail must not be nil", ErrInvalidConfig)
	}
	mode := policy.Mode
	if mode == "" {
		mode = ModePreCall
	} else {
		parsed, err := ParseExecutionMode(string(mode))
		if err != nil {
			return err
		}
		mode = parsed
	}
	policy.Mode = mode
	if policy.Name == "" {
		policy.Name = policy.Guardrail.Name()
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if policy.Mode == ModeLoggingOnly {
		if _, alreadyShadow := policy.Guardrail.(*ShadowGuardrail); !alreadyShadow {
			policy.Guardrail = NewShadowGuardrail(policy.Guardrail, r.logger, r.shadowCallback)
		}
	}

	r.staticPolicies = append(r.staticPolicies, policy)
	r.rebuildSnapshotLocked()
	return nil
}

// Reload validates and compiles all enabled records into Guardrails and atomically replaces
// the router's dynamic policy set. If any record fails to compile, the active snapshot is left unchanged.
func (r *PolicyRouter) Reload(records []*store.GuardrailPolicyRecord) error {
	if r == nil {
		return fmt.Errorf("%w: policy router is nil", ErrInvalidConfig)
	}

	r.mu.Lock()
	logger := r.logger
	shadowCB := r.shadowCallback
	r.mu.Unlock()

	compiled := make([]ScopedPolicy, 0, len(records))
	var closeOnErr []Guardrail

	cleanupCompiled := func() {
		for _, g := range closeOnErr {
			if closer, ok := g.(io.Closer); ok {
				_ = closer.Close()
			}
		}
	}

	for _, rec := range records {
		if rec == nil || !rec.Enabled {
			continue
		}
		modeStr := strings.TrimSpace(rec.Mode)
		mode := ModePreCall
		if modeStr != "" {
			parsed, err := ParseExecutionMode(modeStr)
			if err != nil {
				cleanupCompiled()
				return fmt.Errorf("policy %q: %w", rec.Name, err)
			}
			mode = parsed
		}

		rail, hasFailMode, failMode, err := buildGuardrailFromRecord(rec, mode, logger, shadowCB)
		if err != nil {
			cleanupCompiled()
			return fmt.Errorf("policy %q: %w", rec.Name, err)
		}
		closeOnErr = append(closeOnErr, rail)

		compiled = append(compiled, ScopedPolicy{
			ID:          rec.ID,
			Name:        rec.Name,
			Mode:        mode,
			ScopeOrgID:  strings.TrimSpace(rec.ScopeOrgID),
			ScopeTeamID: strings.TrimSpace(rec.ScopeTeamID),
			ScopeKeyID:  strings.TrimSpace(rec.ScopeKeyID),
			FailureMode: failMode,
			HasFailMode: hasFailMode,
			Guardrail:   rail,
		})
	}

	r.mu.Lock()
	oldDynamic := r.dynamicPolicies
	r.dynamicPolicies = compiled
	r.rebuildSnapshotLocked()
	r.mu.Unlock()

	for _, p := range oldDynamic {
		if closer, ok := p.Guardrail.(io.Closer); ok {
			_ = closer.Close()
		}
	}
	return nil
}

// Resolve returns the effective Pipeline for (orgID, teamID, keyID, mode) ordered deterministically
// from broadest scope (global) to most specific scope (org -> team -> key).
func (r *PolicyRouter) Resolve(orgID, teamID, keyID string, mode ExecutionMode) *Pipeline {
	if r == nil {
		return NewPipeline(FailureModeClosed)
	}
	snap := r.snapshot.Load()
	pipe := NewPipeline(r.defaultFailureMode)
	if r.logger != nil {
		pipe.SetLogger(r.logger)
	}
	if snap == nil || len(snap.policies) == 0 {
		return pipe
	}

	for _, p := range snap.policies {
		if !p.matches(orgID, teamID, keyID, mode) {
			continue
		}
		if p.HasFailMode {
			pipe.AddWithFailureMode(p.Guardrail, p.FailureMode)
		} else {
			pipe.Add(p.Guardrail)
		}
	}
	return pipe
}

// Policies returns a shallow copy of the active compiled policies in resolution order.
func (r *PolicyRouter) Policies() []ScopedPolicy {
	if r == nil {
		return nil
	}
	snap := r.snapshot.Load()
	if snap == nil || len(snap.policies) == 0 {
		return nil
	}
	out := make([]ScopedPolicy, len(snap.policies))
	copy(out, snap.policies)
	return out
}

// Close releases idle resources held by all registered guardrails.
func (r *PolicyRouter) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	all := make([]ScopedPolicy, 0, len(r.staticPolicies)+len(r.dynamicPolicies))
	all = append(all, r.staticPolicies...)
	all = append(all, r.dynamicPolicies...)
	r.staticPolicies = nil
	r.dynamicPolicies = nil
	r.snapshot.Store(&policySnapshot{})
	r.mu.Unlock()

	var errs []error
	for _, p := range all {
		if closer, ok := p.Guardrail.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *PolicyRouter) rebuildSnapshotLocked() {
	combined := make([]ScopedPolicy, 0, len(r.staticPolicies)+len(r.dynamicPolicies))
	combined = append(combined, r.staticPolicies...)
	combined = append(combined, r.dynamicPolicies...)

	sort.SliceStable(combined, func(i, j int) bool {
		si, sj := combined[i].specificity(), combined[j].specificity()
		if si != sj {
			return si < sj
		}
		return combined[i].Name < combined[j].Name
	})

	r.snapshot.Store(&policySnapshot{policies: combined})
}

// BuildGuardrailFromRecord instantiates a concrete Guardrail implementation from a store.GuardrailPolicyRecord.
// When rec.Mode is "logging_only", the returned guardrail is wrapped in a ShadowGuardrail.
func BuildGuardrailFromRecord(rec *store.GuardrailPolicyRecord) (Guardrail, error) {
	if rec == nil {
		return nil, fmt.Errorf("%w: guardrail policy record is nil", ErrInvalidConfig)
	}
	mode := ModePreCall
	if strings.TrimSpace(rec.Mode) != "" {
		parsed, err := ParseExecutionMode(rec.Mode)
		if err != nil {
			return nil, err
		}
		mode = parsed
	}
	rail, _, _, err := buildGuardrailFromRecord(rec, mode, nil, nil)
	return rail, err
}

func buildGuardrailFromRecord(
	rec *store.GuardrailPolicyRecord,
	mode ExecutionMode,
	logger *zap.SugaredLogger,
	shadowCB ShadowCallback,
) (Guardrail, bool, FailureMode, error) {
	if rec == nil {
		return nil, false, FailureModeClosed, fmt.Errorf("%w: guardrail policy record is nil", ErrInvalidConfig)
	}

	rawCfg := strings.TrimSpace(rec.ConfigJSON)
	if rawCfg == "" {
		rawCfg = "{}"
	}
	normalizedCfg, hasFailMode, failMode, err := preprocessPolicyConfigJSON([]byte(rawCfg))
	if err != nil {
		return nil, false, FailureModeClosed, err
	}

	kind := strings.ToLower(strings.TrimSpace(rec.Kind))
	var rail Guardrail

	switch kind {
	case "prompt_injection":
		var dto struct {
			Name        string  `json:"name"`
			Threshold   float64 `json:"threshold"`
			Action      Action  `json:"action"`
			Replacement string  `json:"replacement"`
			Phases      []Phase `json:"phases"`
		}
		if err := json.Unmarshal(normalizedCfg, &dto); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode prompt_injection config: %w", ErrInvalidConfig, err)
		}
		if dto.Name == "" {
			dto.Name = rec.Name
		}
		rail = NewPromptInjectionGuardrail(PromptInjectionConfig{
			Name:        dto.Name,
			Threshold:   dto.Threshold,
			Action:      dto.Action,
			Replacement: dto.Replacement,
			Phases:      dto.Phases,
		})

	case "topic_keyword", "keyword":
		var dto struct {
			Name        string   `json:"name"`
			Keywords    []string `json:"keywords"`
			Patterns    []string `json:"patterns"`
			Action      Action   `json:"action"`
			Replacement string   `json:"replacement"`
			Phases      []Phase  `json:"phases"`
		}
		if err := json.Unmarshal(normalizedCfg, &dto); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode topic_keyword config: %w", ErrInvalidConfig, err)
		}
		if dto.Name == "" {
			dto.Name = rec.Name
		}
		rail, err = NewTopicKeywordGuardrail(TopicKeywordConfig{
			Name:        dto.Name,
			Keywords:    dto.Keywords,
			Patterns:    dto.Patterns,
			Action:      dto.Action,
			Replacement: dto.Replacement,
			Phases:      dto.Phases,
		})

	case "max_content_length", "max_length":
		var dto struct {
			Name     string  `json:"name"`
			MaxChars int     `json:"max_chars"`
			Phases   []Phase `json:"phases"`
		}
		if err := json.Unmarshal(normalizedCfg, &dto); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode max_content_length config: %w", ErrInvalidConfig, err)
		}
		if dto.Name == "" {
			dto.Name = rec.Name
		}
		rail, err = NewMaxContentLengthGuardrail(MaxContentLengthConfig{
			Name:     dto.Name,
			MaxChars: dto.MaxChars,
			Phases:   dto.Phases,
		})

	case "webhook":
		var cfg WebhookConfig
		if err := json.Unmarshal(normalizedCfg, &cfg); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode webhook config: %w", ErrInvalidConfig, err)
		}
		if cfg.Name == "" {
			cfg.Name = rec.Name
		}
		rail, err = NewWebhookGuardrail(cfg)

	case "presidio":
		var cfg PresidioConfig
		if err := json.Unmarshal(normalizedCfg, &cfg); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode presidio config: %w", ErrInvalidConfig, err)
		}
		if cfg.Name == "" {
			cfg.Name = rec.Name
		}
		rail, err = NewPresidioGuardrail(cfg)

	case "lakera", "lakera_guard":
		var cfg LakeraConfig
		if err := json.Unmarshal(normalizedCfg, &cfg); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode lakera config: %w", ErrInvalidConfig, err)
		}
		if cfg.Name == "" {
			cfg.Name = rec.Name
		}
		rail, err = NewLakeraGuardrail(cfg)

	case "azure_content_safety", "azure":
		var cfg AzureContentSafetyConfig
		if err := json.Unmarshal(normalizedCfg, &cfg); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode azure_content_safety config: %w", ErrInvalidConfig, err)
		}
		if cfg.Name == "" {
			cfg.Name = rec.Name
		}
		rail, err = NewAzureContentSafetyGuardrail(cfg)

	case "openai_moderation", "openai":
		var cfg OpenAIModerationConfig
		if err := json.Unmarshal(normalizedCfg, &cfg); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode openai_moderation config: %w", ErrInvalidConfig, err)
		}
		if cfg.Name == "" {
			cfg.Name = rec.Name
		}
		rail, err = NewOpenAIModerationGuardrail(cfg)

	case "bedrock", "bedrock_guardrail", "aws_bedrock":
		var cfg BedrockGuardrailConfig
		if err := json.Unmarshal(normalizedCfg, &cfg); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: decode bedrock_guardrail config: %w", ErrInvalidConfig, err)
		}
		if cfg.Name == "" {
			cfg.Name = rec.Name
		}
		rail, err = NewBedrockGuardrail(cfg)

	default:
		return nil, false, FailureModeClosed, fmt.Errorf("%w: unsupported guardrail kind %q", ErrInvalidConfig, rec.Kind)
	}

	if err != nil {
		return nil, false, FailureModeClosed, err
	}

	if mode == ModeLoggingOnly {
		rail = NewShadowGuardrail(rail, logger, shadowCB)
	}

	return rail, hasFailMode, failMode, nil
}

// preprocessPolicyConfigJSON normalizes optional string/millisecond timeout fields and extracts
// any explicit failure_mode configured in JSON so PolicyRouter can wire per-rail failure policies.
func preprocessPolicyConfigJSON(raw []byte) ([]byte, bool, FailureMode, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, false, FailureModeClosed, fmt.Errorf("%w: invalid guardrail config_json: %w", ErrInvalidConfig, err)
	}

	var (
		hasFailMode bool
		failMode    FailureMode
		mutated     bool
	)

	if rawFM, ok := obj["failure_mode"]; ok && len(rawFM) > 0 && string(rawFM) != "null" {
		var parsed FailureMode
		if err := json.Unmarshal(rawFM, &parsed); err != nil {
			return nil, false, FailureModeClosed, fmt.Errorf("%w: invalid failure_mode: %w", ErrInvalidConfig, err)
		}
		hasFailMode = true
		failMode = parsed
	}

	if rawTimeout, ok := obj["timeout"]; ok && len(rawTimeout) > 0 {
		var strTimeout string
		if err := json.Unmarshal(rawTimeout, &strTimeout); err == nil {
			if strings.TrimSpace(strTimeout) != "" {
				d, parseErr := time.ParseDuration(strTimeout)
				if parseErr != nil {
					return nil, false, FailureModeClosed, fmt.Errorf("%w: invalid timeout %q: %w", ErrInvalidConfig, strTimeout, parseErr)
				}
				enc, _ := json.Marshal(int64(d))
				obj["timeout"] = enc
				mutated = true
			} else {
				delete(obj, "timeout")
				mutated = true
			}
		}
	} else if rawTimeoutMs, ok := obj["timeout_ms"]; ok && len(rawTimeoutMs) > 0 {
		var ms int64
		if err := json.Unmarshal(rawTimeoutMs, &ms); err == nil && ms > 0 {
			enc, _ := json.Marshal(int64(time.Duration(ms) * time.Millisecond))
			obj["timeout"] = enc
			delete(obj, "timeout_ms")
			mutated = true
		}
	}

	if !mutated {
		return raw, hasFailMode, failMode, nil
	}
	reencoded, err := json.Marshal(obj)
	if err != nil {
		return nil, false, FailureModeClosed, fmt.Errorf("%w: re-encode guardrail config_json: %w", ErrInvalidConfig, err)
	}
	return reencoded, hasFailMode, failMode, nil
}

// Shared SSRF-hardened helpers used by the enterprise HTTP guardrail adapters.

func newAdapterHTTPClient(timeout time.Duration, allowPrivate bool) (*http.Client, *http.Transport) {
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}
	transport := SafeTransport(allowPrivate)
	transport.ResponseHeaderTimeout = timeout
	client := safenet.SafeHTTPClient(
		timeout,
		allowPrivate,
		safenet.WithMaxRedirects(DefaultMaxRedirects),
		safenet.WithRejectCrossOriginRedirects(true),
		safenet.WithTransport(transport),
	)
	baseCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 {
			return fmt.Errorf("%w: cross-origin redirect is not permitted", ErrBlockedURL)
		}
		if err := baseCheckRedirect(req, via); err != nil {
			return fmt.Errorf("%w: %w", ErrBlockedURL, err)
		}
		return nil
	}
	return client, transport
}

func sanitizeAdapterHeaders(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	clean := make(map[string]string, len(raw))
	for k, v := range raw {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: header %q contains invalid control characters", ErrInvalidConfig, key)
		}
		clean[key] = v
	}
	return clean, nil
}

func parseAdapterAction(raw string, allowMask bool) (Action, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ActionBlock, nil
	}
	action, err := ParseAction(trimmed)
	if err != nil {
		return ActionBlock, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	switch action {
	case ActionBlock, ActionFlag:
		return action, nil
	case ActionMask:
		if allowMask {
			return ActionMask, nil
		}
		return ActionBlock, fmt.Errorf("%w: action %q is not supported by this guardrail", ErrInvalidConfig, raw)
	default:
		return ActionBlock, fmt.Errorf("%w: action %q is not supported for guardrail triggers", ErrInvalidConfig, raw)
	}
}

func handleAdapterFailure(name string, failureMode FailureMode, reason string, err error) (EvaluationResult, error) {
	if failureMode == FailureModeOpen {
		return EvaluationResult{
			Action:    ActionAllow,
			Guardrail: name,
			Reason:    name + " unavailable (fail-open)",
		}, nil
	}
	return EvaluationResult{
		Action:    ActionBlock,
		Guardrail: name,
		Reason:    sanitizeReason(reason),
		Score:     1.0,
	}, fmt.Errorf("%w: %s: %w", ErrGuardrailFailed, name, err)
}

func sortedUniqueStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}
