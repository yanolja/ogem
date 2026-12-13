package routing

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/openai"
)

func TestNewRouter(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()

	tests := []struct {
		name   string
		config *RoutingConfig
	}{
		{
			name:   "nil config uses default",
			config: nil,
		},
		{
			name: "custom config",
			config: &RoutingConfig{
				Strategy:          StrategyCost,
				FallbackStrategy:  StrategyLatency,
				CostWeight:        0.4,
				LatencyWeight:     0.3,
				SuccessRateWeight: 0.2,
				LoadWeight:        0.1,
				EnableMetrics:     true,
			},
		},
		{
			name: "adaptive strategy",
			config: &RoutingConfig{
				Strategy:         StrategyAdaptive,
				FallbackStrategy: StrategyRoundRobin,
				AdaptiveConfig: &AdaptiveConfig{
					CostThreshold:      1.0,
					LatencyThreshold:   1 * time.Second,
					LoadThreshold:      0.5,
					EvaluationInterval: 5 * time.Minute,
					MinSamples:         20,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := NewRouter(tt.config, nil, logger)

			assert.NotNil(t, router)
			assert.NotNil(t, router.config)
			assert.NotNil(t, router.endpointMetrics)
			assert.Equal(t, logger, router.logger)

			if tt.config == nil {
				// Should use default config
				assert.Equal(t, StrategyLatency, router.config.Strategy)
			} else {
				if tt.config.Strategy == StrategyAdaptive {
					assert.NotNil(t, router.adaptiveState)
					assert.Equal(t, StrategyLatency, router.adaptiveState.CurrentStrategy)
				}

				// Weights should be normalized
				totalWeight := router.config.CostWeight + router.config.LatencyWeight +
					router.config.SuccessRateWeight + router.config.LoadWeight
				if totalWeight > 0 {
					assert.InDelta(t, 1.0, totalWeight, 0.001)
				}
			}
		})
	}
}

func TestDefaultRoutingConfig(t *testing.T) {
	config := DefaultRoutingConfig()

	assert.NotNil(t, config)
	assert.Equal(t, StrategyLatency, config.Strategy)
	assert.Equal(t, StrategyRoundRobin, config.FallbackStrategy)
	assert.True(t, config.EnableMetrics)

	// Check adaptive config
	assert.NotNil(t, config.AdaptiveConfig)
	assert.Equal(t, 0.5, config.AdaptiveConfig.CostThreshold)
	assert.Equal(t, 500*time.Millisecond, config.AdaptiveConfig.LatencyThreshold)
	assert.Equal(t, 0.3, config.AdaptiveConfig.LoadThreshold)

	// Check circuit breaker config
	assert.NotNil(t, config.CircuitBreaker)
	assert.Equal(t, 5, config.CircuitBreaker.FailureThreshold)
	assert.Equal(t, 3, config.CircuitBreaker.SuccessThreshold)
	assert.Equal(t, 30*time.Second, config.CircuitBreaker.Timeout)
}

func TestRouter_RouteRequest_NoEndpoints(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello"),
				},
			},
		},
	}

	result, err := router.RouteRequest(ctx, []*EndpointStatus{}, request)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "no endpoints available")
}

func TestRouter_RouteByLatency(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyLatency,
	}
	router := NewRouter(config, nil, logger)

	endpoints := []*EndpointStatus{
		{
			Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
			Latency:  200 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
			Latency:  100 * time.Millisecond, // Lower latency - should be selected
		},
		{
			Endpoint: &mockEndpoint{provider: "google", region: "europe-west1"},
			Latency:  300 * time.Millisecond,
		},
	}

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{Model: "gpt-5.4-mini"}

	result, err := router.RouteRequest(ctx, endpoints, request)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "anthropic", result.Endpoint.Provider())
	assert.Equal(t, "us-west-2", result.Endpoint.Region())
}

func TestRouter_RouteByCost(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyCost,
	}
	router := NewRouter(config, nil, logger)

	endpoints := []*EndpointStatus{
		{
			Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
			Latency:  100 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
			Latency:  200 * time.Millisecond,
		},
	}

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Test message"),
				},
			},
		},
	}

	result, err := router.RouteRequest(ctx, endpoints, request)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	// Should select based on estimated cost
}

func TestRouter_RouteRoundRobin(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyRoundRobin,
	}
	router := NewRouter(config, nil, logger)

	endpoints := []*EndpointStatus{
		{
			Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
			Latency:  100 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
			Latency:  200 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "google", region: "europe-west1"},
			Latency:  150 * time.Millisecond,
		},
	}

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{Model: "gpt-5.4-mini"}

	selectedEndpoints := make(map[string]int)

	// Make multiple requests to test round-robin distribution
	for i := 0; i < 6; i++ {
		result, err := router.RouteRequest(ctx, endpoints, request)
		assert.NoError(t, err)
		assert.NotNil(t, result)

		key := result.Endpoint.Provider() + "/" + result.Endpoint.Region()
		selectedEndpoints[key]++
	}

	// Each endpoint should be selected twice in 6 requests
	assert.Equal(t, 3, len(selectedEndpoints))
	for _, count := range selectedEndpoints {
		assert.Equal(t, 2, count)
	}
}

func TestRouter_RouteWeightedRoundRobin(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyWeightedRoundRobin,
		EndpointWeights: map[string]float64{
			"openai/us-east-1":    3.0, // Higher weight
			"anthropic/us-west-2": 1.0,
			"google/europe-west1": 1.0,
		},
	}
	router := NewRouter(config, nil, logger)

	endpoints := []*EndpointStatus{
		{
			Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
			Latency:  100 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
			Latency:  200 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "google", region: "europe-west1"},
			Latency:  150 * time.Millisecond,
		},
	}

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{Model: "gpt-5.4-mini"}

	selectedEndpoints := make(map[string]int)

	// Make multiple requests to test weighted distribution
	for i := 0; i < 15; i++ {
		result, err := router.RouteRequest(ctx, endpoints, request)
		assert.NoError(t, err)
		assert.NotNil(t, result)

		key := result.Endpoint.Provider() + "/" + result.Endpoint.Region()
		selectedEndpoints[key]++
	}

	// OpenAI should be selected more often due to higher weight
	assert.Greater(t, selectedEndpoints["openai/us-east-1"], selectedEndpoints["anthropic/us-west-2"])
	assert.Greater(t, selectedEndpoints["openai/us-east-1"], selectedEndpoints["google/europe-west1"])
}

func TestRouter_RouteLeastConnections(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyLeastConnections,
	}
	router := NewRouter(config, nil, logger)

	endpoints := []*EndpointStatus{
		{
			Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
			Latency:  100 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
			Latency:  200 * time.Millisecond,
		},
	}

	// Simulate active connections on first endpoint
	router.endpointMetrics["openai/us-east-1"] = &EndpointMetrics{
		ActiveConnections: 5,
		CircuitState:      CircuitClosed,
	}
	router.endpointMetrics["anthropic/us-west-2"] = &EndpointMetrics{
		ActiveConnections: 2, // Fewer connections - should be selected
		CircuitState:      CircuitClosed,
	}

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{Model: "gpt-5.4-mini"}

	result, err := router.RouteRequest(ctx, endpoints, request)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "anthropic", result.Endpoint.Provider())
}

func TestRouter_RouteRandomWeighted(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyRandomWeighted,
	}
	router := NewRouter(config, nil, logger)

	endpoints := []*EndpointStatus{
		{
			Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
			Latency:  100 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
			Latency:  200 * time.Millisecond,
		},
	}

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{Model: "gpt-5.4-mini"}

	// Should not error even with random selection
	result, err := router.RouteRequest(ctx, endpoints, request)
	assert.NoError(t, err)
	assert.NotNil(t, result)
}

func TestRouter_RoutePerformanceBased(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy:          StrategyPerformanceBased,
		CostWeight:        0.3,
		LatencyWeight:     0.4,
		SuccessRateWeight: 0.2,
		LoadWeight:        0.1,
	}
	router := NewRouter(config, nil, logger)

	endpoints := []*EndpointStatus{
		{
			Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
			Latency:  100 * time.Millisecond,
		},
		{
			Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
			Latency:  200 * time.Millisecond,
		},
	}

	// Set up metrics for performance comparison
	router.endpointMetrics["openai/us-east-1"] = &EndpointMetrics{
		RecentLatency:     150 * time.Millisecond,
		RecentSuccessRate: 0.95,
		RecentCost:        0.002,
		ActiveConnections: 3,
		CircuitState:      CircuitClosed,
	}
	router.endpointMetrics["anthropic/us-west-2"] = &EndpointMetrics{
		RecentLatency:     250 * time.Millisecond,
		RecentSuccessRate: 0.90,
		RecentCost:        0.003,
		ActiveConnections: 5,
		CircuitState:      CircuitClosed,
	}

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{Model: "gpt-5.4-mini"}

	result, err := router.RouteRequest(ctx, endpoints, request)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	// OpenAI should be selected due to better performance metrics
	assert.Equal(t, "openai", result.Endpoint.Provider())
}

func TestRouter_FallbackStrategy(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy:         StrategyCost,
		FallbackStrategy: StrategyLatency,
	}
	router := NewRouter(config, nil, logger)

	// Empty endpoints should cause cost routing to fail, trigger fallback
	endpoints := []*EndpointStatus{}

	ctx := context.Background()
	request := &openai.ChatCompletionRequest{Model: "gpt-5.4-mini"}

	result, err := router.RouteRequest(ctx, endpoints, request)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "no endpoints available")
}

func TestRouter_RecordRequestResult(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	endpoint := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
	}

	tests := []struct {
		name     string
		latency  time.Duration
		cost     float64
		success  bool
		errorMsg string
	}{
		{
			name:    "successful request",
			latency: 100 * time.Millisecond,
			cost:    0.001,
			success: true,
		},
		{
			name:     "failed request",
			latency:  500 * time.Millisecond,
			cost:     0.002,
			success:  false,
			errorMsg: "timeout",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router.RecordRequestResult(endpoint, tt.latency, tt.cost, tt.success, tt.errorMsg)

			endpointKey := router.getEndpointKey(endpoint)
			metrics, exists := router.endpointMetrics[endpointKey]
			assert.True(t, exists)
			assert.NotNil(t, metrics)

			if tt.success {
				assert.Greater(t, metrics.SuccessfulRequests, int64(0))
				assert.Equal(t, 0, metrics.ConsecutiveFailures)
			} else {
				assert.Greater(t, metrics.FailedRequests, int64(0))
				assert.Greater(t, metrics.ConsecutiveFailures, 0)
			}

			assert.Greater(t, metrics.TotalRequests, int64(0))
		})
	}
}

func TestRouter_CircuitBreaker(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyLatency,
		CircuitBreaker: &CircuitBreakerConfig{
			FailureThreshold: 3,
			SuccessThreshold: 2,
			Timeout:          1 * time.Second,
		},
	}
	router := NewRouter(config, nil, logger)

	endpoint := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
	}

	// Simulate multiple failures to open circuit
	for i := 0; i < 4; i++ {
		router.RecordRequestResult(endpoint, 100*time.Millisecond, 0.001, false, "error")
	}

	endpointKey := router.getEndpointKey(endpoint)
	metrics := router.endpointMetrics[endpointKey]
	assert.Equal(t, CircuitOpen, metrics.CircuitState)

	// Test that endpoint is filtered out when circuit is open
	endpoints := []*EndpointStatus{endpoint}
	available := router.filterAvailableEndpoints(endpoints)
	assert.Equal(t, 0, len(available))

	// Wait for timeout and test half-open transition
	time.Sleep(1100 * time.Millisecond)
	available = router.filterAvailableEndpoints(endpoints)
	assert.Equal(t, 1, len(available))
	assert.Equal(t, CircuitHalfOpen, metrics.CircuitState)

	// Successful requests should close the circuit
	for i := 0; i < 2; i++ {
		router.RecordRequestResult(endpoint, 100*time.Millisecond, 0.001, true, "")
	}
	assert.Equal(t, CircuitClosed, metrics.CircuitState)
}

func TestRouter_AdaptiveStrategy(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyAdaptive,
		AdaptiveConfig: &AdaptiveConfig{
			CostThreshold:      0.5,
			LatencyThreshold:   500 * time.Millisecond,
			LoadThreshold:      0.3,
			EvaluationInterval: 1 * time.Millisecond, // Very short for testing
			MinSamples:         1,
		},
	}
	router := NewRouter(config, nil, logger)

	assert.NotNil(t, router.adaptiveState)
	assert.Equal(t, StrategyLatency, router.adaptiveState.CurrentStrategy)

	// Add some metrics to trigger adaptation
	router.endpointMetrics["test/endpoint"] = &EndpointMetrics{
		RecentLatency: 600 * time.Millisecond, // Above threshold
		RecentCost:    0.1,
		CircuitState:  CircuitClosed,
	}

	// Force evaluation
	router.adaptiveState.LastEvaluation = time.Now().Add(-1 * time.Hour)
	router.adaptiveState.SampleCount = 2

	router.updateAdaptiveStrategy()

	// Strategy should change based on high latency
	assert.Equal(t, StrategyLatency, router.getActiveStrategy())
}

func TestRouter_GetEndpointMetrics(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	endpoint := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
	}

	// Test with no metrics
	metrics := router.GetEndpointMetrics(endpoint)
	assert.Nil(t, metrics)

	// Add some metrics
	router.RecordRequestResult(endpoint, 100*time.Millisecond, 0.001, true, "")

	metrics = router.GetEndpointMetrics(endpoint)
	assert.NotNil(t, metrics)
	assert.Equal(t, int64(1), metrics.TotalRequests)
	assert.Equal(t, int64(1), metrics.SuccessfulRequests)
	assert.Equal(t, CircuitClosed, metrics.CircuitState)
}

func TestRouter_GetRoutingStats(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy: StrategyAdaptive,
		AdaptiveConfig: &AdaptiveConfig{
			MinSamples: 10,
		},
	}
	router := NewRouter(config, nil, logger)

	stats := router.GetRoutingStats()
	assert.NotNil(t, stats)
	assert.Equal(t, StrategyLatency, stats["strategy"]) // Adaptive starts with latency
	assert.NotNil(t, stats["config"])

	// Test adaptive state in stats
	assert.Contains(t, stats, "adaptive_state")
	adaptiveStats := stats["adaptive_state"].(map[string]interface{})
	assert.Equal(t, StrategyLatency, adaptiveStats["current_strategy"])
	assert.Equal(t, 0, adaptiveStats["sample_count"])
}

func TestRouter_CalculateDynamicWeight(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	endpoint := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
	}

	// Test with no metrics (should return default weight)
	weight := router.calculateDynamicWeight(endpoint)
	assert.Equal(t, 1.0, weight)

	// Add metrics
	endpointKey := router.getEndpointKey(endpoint)
	router.endpointMetrics[endpointKey] = &EndpointMetrics{
		TotalRequests:      100,
		SuccessfulRequests: 95,
		RecentSuccessRate:  0.95,
		RecentLatency:      100 * time.Millisecond,
	}

	weight = router.calculateDynamicWeight(endpoint)
	assert.Greater(t, weight, 0.01)
	assert.Less(t, weight, 1.0)
}

func TestRouter_EstimateRequestCost(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	endpoint := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
	}

	request := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("This is a test message for cost estimation"),
				},
			},
		},
		MaxCompletionTokens: int32Ptr(100),
	}

	cost, err := router.estimateRequestCost(endpoint, request)
	assert.NoError(t, err)
	assert.Greater(t, cost, 0.0)

	// Test with multipart content
	multipartRequest := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{
							Type: "text",
							Content: openai.Content{
								TextContent: &openai.TextContent{
									Text: "Describe this image",
								},
							},
						},
						{
							Type: "image_url",
							Content: openai.Content{
								ImageContent: &openai.ImageContent{
									Url:    "data:image/jpeg;base64,test",
									Detail: "high",
								},
							},
						},
					},
				},
			},
		},
	}

	cost, err = router.estimateRequestCost(endpoint, multipartRequest)
	assert.NoError(t, err)
	assert.Greater(t, cost, 0.0)
}

func TestRouteStrategies_EdgeCases(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	// Test with single endpoint
	singleEndpoint := []*EndpointStatus{
		{
			Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
			Latency:  100 * time.Millisecond,
		},
	}

	// Test all strategies with single endpoint
	strategies := []RoutingStrategy{
		StrategyLatency, StrategyCost, StrategyRoundRobin,
		StrategyLeastConnections, StrategyRandomWeighted,
	}

	for _, strategy := range strategies {
		t.Run(string(strategy)+"_single_endpoint", func(t *testing.T) {
			var result *EndpointStatus
			var err error

			request := &openai.ChatCompletionRequest{Model: "gpt-5.4-mini"}

			switch strategy {
			case StrategyLatency:
				result, err = router.routeByLatency(singleEndpoint)
			case StrategyCost:
				result, err = router.routeByCost(singleEndpoint, request)
			case StrategyRoundRobin:
				result, err = router.routeRoundRobin(singleEndpoint)
			case StrategyLeastConnections:
				result, err = router.routeLeastConnections(singleEndpoint)
			case StrategyRandomWeighted:
				result, err = router.routeRandomWeighted(singleEndpoint)
			}

			assert.NoError(t, err)
			assert.NotNil(t, result)
			assert.Equal(t, singleEndpoint[0], result)
		})
	}
}

func TestRouter_WeightNormalization(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &RoutingConfig{
		Strategy:          StrategyPerformanceBased,
		CostWeight:        0.6, // Total > 1.0
		LatencyWeight:     0.8,
		SuccessRateWeight: 0.4,
		LoadWeight:        0.2,
	}

	router := NewRouter(config, nil, logger)

	// Weights should be normalized to sum to 1.0
	totalWeight := router.config.CostWeight + router.config.LatencyWeight +
		router.config.SuccessRateWeight + router.config.LoadWeight
	assert.InDelta(t, 1.0, totalWeight, 0.001)
}

func TestRoutingStrategy_Constants(t *testing.T) {
	assert.Equal(t, RoutingStrategy("latency"), StrategyLatency)
	assert.Equal(t, RoutingStrategy("cost"), StrategyCost)
	assert.Equal(t, RoutingStrategy("round_robin"), StrategyRoundRobin)
	assert.Equal(t, RoutingStrategy("weighted_round_robin"), StrategyWeightedRoundRobin)
	assert.Equal(t, RoutingStrategy("least_connections"), StrategyLeastConnections)
	assert.Equal(t, RoutingStrategy("random_weighted"), StrategyRandomWeighted)
	assert.Equal(t, RoutingStrategy("performance_based"), StrategyPerformanceBased)
	assert.Equal(t, RoutingStrategy("adaptive"), StrategyAdaptive)
}

func TestCircuitState_Constants(t *testing.T) {
	assert.Equal(t, CircuitState("closed"), CircuitClosed)
	assert.Equal(t, CircuitState("open"), CircuitOpen)
	assert.Equal(t, CircuitState("half_open"), CircuitHalfOpen)
}

func TestEndpointMetrics_Structure(t *testing.T) {
	now := time.Now()
	metrics := &EndpointMetrics{
		TotalRequests:        100,
		SuccessfulRequests:   95,
		FailedRequests:       5,
		ActiveConnections:    3,
		AverageLatency:       150 * time.Millisecond,
		AverageCost:          0.002,
		ThroughputRPM:        60.0,
		RecentLatency:        120 * time.Millisecond,
		RecentSuccessRate:    0.96,
		RecentCost:           0.0018,
		CircuitState:         CircuitClosed,
		LastFailureTime:      now,
		ConsecutiveFailures:  0,
		ConsecutiveSuccesses: 5,
	}

	assert.Equal(t, int64(100), metrics.TotalRequests)
	assert.Equal(t, int64(95), metrics.SuccessfulRequests)
	assert.Equal(t, int64(5), metrics.FailedRequests)
	assert.Equal(t, int64(3), metrics.ActiveConnections)
	assert.Equal(t, 150*time.Millisecond, metrics.AverageLatency)
	assert.Equal(t, 0.002, metrics.AverageCost)
	assert.Equal(t, 60.0, metrics.ThroughputRPM)
	assert.Equal(t, 120*time.Millisecond, metrics.RecentLatency)
	assert.Equal(t, 0.96, metrics.RecentSuccessRate)
	assert.Equal(t, 0.0018, metrics.RecentCost)
	assert.Equal(t, CircuitClosed, metrics.CircuitState)
	assert.Equal(t, now, metrics.LastFailureTime)
	assert.Equal(t, 0, metrics.ConsecutiveFailures)
	assert.Equal(t, 5, metrics.ConsecutiveSuccesses)
}

func TestAdaptiveState_Structure(t *testing.T) {
	now := time.Now()
	state := &AdaptiveState{
		CurrentStrategy: StrategyCost,
		LastEvaluation:  now,
		SampleCount:     25,
		StrategyHistory: []StrategyChange{
			{
				Timestamp:    now.Add(-1 * time.Hour),
				FromStrategy: StrategyLatency,
				ToStrategy:   StrategyCost,
				Reason:       "high_cost_detected",
				Metrics: map[string]interface{}{
					"avg_cost":    0.015,
					"avg_latency": "150ms",
				},
			},
		},
	}

	assert.Equal(t, StrategyCost, state.CurrentStrategy)
	assert.Equal(t, now, state.LastEvaluation)
	assert.Equal(t, 25, state.SampleCount)
	assert.Len(t, state.StrategyHistory, 1)

	change := state.StrategyHistory[0]
	assert.Equal(t, StrategyLatency, change.FromStrategy)
	assert.Equal(t, StrategyCost, change.ToStrategy)
	assert.Equal(t, "high_cost_detected", change.Reason)
	assert.Equal(t, 0.015, change.Metrics["avg_cost"])
	assert.Equal(t, "150ms", change.Metrics["avg_latency"])
}

func TestEndpointStatus_Structure(t *testing.T) {
	endpoint := &mockEndpoint{provider: "openai", region: "us-east-1"}
	modelStatus := &ogem.SupportedModel{
		Name:    "gpt-5.4-mini",
		RateKey: "gpt-5.4-mini",
	}

	status := &EndpointStatus{
		Endpoint:    endpoint,
		Latency:     100 * time.Millisecond,
		ModelStatus: modelStatus,
	}

	assert.Equal(t, endpoint, status.Endpoint)
	assert.Equal(t, 100*time.Millisecond, status.Latency)
	assert.Equal(t, modelStatus, status.ModelStatus)
	assert.Equal(t, "openai", status.Endpoint.Provider())
	assert.Equal(t, "us-east-1", status.Endpoint.Region())
}

// Helper functions
func stringPtr(s string) *string {
	return &s
}

func int32Ptr(i int32) *int32 {
	return &i
}

func TestRouter_ThroughputRPM(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	endpoint := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
	}

	router.RecordRequestResult(endpoint, 50*time.Millisecond, 0.001, true, "")
	time.Sleep(5 * time.Millisecond)
	router.RecordRequestResult(endpoint, 60*time.Millisecond, 0.001, true, "")
	time.Sleep(5 * time.Millisecond)
	router.RecordRequestResult(endpoint, 70*time.Millisecond, 0.001, true, "")

	metrics := router.GetEndpointMetrics(endpoint)
	assert.NotNil(t, metrics)
	assert.Equal(t, int64(3), metrics.TotalRequests)
	assert.Greater(t, metrics.ThroughputRPM, 0.0, "ThroughputRPM must be computed before updating lastUpdated")
}

func TestRouter_ActiveConnectionsNonLeak(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{Strategy: StrategyLatency}, nil, logger)

	ep := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
		Latency:  40 * time.Millisecond,
	}
	req := &openai.ChatCompletionRequest{Model: "claude-sonnet-5-5"}

	// Route -> RecordRequestResult returns ActiveConnections to 0
	selected, err := router.RouteRequest(context.Background(), []*EndpointStatus{ep}, req)
	assert.NoError(t, err)
	assert.Equal(t, ep, selected)
	assert.Equal(t, int64(1), router.GetEndpointMetrics(ep).ActiveConnections)

	router.RecordRequestResult(selected, 45*time.Millisecond, 0.002, true, "")
	assert.Equal(t, int64(0), router.GetEndpointMetrics(ep).ActiveConnections)

	// Route -> ReleaseConnection returns ActiveConnections to 0 without recording a request
	selected, err = router.RouteRequest(context.Background(), []*EndpointStatus{ep}, req)
	assert.NoError(t, err)
	assert.Equal(t, ep, selected)
	assert.Equal(t, int64(1), router.GetEndpointMetrics(ep).ActiveConnections)

	router.ReleaseConnection("anthropic", "us-west-2")
	assert.Equal(t, int64(0), router.GetEndpointMetrics(ep).ActiveConnections)

	// Extra ReleaseConnection and RecordRequestResult must never go negative
	router.ReleaseConnection("anthropic", "us-west-2")
	router.ReleaseConnection("unknown", "region")
	assert.Equal(t, int64(0), router.GetEndpointMetrics(ep).ActiveConnections)

	router.RecordRequestResult(ep, 30*time.Millisecond, 0.001, true, "")
	assert.Equal(t, int64(0), router.GetEndpointMetrics(ep).ActiveConnections)

	// Canceled context must fail fast without incrementing ActiveConnections
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = router.RouteRequest(canceledCtx, []*EndpointStatus{ep}, req)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int64(0), router.GetEndpointMetrics(ep).ActiveConnections)
}

func TestRouter_RouteByLatencyDoesNotMutateCallerSlice(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{Strategy: StrategyLatency}, nil, logger)

	epSlow := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "google", region: "europe-west4"},
		Latency:  300 * time.Millisecond,
	}
	epFast := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
		Latency:  50 * time.Millisecond,
	}
	epMid := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"},
		Latency:  150 * time.Millisecond,
	}

	endpoints := []*EndpointStatus{epSlow, epFast, epMid}
	originalOrder := []*EndpointStatus{epSlow, epFast, epMid}

	selected, err := router.routeByLatency(endpoints)
	assert.NoError(t, err)
	assert.Equal(t, epFast, selected)
	assert.Equal(t, originalOrder, endpoints, "routeByLatency must not mutate caller's endpoints slice")

	// Also verify via RouteRequest when all circuits are open (uses original list directly)
	for _, ep := range endpoints {
		router.endpointMetrics[router.getEndpointKey(ep)] = &EndpointMetrics{
			CircuitState:    CircuitOpen,
			LastFailureTime: time.Now(),
		}
	}
	selected, err = router.RouteRequest(context.Background(), endpoints, &openai.ChatCompletionRequest{Model: "gemini-4-carbon"})
	assert.NoError(t, err)
	assert.Equal(t, epFast, selected)
	assert.Equal(t, originalOrder, endpoints, "RouteRequest must not mutate caller's endpoints slice")
}

func TestRouter_LatencyPercentilesAndAdaptiveHedgeDelay(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	ep := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "google", region: "us-central1"},
	}

	// Empty / unknown endpoint returns 0 percentiles and fallback delay
	var nilMetrics *EndpointMetrics
	assert.Equal(t, time.Duration(0), nilMetrics.P50Latency())
	assert.Equal(t, time.Duration(0), nilMetrics.P95Latency())

	fallback := 150 * time.Millisecond
	assert.Equal(t, fallback, router.AdaptiveHedgeDelay("google", "us-central1", fallback))

	// Fewer than 10 samples: percentiles work, AdaptiveHedgeDelay still uses fallback
	for i := 1; i <= 9; i++ {
		router.RecordRequestResult(ep, time.Duration(i*10)*time.Millisecond, 0.001, true, "")
	}
	metrics := router.GetEndpointMetrics(ep)
	assert.NotNil(t, metrics)
	assert.Equal(t, 50*time.Millisecond, metrics.P50Latency())
	assert.Equal(t, 90*time.Millisecond, metrics.P95Latency())
	assert.Equal(t, fallback, router.AdaptiveHedgeDelay("google", "us-central1", fallback))

	// 10th sample reaches threshold: AdaptiveHedgeDelay now returns rolling p95
	router.RecordRequestResult(ep, 200*time.Millisecond, 0.001, true, "")
	metrics = router.GetEndpointMetrics(ep)
	assert.Equal(t, 50*time.Millisecond, metrics.P50Latency())
	assert.Equal(t, 200*time.Millisecond, metrics.P95Latency())
	assert.Equal(t, 200*time.Millisecond, router.AdaptiveHedgeDelay("google", "us-central1", fallback))

	// Ring buffer wrap-around (> 64 samples): overwrite entire window with 30ms samples
	for i := 0; i < latencyRingSize; i++ {
		router.RecordRequestResult(ep, 30*time.Millisecond, 0.001, true, "")
	}
	metrics = router.GetEndpointMetrics(ep)
	assert.Equal(t, latencyRingSize, metrics.latencyCount)
	assert.Equal(t, 30*time.Millisecond, metrics.P50Latency())
	assert.Equal(t, 30*time.Millisecond, metrics.P95Latency())
	assert.Equal(t, 30*time.Millisecond, router.AdaptiveHedgeDelay("google", "us-central1", fallback))

	// Upper & lower clamping on AdaptiveHedgeDelay
	epFast := &EndpointStatus{Endpoint: &mockEndpoint{provider: "openai", region: "fast"}}
	epSlow := &EndpointStatus{Endpoint: &mockEndpoint{provider: "openai", region: "slow"}}
	for i := 0; i < 12; i++ {
		router.RecordRequestResult(epFast, 1*time.Millisecond, 0.001, true, "")
		router.RecordRequestResult(epSlow, 30*time.Second, 0.001, true, "")
	}
	assert.Equal(t, minAdaptiveHedgeDelay, router.AdaptiveHedgeDelay("openai", "fast", fallback))
	assert.Equal(t, maxAdaptiveHedgeDelay, router.AdaptiveHedgeDelay("openai", "slow", fallback))
}

func TestRouter_RecordOutputTokensAndThroughputTPS(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(nil, nil, logger)

	// Nil router is a safe no-op.
	var nilRouter *Router
	assert.NotPanics(t, func() {
		nilRouter.RecordOutputTokens("openai", "us-east-1", 100, time.Second)
	})

	ep := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
	}

	// Non-positive tokens or duration must be ignored without creating metrics.
	router.RecordOutputTokens("openai", "us-east-1", 0, time.Second)
	router.RecordOutputTokens("openai", "us-east-1", -10, time.Second)
	router.RecordOutputTokens("openai", "us-east-1", 100, 0)
	router.RecordOutputTokens("openai", "us-east-1", 100, -time.Second)
	assert.Nil(t, router.GetEndpointMetrics(ep))

	// First valid sample seeds ThroughputTPS directly.
	router.RecordOutputTokens("openai", "us-east-1", 100, 1*time.Second)
	m := router.GetEndpointMetrics(ep)
	assert.NotNil(t, m)
	assert.InDelta(t, 100.0, m.ThroughputTPS, 1e-6)
	assert.Equal(t, 0.0, m.ThroughputRPM)

	// Subsequent samples apply rolling EMA (alpha = 0.2): 100*0.8 + 200*0.2 = 120.
	router.RecordOutputTokens("openai", "us-east-1", 400, 2*time.Second)
	m = router.GetEndpointMetrics(ep)
	assert.InDelta(t, 120.0, m.ThroughputTPS, 1e-6)

	// Invalid sample must not overwrite or zero existing ThroughputTPS.
	router.RecordOutputTokens("openai", "us-east-1", 0, time.Second)
	assert.InDelta(t, 120.0, router.GetEndpointMetrics(ep).ThroughputTPS, 1e-6)

	// RecordRequestResult tracks ThroughputRPM independently without clobbering ThroughputTPS.
	router.RecordRequestResult(ep, 50*time.Millisecond, 0.001, true, "")
	time.Sleep(5 * time.Millisecond)
	router.RecordRequestResult(ep, 50*time.Millisecond, 0.001, true, "")
	m = router.GetEndpointMetrics(ep)
	assert.Greater(t, m.ThroughputRPM, 0.0)
	assert.InDelta(t, 120.0, m.ThroughputTPS, 1e-6)

	// Concurrent RecordOutputTokens + RecordRequestResult + GetEndpointMetrics must be race-free.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				router.RecordOutputTokens("openai", "us-east-1", 150+id, 500*time.Millisecond)
				router.RecordRequestResult(ep, 20*time.Millisecond, 0.001, true, "")
				snap := router.GetEndpointMetrics(ep)
				assert.NotNil(t, snap)
				assert.Greater(t, snap.ThroughputTPS, 0.0)
			}
		}(g)
	}
	wg.Wait()
}

func TestRouter_SetCircuitBreakersIntegration(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	cfg := DefaultRoutingConfig()
	cfg.Strategy = StrategyLatency
	cfg.CircuitBreaker = &CircuitBreakerConfig{
		FailureThreshold: 2,
		SuccessThreshold: 1,
		Timeout:          30 * time.Second,
	}
	router := NewRouter(cfg, nil, logger)

	clk := newFakeClock(time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC))
	reg := NewCircuitBreakerRegistry(BreakerConfig{
		Enabled:             true,
		FailureThreshold:    2,
		SuccessThreshold:    1,
		OpenTimeout:         30 * time.Second,
		HalfOpenMaxInFlight: 1,
	})
	reg.now = clk.Now
	router.SetCircuitBreakers(reg)
	assert.Equal(t, reg, router.CircuitBreakers())

	epFast := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
		Latency:  10 * time.Millisecond,
	}
	epSlow := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-west-2"},
		Latency:  200 * time.Millisecond,
	}
	endpoints := []*EndpointStatus{epFast, epSlow}
	req := &openai.ChatCompletionRequest{Model: "gpt-5.4"}

	// 1. Repeated 400/429 failures via RecordRequestResult MUST NOT trip legacy CircuitState
	//    when a hardened CircuitBreakerRegistry is attached!
	for i := 0; i < 5; i++ {
		router.RecordRequestResult(epFast, 15*time.Millisecond, 0.001, false, "429 rate limited")
	}
	selected, err := router.RouteRequest(context.Background(), endpoints, req)
	assert.NoError(t, err)
	assert.Equal(t, epFast, selected, "wired CircuitBreakerRegistry must stay closed despite RecordRequestResult failures")
	router.ReleaseConnection("openai", "us-east-1")

	// 2. Tripping CircuitBreakerRegistry excludes epFast in RouteRequest.
	reg.RecordFailure("openai", "us-east-1")
	reg.RecordFailure("openai", "us-east-1")
	assert.Equal(t, BreakerOpen, reg.State("openai", "us-east-1"))
	assert.Equal(t, CircuitOpen, router.GetEndpointMetrics(epFast).CircuitState)

	selected, err = router.RouteRequest(context.Background(), endpoints, req)
	assert.NoError(t, err)
	assert.Equal(t, epSlow, selected, "open breaker in registry must exclude epFast")
	router.ReleaseConnection("openai", "us-west-2")

	// 3. Advancing past OpenTimeout makes epFast routable WITHOUT stealing its HalfOpen probe slot!
	clk.Advance(30 * time.Second)
	selected, err = router.RouteRequest(context.Background(), endpoints, req)
	assert.NoError(t, err)
	assert.Equal(t, epFast, selected)
	router.ReleaseConnection("openai", "us-east-1")
	assert.True(t, reg.Allow("openai", "us-east-1"), "RouteRequest filtering must not consume HalfOpen probe slot")
	reg.ReleaseProbe("openai", "us-east-1")

	// 4. ResetCircuitBreaker resets BOTH the registry and legacy metrics cleanly.
	reg.RecordFailure("openai", "us-east-1")
	assert.Equal(t, BreakerOpen, reg.State("openai", "us-east-1"))
	assert.True(t, router.ResetCircuitBreaker("openai", "us-east-1"))
	assert.Equal(t, BreakerClosed, reg.State("openai", "us-east-1"))
	assert.Equal(t, CircuitClosed, router.GetEndpointMetrics(epFast).CircuitState)
}

func TestRouter_RouteByCostProviderAware(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{Strategy: StrategyCost}, nil, logger)

	epCloud := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"},
		Latency:  20 * time.Millisecond,
	}
	epLocal := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "ollama", region: "local"},
		Latency:  100 * time.Millisecond,
	}
	msg := "Explain distributed consensus algorithms in detail."
	req := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &msg}},
		},
	}

	selected, err := router.RouteRequest(context.Background(), []*EndpointStatus{epCloud, epLocal}, req)
	assert.NoError(t, err)
	assert.Equal(t, epLocal, selected, "routeByCost must use provider-scoped pricing and select zero-cost local provider")
	router.ReleaseConnection("ollama", "local")
}

func TestRouter_ConcurrentHotPathRace(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{Strategy: StrategyLeastConnections}, nil, logger)
	reg := NewCircuitBreakerRegistry(BreakerConfig{Enabled: true, FailureThreshold: 100})
	router.SetCircuitBreakers(reg)

	endpoints := []*EndpointStatus{
		{Endpoint: &mockEndpoint{provider: "openai", region: "us-east-1"}, Latency: 20 * time.Millisecond},
		{Endpoint: &mockEndpoint{provider: "anthropic", region: "us-west-2"}, Latency: 30 * time.Millisecond},
		{Endpoint: &mockEndpoint{provider: "vertex", region: "us-central1"}, Latency: 40 * time.Millisecond},
	}
	req := &openai.ChatCompletionRequest{Model: "gpt-5.4"}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				ep, err := router.RouteRequest(context.Background(), endpoints, req)
				assert.NoError(t, err)
				if (id+i)%3 == 0 {
					router.ReleaseConnection(ep.Endpoint.Provider(), ep.Endpoint.Region())
				} else {
					router.RecordRequestResult(ep, 25*time.Millisecond, 0.002, true, "")
				}
			}
		}(g)
	}
	wg.Wait()

	for _, ep := range endpoints {
		m := router.GetEndpointMetrics(ep)
		if m != nil {
			assert.Equal(t, int64(0), m.ActiveConnections)
		}
	}
}

func TestRouter_LockFreeMetricsConcurrency(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	router := NewRouter(&RoutingConfig{
		Strategy:          StrategyPerformanceBased,
		LatencyWeight:     0.4,
		SuccessRateWeight: 0.3,
		LoadWeight:        0.2,
		CostWeight:        0.1,
	}, nil, logger)
	reg := NewCircuitBreakerRegistry(BreakerConfig{Enabled: true, FailureThreshold: 1000})
	router.SetCircuitBreakers(reg)

	ep := &EndpointStatus{
		Endpoint: &mockEndpoint{provider: "openai", region: "openai"},
		Latency:  20 * time.Millisecond,
	}

	const workers = 16
	const perWorker = 100
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				success := (i % 10) != 0
				router.RecordRequestResult(ep, time.Duration(10+i%40)*time.Millisecond, 0.001, success, "")
				router.RecordTokenUsage("openai", "openai", 50)
				router.RecordOutputTokens("openai", "openai", 25, 250*time.Millisecond)
				if i%20 == 0 {
					_ = router.AdaptiveHedgeDelay("openai", "openai", 100*time.Millisecond)
					if snap := router.GetEndpointMetrics(ep); snap != nil {
						_ = snap.P50Latency()
						_ = snap.P95Latency()
					}
				}
			}
		}(g)
	}
	wg.Wait()

	m := router.GetEndpointMetrics(ep)
	assert.NotNil(t, m)
	assert.Equal(t, int64(workers*perWorker), m.TotalRequests)
	assert.Equal(t, int64(workers*perWorker*9/10), m.SuccessfulRequests)
	assert.Equal(t, int64(workers*perWorker/10), m.FailedRequests)
	assert.Greater(t, m.P50Latency(), time.Duration(0))
	assert.Greater(t, m.P95Latency(), time.Duration(0))
	assert.Greater(t, m.ThroughputTPM, 0.0)
	assert.Greater(t, m.ThroughputTPS, 0.0)
}
