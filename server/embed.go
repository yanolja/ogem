package server

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
)

type customEndpointRegistration struct {
	provider string
	region   string
	endpoint provider.AiEndpoint
	models   []string
}

// normalizedEndpoint wraps a custom provider.AiEndpoint when its Provider() or Region()
// contains leading or trailing whitespace so lookup keys and routing match consistently.
type normalizedEndpoint struct {
	provider.AiEndpoint
	providerName string
	regionName   string
}

func (n *normalizedEndpoint) Provider() string { return n.providerName }
func (n *normalizedEndpoint) Region() string   { return n.regionName }

func unwrapCustomEndpoint(ep provider.AiEndpoint) provider.AiEndpoint {
	for {
		n, ok := ep.(*normalizedEndpoint)
		if !ok || n == nil || n.AiEndpoint == nil {
			return ep
		}
		ep = n.AiEndpoint
	}
}

func sameEndpoint(a, b provider.AiEndpoint) bool {
	ua, ub := unwrapCustomEndpoint(a), unwrapCustomEndpoint(b)
	if ua == nil || ub == nil {
		return ua == nil && ub == nil
	}
	ta, tb := reflect.TypeOf(ua), reflect.TypeOf(ub)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return ua == ub
}

func normalizeModelList(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, raw := range models {
		m := strings.TrimSpace(raw)
		if m == "" {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	return out
}

func mergeModelNames(existing, additions []string) []string {
	if len(existing) == 0 {
		return append([]string(nil), additions...)
	}
	if len(additions) == 0 {
		return append([]string(nil), existing...)
	}
	seen := make(map[string]struct{}, len(existing)+len(additions))
	out := make([]string, 0, len(existing)+len(additions))
	for _, m := range existing {
		if _, dup := seen[m]; !dup {
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	for _, m := range additions {
		if _, dup := seen[m]; !dup {
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	return out
}

func upsertEndpointStatusModels(status ogem.ProvidersStatus, providerName, regionName string, models []string) {
	provStatus, ok := status[providerName]
	if !ok || provStatus == nil {
		provStatus = &ogem.ProviderStatus{
			Regions: make(map[string]*ogem.RegionStatus),
		}
		status[providerName] = provStatus
	}
	if provStatus.Regions == nil {
		provStatus.Regions = make(map[string]*ogem.RegionStatus)
	}
	regStatus, ok := provStatus.Regions[regionName]
	if !ok || regStatus == nil {
		regStatus = &ogem.RegionStatus{}
		provStatus.Regions[regionName] = regStatus
	}
	if len(models) == 0 {
		return
	}
	existingNames := make(map[string]struct{}, len(regStatus.Models))
	for _, m := range regStatus.Models {
		if m != nil {
			existingNames[m.Name] = struct{}{}
		}
	}
	for _, m := range models {
		if _, dup := existingNames[m]; dup {
			continue
		}
		existingNames[m] = struct{}{}
		regStatus.Models = append(regStatus.Models, &ogem.SupportedModel{Name: m})
	}
}

func replaceOrAppendEndpoint(
	endpoints []provider.AiEndpoint,
	providerName, regionName string,
	target provider.AiEndpoint,
) ([]provider.AiEndpoint, []provider.AiEndpoint) {
	updated := make([]provider.AiEndpoint, 0, len(endpoints)+1)
	var replaced []provider.AiEndpoint
	inserted := false
	for _, existing := range endpoints {
		if existing != nil &&
			strings.TrimSpace(existing.Provider()) == providerName &&
			strings.TrimSpace(existing.Region()) == regionName {
			if !sameEndpoint(existing, target) {
				replaced = append(replaced, existing)
			}
			if !inserted {
				updated = append(updated, target)
				inserted = true
			}
			continue
		}
		updated = append(updated, existing)
	}
	if !inserted {
		updated = append(updated, target)
	}
	return updated, replaced
}

func mergeCustomEndpointsLocked(
	endpoints []provider.AiEndpoint,
	status ogem.ProvidersStatus,
	customs []customEndpointRegistration,
	imageDownloader *image.Downloader,
) ([]provider.AiEndpoint, []provider.AiEndpoint) {
	if len(customs) == 0 {
		return endpoints, nil
	}
	merged := endpoints
	var replaced []provider.AiEndpoint
	for _, reg := range customs {
		if reg.endpoint == nil {
			continue
		}
		if imageDownloader != nil {
			attachImageDownloader(unwrapCustomEndpoint(reg.endpoint), imageDownloader)
		}
		var rep []provider.AiEndpoint
		merged, rep = replaceOrAppendEndpoint(merged, reg.provider, reg.region, reg.endpoint)
		replaced = append(replaced, rep...)
		upsertEndpointStatusModels(status, reg.provider, reg.region, reg.models)
	}
	return merged, replaced
}

func filterRetirableEndpoints(oldEndpoints []provider.AiEndpoint, customs []customEndpointRegistration) []provider.AiEndpoint {
	if len(customs) == 0 {
		return oldEndpoints
	}
	retire := make([]provider.AiEndpoint, 0, len(oldEndpoints))
	for _, ep := range oldEndpoints {
		preserved := false
		for _, reg := range customs {
			if sameEndpoint(ep, reg.endpoint) {
				preserved = true
				break
			}
		}
		if !preserved {
			retire = append(retire, ep)
		}
	}
	return retire
}

func (s *ModelProxy) hasCustomEndpointForStatus(status ogem.ProvidersStatus) bool {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	if len(s.customEndpoints) == 0 {
		return false
	}
	for _, reg := range s.customEndpoints {
		provStatus, ok := status[reg.provider]
		if !ok || provStatus == nil {
			continue
		}
		if _, ok := provStatus.Regions[reg.region]; ok {
			return true
		}
	}
	return false
}

// RegisterEndpoint dynamically registers a custom in-process provider.AiEndpoint
// (and optional supported model IDs) on a running ModelProxy. Registered custom
// endpoints are preserved across Reload(ctx) calls and shut down cleanly on Shutdown().
func (s *ModelProxy) RegisterEndpoint(ep provider.AiEndpoint, models ...string) error {
	if s == nil {
		return fmt.Errorf("model proxy must not be nil")
	}
	if ep == nil {
		return fmt.Errorf("endpoint must not be nil")
	}

	providerName := strings.TrimSpace(ep.Provider())
	if providerName == "" {
		return fmt.Errorf("endpoint provider must not be empty")
	}
	regionName := strings.TrimSpace(ep.Region())
	if regionName == "" {
		return fmt.Errorf("endpoint region must not be empty")
	}

	cleanedModels := normalizeModelList(models)
	targetEP := ep
	if ep.Provider() != providerName || ep.Region() != regionName {
		targetEP = &normalizedEndpoint{
			AiEndpoint:   ep,
			providerName: providerName,
			regionName:   regionName,
		}
	}

	s.mutex.Lock()
	if s.imageDownloader != nil {
		attachImageDownloader(unwrapCustomEndpoint(targetEP), s.imageDownloader)
	}

	updatedEndpoints, replacedEndpoints := replaceOrAppendEndpoint(s.endpoints, providerName, regionName, targetEP)
	s.endpoints = updatedEndpoints

	if s.endpointStatus == nil {
		s.endpointStatus = ogem.ProvidersStatus{}
	}
	upsertEndpointStatusModels(s.endpointStatus, providerName, regionName, cleanedModels)
	s.exactModels = buildExactModelsIndex(s.endpointStatus)

	regIdx := -1
	for i := range s.customEndpoints {
		if s.customEndpoints[i].provider == providerName && s.customEndpoints[i].region == regionName {
			regIdx = i
			break
		}
	}
	if regIdx >= 0 {
		prev := s.customEndpoints[regIdx]
		s.customEndpoints[regIdx] = customEndpointRegistration{
			provider: providerName,
			region:   regionName,
			endpoint: targetEP,
			models:   mergeModelNames(prev.models, cleanedModels),
		}
	} else {
		s.customEndpoints = append(s.customEndpoints, customEndpointRegistration{
			provider: providerName,
			region:   regionName,
			endpoint: targetEP,
			models:   cleanedModels,
		})
	}

	healthKey := providerName + "/" + regionName
	if s.pingUnhealthy != nil {
		delete(s.pingUnhealthy, healthKey)
	}
	s.rebuildRoutingSnapshotLocked()
	s.mutex.Unlock()

	if ct := s.CooldownTracker(); ct != nil {
		for _, snap := range ct.Snapshot() {
			if snap.Provider != providerName || snap.Region != regionName {
				continue
			}
			if snap.Scope == routing.CooldownScopeAccount {
				ct.RecordAccountSuccess(context.Background(), snap.Provider, snap.Region, snap.AccountID)
			} else {
				ct.RecordSuccess(context.Background(), snap.Provider, snap.Region, snap.Model)
			}
		}
	}

	if len(replacedEndpoints) > 0 {
		shutdownEndpoints(replacedEndpoints, s.logger)
	}
	return nil
}

// ChatCompletion executes an OpenAI-compatible chat completion directly in-process
// through the full ogem routing, alias/preset/variant, fallback, circuit-breaker,
// hedging, guardrails, and caching pipeline without HTTP serialization or network I/O.
func (s *ModelProxy) ChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if s == nil {
		return nil, fmt.Errorf("model proxy must not be nil")
	}
	if req == nil {
		return nil, BadRequestError{fmt.Errorf("chat completion request must not be nil")}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resp, _, err := s.executeChatCompletion(ctx, req, "/v1/chat/completions")
	return resp, err
}

type channelStreamSink struct {
	ctx     context.Context
	chunkCh chan<- *openai.ChatCompletionStreamResponse
	errCh   chan<- error
	errSent bool
}

func (c *channelStreamSink) WriteStart(_ executionMeta) error {
	return c.ctx.Err()
}

func (c *channelStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	select {
	case c.chunkCh <- chunk:
		return nil
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

func (c *channelStreamSink) WriteFinish() error {
	return nil
}

func (c *channelStreamSink) WriteMidStreamError(err error) {
	c.deliverError(err)
}

func (c *channelStreamSink) deliverError(err error) {
	if err == nil || c.errSent {
		return
	}
	c.errSent = true
	select {
	case c.errCh <- err:
	default:
	}
}

func closedErrorStream(err error) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	chunkCh := make(chan *openai.ChatCompletionStreamResponse)
	close(chunkCh)
	errCh := make(chan error, 1)
	errCh <- err
	close(errCh)
	return chunkCh, errCh
}

// ChatCompletionStream executes a streaming chat completion directly in-process,
// emitting typed chunks over the returned channel through the full ogem routing,
// failover, circuit-breaker, and streaming guardrails pipeline without HTTP/SSE framing.
func (s *ModelProxy) ChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if s == nil {
		return closedErrorStream(fmt.Errorf("model proxy must not be nil"))
	}
	if req == nil {
		return closedErrorStream(BadRequestError{fmt.Errorf("chat completion request must not be nil")})
	}
	if ctx == nil {
		ctx = context.Background()
	}

	chunkCh := make(chan *openai.ChatCompletionStreamResponse)
	errCh := make(chan error, 1)
	sink := &channelStreamSink{
		ctx:     ctx,
		chunkCh: chunkCh,
		errCh:   errCh,
	}

	go func() {
		defer close(errCh)
		defer close(chunkCh)

		_, err := s.executeChatStream(ctx, req, "/v1/chat/completions", sink)
		if err != nil {
			sink.deliverError(err)
		}
	}()

	return chunkCh, errCh
}
