package ogem

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProvidersStatus_ForEach_NoSliceAliasingRace(t *testing.T) {
	// Deliberately give defaultModels spare backing-array capacity so that an
	// unsafe append(defaultModels, regionStatus.Models...) would race and
	// overwrite across regions/goroutines.
	defaultModels := make([]*SupportedModel, 1, 8)
	defaultModels[0] = &SupportedModel{Name: "gpt-6.2-sol"}

	providers := ProvidersStatus{
		"openai": {
			Protocol: "openai",
			Regions: map[string]*RegionStatus{
				"default": {
					Models: defaultModels,
				},
				"us-east-1": {
					Models: []*SupportedModel{
						{Name: "claude-sonnet-5-5"},
					},
				},
				"eu-west-1": {
					Models: []*SupportedModel{
						{Name: "gemini-3.8-flash"},
					},
				},
				"ap-northeast-1": {
					Models: nil,
				},
			},
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				seen := make(map[string][]string)
				stopped := providers.ForEach(func(
					provider string,
					providerStatus ProviderStatus,
					region string,
					regionStatus RegionStatus,
					models []*SupportedModel,
				) bool {
					names := make([]string, len(models))
					for idx, m := range models {
						names[idx] = m.Name
					}
					seen[region] = names
					// Mutate the returned slice locally to ensure no shared backing array.
					if len(models) > 0 {
						models[0] = &SupportedModel{Name: "mutated"}
					}
					return false
				})
				assert.False(t, stopped)
				assert.Equal(t, []string{"gpt-6.2-sol", "claude-sonnet-5-5"}, seen["us-east-1"])
				assert.Equal(t, []string{"gpt-6.2-sol", "gemini-3.8-flash"}, seen["eu-west-1"])
				assert.Equal(t, []string{"gpt-6.2-sol"}, seen["ap-northeast-1"])
			}
		}()
	}
	wg.Wait()

	// Default models slice must remain completely untouched.
	require.Len(t, defaultModels, 1)
	assert.Equal(t, "gpt-6.2-sol", defaultModels[0].Name)
}

func TestProvidersStatus_Update(t *testing.T) {
	origModel := &SupportedModel{Name: "gpt-6.2-sol"}
	providers := ProvidersStatus{
		"openai": {
			Regions: map[string]*RegionStatus{
				"us-east-1": {
					Models: []*SupportedModel{origModel},
				},
			},
		},
	}

	err := providers.Update("openai", "us-east-1", func(status *RegionStatus) error {
		assert.Len(t, status.Models, 1)
		status.Latency = 42 * time.Millisecond
		status.Models = nil // read-only; must be ignored
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 42*time.Millisecond, providers["openai"].Regions["us-east-1"].Latency)
	assert.Equal(t, []*SupportedModel{origModel}, providers["openai"].Regions["us-east-1"].Models)
}

func TestProvidersStatus_Update_ErrorAndNewRegion(t *testing.T) {
	providers := ProvidersStatus{
		"openai": {
			Regions: map[string]*RegionStatus{
				"us-east-1": {
					Latency: 10 * time.Millisecond,
					Models:  []*SupportedModel{{Name: "gpt-6.2-sol"}},
				},
			},
		},
	}

	t.Run("provider not found", func(t *testing.T) {
		err := providers.Update("missing", "us-east-1", func(status *RegionStatus) error {
			return nil
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "provider missing not found")
	})

	t.Run("creates new region when missing", func(t *testing.T) {
		now := time.Now().UTC()
		err := providers.Update("openai", "ap-south-1", func(status *RegionStatus) error {
			assert.Empty(t, status.Models)
			status.Latency = 25 * time.Millisecond
			status.LastChecked = now
			return nil
		})
		require.NoError(t, err)
		got := providers["openai"].Regions["ap-south-1"]
		require.NotNil(t, got)
		assert.Equal(t, 25*time.Millisecond, got.Latency)
		assert.Equal(t, now, got.LastChecked)
		assert.Empty(t, got.Models)
	})

	t.Run("callback error discards changes", func(t *testing.T) {
		sentinel := errors.New("probe failed")
		err := providers.Update("openai", "us-east-1", func(status *RegionStatus) error {
			status.Latency = 999 * time.Millisecond
			return sentinel
		})
		require.ErrorIs(t, err, sentinel)
		assert.Equal(t, 10*time.Millisecond, providers["openai"].Regions["us-east-1"].Latency)
	})
}

func TestProvidersStatus_ForEach_EdgeCases(t *testing.T) {
	t.Run("provider without default region and nil region status", func(t *testing.T) {
		providers := ProvidersStatus{
			"custom": {
				Protocol: "openai",
				Regions: map[string]*RegionStatus{
					"nil-region": nil,
					"us-west-2": {
						Models: []*SupportedModel{{Name: "model-a"}},
					},
				},
			},
		}

		seen := make(map[string]int)
		stopped := providers.ForEach(func(
			provider string,
			providerStatus ProviderStatus,
			region string,
			regionStatus RegionStatus,
			models []*SupportedModel,
		) bool {
			assert.Equal(t, "custom", provider)
			seen[region] = len(models)
			return false
		})
		assert.False(t, stopped)
		assert.Equal(t, map[string]int{"nil-region": 0, "us-west-2": 1}, seen)
	})

	t.Run("early stop returns true", func(t *testing.T) {
		providers := ProvidersStatus{
			"openai": {
				Regions: map[string]*RegionStatus{
					"default":   {Models: []*SupportedModel{{Name: "m0"}}},
					"us-east-1": {Models: []*SupportedModel{{Name: "m1"}}},
					"eu-west-1": {Models: []*SupportedModel{{Name: "m2"}}},
				},
			},
		}

		calls := 0
		stopped := providers.ForEach(func(
			provider string,
			providerStatus ProviderStatus,
			region string,
			regionStatus RegionStatus,
			models []*SupportedModel,
		) bool {
			calls++
			return true
		})
		assert.True(t, stopped)
		assert.Equal(t, 1, calls)
	})
}
