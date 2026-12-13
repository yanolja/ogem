package guardrails

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
)

const maxReasonLen = 256

var (
	// ErrBlockedURL indicates a webhook guardrail URL violated scheme, host, or network SSRF policy.
	ErrBlockedURL = errors.New("guardrail webhook URL blocked by SSRF policy")

	// ErrInvalidConfig indicates a malformed or incomplete guardrail configuration.
	ErrInvalidConfig = errors.New("invalid guardrail configuration")

	// ErrResponseTooLarge indicates a webhook guardrail response exceeded MaxWebhookResponseBytes.
	ErrResponseTooLarge = errors.New("guardrail webhook response exceeded maximum allowed size")

	// ErrGuardrailFailed indicates a guardrail returned an error under FailureModeClosed.
	ErrGuardrailFailed = errors.New("guardrail evaluation failed")
)

// Action is the closed 4-state guardrail verdict.
type Action uint8

const (
	ActionAllow Action = iota
	ActionBlock
	ActionMask
	ActionFlag
)

// String returns the canonical wire name for Action.
func (a Action) String() string {
	switch a {
	case ActionAllow:
		return "allow"
	case ActionBlock:
		return "block"
	case ActionMask:
		return "mask"
	case ActionFlag:
		return "flag"
	default:
		return "unknown"
	}
}

// ParseAction parses a case-insensitive Action string and rejects unknown values.
func ParseAction(raw string) (Action, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "allow":
		return ActionAllow, nil
	case "block":
		return ActionBlock, nil
	case "mask":
		return ActionMask, nil
	case "flag":
		return ActionFlag, nil
	default:
		return ActionBlock, fmt.Errorf("invalid guardrail action %q", raw)
	}
}

// MarshalJSON encodes Action as a canonical JSON string.
func (a Action) MarshalJSON() ([]byte, error) {
	switch a {
	case ActionAllow, ActionBlock, ActionMask, ActionFlag:
		return json.Marshal(a.String())
	default:
		return nil, fmt.Errorf("invalid guardrail action value %d", a)
	}
}

// UnmarshalJSON decodes Action from a JSON string and fails closed on unknown values.
func (a *Action) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := ParseAction(raw)
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}

// Phase is the closed 3-state execution stage at which a guardrail runs.
type Phase uint8

const (
	PhasePreCall Phase = iota
	PhasePostCall
	PhaseStream
)

// String returns the canonical wire name for Phase.
func (p Phase) String() string {
	switch p {
	case PhasePreCall:
		return "pre_call"
	case PhasePostCall:
		return "post_call"
	case PhaseStream:
		return "stream"
	default:
		return "unknown"
	}
}

// ParsePhase parses a case-insensitive Phase string and rejects unknown values.
func ParsePhase(raw string) (Phase, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pre_call":
		return PhasePreCall, nil
	case "post_call":
		return PhasePostCall, nil
	case "stream":
		return PhaseStream, nil
	default:
		return PhasePreCall, fmt.Errorf("invalid guardrail phase %q", raw)
	}
}

// MarshalJSON encodes Phase as a canonical JSON string.
func (p Phase) MarshalJSON() ([]byte, error) {
	switch p {
	case PhasePreCall, PhasePostCall, PhaseStream:
		return json.Marshal(p.String())
	default:
		return nil, fmt.Errorf("invalid guardrail phase value %d", p)
	}
}

// UnmarshalJSON decodes Phase from a JSON string.
func (p *Phase) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := ParsePhase(raw)
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}

// FailureMode is the closed 2-state error handling policy for guardrails.
// Zero value is FailureModeClosed (fail-closed default).
type FailureMode uint8

const (
	FailureModeClosed FailureMode = iota
	FailureModeOpen
)

// String returns the canonical wire name for FailureMode.
// Unknown enum values normalize to "closed" (fail-closed).
func (m FailureMode) String() string {
	if m == FailureModeOpen {
		return "open"
	}
	return "closed"
}

// ParseFailureMode parses a case-insensitive FailureMode string, failing closed on unknown values.
func ParseFailureMode(raw string) (FailureMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "closed", "fail_closed", "fail-closed":
		return FailureModeClosed, nil
	case "open", "fail_open", "fail-open":
		return FailureModeOpen, nil
	default:
		return FailureModeClosed, fmt.Errorf("invalid guardrail failure mode %q", raw)
	}
}

// MarshalJSON encodes FailureMode as a canonical JSON string.
func (m FailureMode) MarshalJSON() ([]byte, error) {
	switch m {
	case FailureModeClosed, FailureModeOpen:
		return json.Marshal(m.String())
	default:
		return nil, fmt.Errorf("invalid guardrail failure mode value %d", m)
	}
}

// UnmarshalJSON decodes FailureMode from a JSON string.
func (m *FailureMode) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := ParseFailureMode(raw)
	if err != nil {
		return err
	}
	*m = parsed
	return nil
}

func normalizeFailureMode(m FailureMode) FailureMode {
	if m == FailureModeOpen {
		return FailureModeOpen
	}
	return FailureModeClosed
}

// EvaluationInput carries a single text payload and routing context to a Guardrail.
type EvaluationInput struct {
	Phase    Phase             `json:"phase"`
	Model    string            `json:"model"`
	TenantID string            `json:"tenant_id"`
	Content  string            `json:"content"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// EvaluationResult is the outcome returned by a Guardrail or Pipeline.
// Score is normalized into [0, 1].
type EvaluationResult struct {
	Action          Action  `json:"action"`
	Guardrail       string  `json:"guardrail,omitempty"`
	Reason          string  `json:"reason,omitempty"`
	ModifiedContent string  `json:"modified_content,omitempty"`
	Score           float64 `json:"score,omitempty"`
}

// Guardrail is the minimal 2-method black-box interface implemented by built-in and remote guardrails.
type Guardrail interface {
	Name() string
	Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error)
}

// PipelineStats reports atomic operational counters for a guardrails Pipeline.
type PipelineStats struct {
	Evaluations int64 `json:"evaluations"`
	Blocked     int64 `json:"blocked"`
	Masked      int64 `json:"masked"`
	Flagged     int64 `json:"flagged,omitempty"`
	Errors      int64 `json:"errors"`
}

type railEntry struct {
	rail          Guardrail
	hasCustomMode bool
	failureMode   FailureMode
}

// Pipeline orchestrates an ordered chain of Guardrails with short-circuit blocking,
// sequential content masking, and configurable fail-closed/fail-open error semantics.
type Pipeline struct {
	mu          sync.RWMutex
	entries     []railEntry
	failureMode FailureMode
	logger      *zap.SugaredLogger

	evaluations atomic.Int64
	blocked     atomic.Int64
	masked      atomic.Int64
	flagged     atomic.Int64
	errors      atomic.Int64
}

// NewPipeline creates a thread-safe guardrails Pipeline with failureMode as the default error policy.
// Unknown FailureMode values normalize to FailureModeClosed.
func NewPipeline(failureMode FailureMode, rails ...Guardrail) *Pipeline {
	entries := make([]railEntry, 0, len(rails))
	for _, rail := range rails {
		if rail == nil {
			continue
		}
		entries = append(entries, railEntry{rail: rail})
	}
	return &Pipeline{
		entries:     entries,
		failureMode: normalizeFailureMode(failureMode),
		logger:      zap.NewNop().Sugar(),
	}
}

// SetLogger attaches a structured logger used exclusively for sanitized metadata diagnostics
// (never raw user prompts or secrets).
func (p *Pipeline) SetLogger(logger *zap.SugaredLogger) {
	if p == nil {
		return
	}
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	p.mu.Lock()
	p.logger = logger
	p.mu.Unlock()
}

// Add appends rail to the end of the pipeline using the pipeline's default FailureMode.
func (p *Pipeline) Add(rail Guardrail) {
	if p == nil || rail == nil {
		return
	}
	p.mu.Lock()
	// Copy-on-write slice allows lock-free iteration in Evaluate.
	next := make([]railEntry, len(p.entries)+1)
	copy(next, p.entries)
	next[len(p.entries)] = railEntry{rail: rail}
	p.entries = next
	p.mu.Unlock()
}

// AddWithFailureMode appends rail with an explicit per-guardrail FailureMode override.
func (p *Pipeline) AddWithFailureMode(rail Guardrail, mode FailureMode) {
	if p == nil || rail == nil {
		return
	}
	p.mu.Lock()
	next := make([]railEntry, len(p.entries)+1)
	copy(next, p.entries)
	next[len(p.entries)] = railEntry{
		rail:          rail,
		hasCustomMode: true,
		failureMode:   normalizeFailureMode(mode),
	}
	p.entries = next
	p.mu.Unlock()
}

// Len returns the number of registered guardrails in the pipeline.
func (p *Pipeline) Len() int {
	if p == nil {
		return 0
	}
	p.mu.RLock()
	n := len(p.entries)
	p.mu.RUnlock()
	return n
}

// Evaluate runs all registered guardrails in order against input.
// It short-circuits immediately on ActionBlock, chains ModifiedContent across subsequent rails on ActionMask,
// and applies per-rail or pipeline FailureMode on rail errors.
func (p *Pipeline) Evaluate(ctx context.Context, input EvaluationInput) (EvaluationResult, error) {
	if p == nil {
		return EvaluationResult{Action: ActionAllow}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	p.evaluations.Add(1)

	p.mu.RLock()
	entries := p.entries
	defaultMode := p.failureMode
	logger := p.logger
	p.mu.RUnlock()

	if len(entries) == 0 {
		return EvaluationResult{Action: ActionAllow}, nil
	}

	currentContent := input.Content
	wasMasked := false
	lastMaskRail := ""
	lastMaskReason := ""
	wasFlagged := false
	lastFlagRail := ""
	lastFlagReason := ""
	maxScore := 0.0

	for _, entry := range entries {
		railName := entry.rail.Name()
		effectiveMode := defaultMode
		if entry.hasCustomMode {
			effectiveMode = entry.failureMode
		}

		if err := ctx.Err(); err != nil {
			p.errors.Add(1)
			if effectiveMode == FailureModeOpen {
				logger.Warnw("guardrail skipped due to canceled context (fail-open)", "guardrail", railName, "phase", input.Phase.String())
				continue
			}
			p.blocked.Add(1)
			return EvaluationResult{
				Action:    ActionBlock,
				Guardrail: railName,
				Reason:    "guardrail evaluation canceled",
				Score:     1.0,
			}, fmt.Errorf("%w: %s: %w", ErrGuardrailFailed, railName, err)
		}

		railInput := EvaluationInput{
			Phase:    input.Phase,
			Model:    input.Model,
			TenantID: input.TenantID,
			Content:  currentContent,
			Metadata: cloneMetadata(input.Metadata),
		}

		res, err := entry.rail.Evaluate(ctx, railInput)
		if res.Guardrail == "" {
			res.Guardrail = railName
		}
		res.Score = clampScore(res.Score)
		res.Reason = sanitizeReason(res.Reason)

		if err != nil {
			p.errors.Add(1)
			if effectiveMode == FailureModeOpen {
				// Log only guardrail name and phase; never log raw user content or secrets.
				logger.Warnw("guardrail error bypassed (fail-open)", "guardrail", railName, "phase", input.Phase.String())
				continue
			}
			p.blocked.Add(1)
			reason := res.Reason
			if reason == "" {
				reason = "guardrail evaluation failed"
			}
			return EvaluationResult{
				Action:    ActionBlock,
				Guardrail: railName,
				Reason:    reason,
				Score:     1.0,
			}, fmt.Errorf("%w: %s: %w", ErrGuardrailFailed, railName, err)
		}

		switch res.Action {
		case ActionBlock:
			p.blocked.Add(1)
			return res, nil
		case ActionMask:
			wasMasked = true
			currentContent = res.ModifiedContent
			lastMaskRail = res.Guardrail
			lastMaskReason = res.Reason
			if res.Score > maxScore {
				maxScore = res.Score
			}
		case ActionFlag:
			wasFlagged = true
			lastFlagRail = res.Guardrail
			lastFlagReason = res.Reason
			if res.Score > maxScore {
				maxScore = res.Score
			}
		case ActionAllow:
			if res.Score > maxScore {
				maxScore = res.Score
			}
		default:
			p.errors.Add(1)
			p.blocked.Add(1)
			return EvaluationResult{
				Action:    ActionBlock,
				Guardrail: railName,
				Reason:    "invalid guardrail action",
				Score:     1.0,
			}, fmt.Errorf("%w: %s returned invalid action %d", ErrGuardrailFailed, railName, res.Action)
		}
	}

	if wasMasked {
		p.masked.Add(1)
		return EvaluationResult{
			Action:          ActionMask,
			Guardrail:       lastMaskRail,
			Reason:          lastMaskReason,
			ModifiedContent: currentContent,
			Score:           maxScore,
		}, nil
	}

	if wasFlagged {
		p.flagged.Add(1)
		return EvaluationResult{
			Action:    ActionFlag,
			Guardrail: lastFlagRail,
			Reason:    lastFlagReason,
			Score:     maxScore,
		}, nil
	}

	return EvaluationResult{
		Action: ActionAllow,
		Score:  maxScore,
	}, nil
}

// EvaluateMessages evaluates a slice of chat message texts in order without mutating the input slice.
// It stops immediately on ActionBlock or a fail-closed error, and returns the updated texts slice on Allow/Mask.
func (p *Pipeline) EvaluateMessages(
	ctx context.Context,
	phase Phase,
	model string,
	tenantID string,
	texts []string,
) ([]string, EvaluationResult, error) {
	out := make([]string, len(texts))
	copy(out, texts)

	if len(texts) == 0 {
		return out, EvaluationResult{Action: ActionAllow}, nil
	}

	wasMasked := false
	var lastMask EvaluationResult
	wasFlagged := false
	var lastFlag EvaluationResult
	maxScore := 0.0

	for i, text := range texts {
		res, err := p.Evaluate(ctx, EvaluationInput{
			Phase:    phase,
			Model:    model,
			TenantID: tenantID,
			Content:  text,
		})
		if err != nil || res.Action == ActionBlock {
			return nil, res, err
		}
		if res.Score > maxScore {
			maxScore = res.Score
		}
		switch res.Action {
		case ActionMask:
			out[i] = res.ModifiedContent
			wasMasked = true
			lastMask = res
		case ActionFlag:
			wasFlagged = true
			lastFlag = res
		}
	}

	if wasMasked {
		lastMask.Score = maxScore
		return out, lastMask, nil
	}
	if wasFlagged {
		lastFlag.Score = maxScore
		return out, lastFlag, nil
	}

	return out, EvaluationResult{Action: ActionAllow, Score: maxScore}, nil
}

// Stats returns a point-in-time snapshot of atomic pipeline telemetry counters.
func (p *Pipeline) Stats() PipelineStats {
	if p == nil {
		return PipelineStats{}
	}
	return PipelineStats{
		Evaluations: p.evaluations.Load(),
		Blocked:     p.blocked.Load(),
		Masked:      p.masked.Load(),
		Flagged:     p.flagged.Load(),
		Errors:      p.errors.Load(),
	}
}

func clampScore(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if math.IsInf(v, 1) || v > 1 {
		return 1
	}
	return v
}

var reasonSanitizer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func sanitizeReason(s string) string {
	cleaned := strings.TrimSpace(reasonSanitizer.Replace(s))
	if len(cleaned) > maxReasonLen {
		return cleaned[:maxReasonLen] + "..."
	}
	return cleaned
}

func cloneMetadata(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
