package server

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/utils/array"
)

type endpointStatus struct {
	// Endpoint to use for generating completions.
	endpoint provider.AiEndpoint

	// Latency of the endpoint.
	latency time.Duration

	// Model status (latency and rate limiting information) of the endpoint.
	modelStatus *ogem.SupportedModel
}

func parseModelIdentifier(modelIdentifier string) (provider string, region string, model string, err error) {
	parts := strings.Split(modelIdentifier, "/")

	switch len(parts) {
	case 1:
		return "", "", modelIdentifier, nil
	case 2:
		return parts[0], "", parts[1], nil
	case 3:
		return parts[0], parts[1], parts[2], nil
	default:
		return "", "", "", fmt.Errorf("invalid model name: %s", modelIdentifier)
	}
}

func (s *ModelProxy) sortedEndpoints(desiredProvider string, desiredRegion string, model string) ([]*endpointStatus, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	endpoints := []*endpointStatus{}
	s.endpointStatus.ForEach(func(provider string, _ ogem.ProviderStatus, region string, regionStatus ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		if desiredProvider != "" && desiredProvider != provider {
			return false
		}
		if desiredRegion != "" && desiredRegion != region {
			return false
		}
		modelStatus, found := array.Find(models, func(m *ogem.SupportedModel) bool {
			return m.Name == model || array.Contains(m.OtherNames, model)
		})
		if !found {
			return false
		}

		endpoint, err := s.endpoint(provider, region)
		if err != nil {
			s.logger.Warnw("Failed to get endpoint", "provider", provider, "region", region, "error", err)
			return false
		}
		endpoints = append(endpoints, &endpointStatus{
			endpoint:    endpoint,
			latency:     regionStatus.Latency,
			modelStatus: modelStatus,
		})
		return false
	})

	// Use default latency-based sorting if no router is configured
	sort.Slice(endpoints, func(i, j int) bool {
		return endpoints[i].latency < endpoints[j].latency
	})

	s.logger.Infow("Selected endpoint", "endpoints", array.Map(endpoints, func(e *endpointStatus) string {
		return fmt.Sprintf("%s/%s/%s", e.endpoint.Provider(), e.endpoint.Region(), model)
	}), "model", model)
	return endpoints, nil
}

// intelligentRouteRequest uses the advanced router to select the best endpoint
func (s *ModelProxy) intelligentRouteRequest(ctx context.Context, desiredProvider string, desiredRegion string, model string, request *openai.ChatCompletionRequest) (*endpointStatus, []*endpointStatus, error) {
	// Get all available endpoints
	allEndpoints, err := s.sortedEndpoints(desiredProvider, desiredRegion, model)
	if err != nil || len(allEndpoints) == 0 {
		return nil, allEndpoints, fmt.Errorf("no available endpoints")
	}

	// Convert to routing.EndpointStatus format
	var routingEndpoints []*routing.EndpointStatus
	for _, ep := range allEndpoints {
		routingEndpoints = append(routingEndpoints, &routing.EndpointStatus{
			Endpoint:    ep.endpoint,
			Latency:     ep.latency,
			ModelStatus: ep.modelStatus,
		})
	}

	// Use intelligent router if available
	if s.router != nil {
		selectedEndpoint, err := s.router.RouteRequest(ctx, routingEndpoints, request)
		if err != nil {
			s.logger.Warnw("Intelligent routing failed, falling back to default", "error", err)
			return allEndpoints[0], allEndpoints, nil
		}

		// Find the corresponding endpointStatus
		for _, ep := range allEndpoints {
			if ep.endpoint == selectedEndpoint.Endpoint {
				return ep, allEndpoints, nil
			}
		}
	}

	// Fallback to first endpoint
	return allEndpoints[0], allEndpoints, nil
}

func (s *ModelProxy) endpoint(provider string, region string) (provider.AiEndpoint, error) {
	for _, endpoint := range s.endpoints {
		if endpoint.Provider() == provider && endpoint.Region() == region {
			return endpoint, nil
		}
	}
	return nil, fmt.Errorf("endpoint not found for provider: %s, region: %s", provider, region)
}

func (s *ModelProxy) pingAllEndpoints(ctx context.Context) {
	for _, endpoint := range s.endpoints {
		latency, err := endpoint.Ping(ctx)
		if err != nil {
			s.logger.Warnw("Failed to ping endpoint", "provider", endpoint.Provider(), "region", endpoint.Region(), "error", err)
			continue
		}
		s.updateEndpointStatus(endpoint.Provider(), endpoint.Region(), latency)
	}
}

func (s *ModelProxy) updateEndpointStatus(provider string, region string, latency time.Duration) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if err := s.endpointStatus.Update(provider, region, func(regionStatus *ogem.RegionStatus) error {
		regionStatus.Latency = latency
		regionStatus.LastChecked = time.Now()
		return nil
	}); err != nil {
		s.logger.Warnw("Failed to update endpoint status", "provider", provider, "region", region, "error", err)
	}
}

func (s *ModelProxy) disableRateLimitedEndpoint(ctx context.Context, endpoint *endpointStatus, modelOrAlias string) {
	if err := s.stateManager.Disable(ctx, endpoint.endpoint.Provider(), endpoint.endpoint.Region(), modelOrAlias, 1*time.Minute); err != nil {
		s.logger.Warnw("Failed to disable rate-limited endpoint",
			"error", err,
			"provider", endpoint.endpoint.Provider(),
			"region", endpoint.endpoint.Region(),
			"model", modelOrAlias,
		)
	}
}

func requestInterval(modelStatus *ogem.SupportedModel) time.Duration {
	if modelStatus == nil || modelStatus.MaxRequestsPerMinute == 0 {
		return time.Millisecond
	}
	return time.Duration(time.Minute.Nanoseconds() / int64(modelStatus.MaxRequestsPerMinute))
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	loweredError := strings.ToLower(err.Error())
	return strings.Contains(loweredError, "429") ||
		strings.Contains(loweredError, "quota") ||
		strings.Contains(loweredError, "exceeded") ||
		strings.Contains(loweredError, "throughput") ||
		strings.Contains(loweredError, "exhausted")
}
