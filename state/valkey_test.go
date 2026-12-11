package state

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	valkeymock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
)

func TestValkeyManager(t *testing.T) {
	t.Run("Allow method", func(t *testing.T) {
		t.Run("success when not disabled", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockResponse := valkeymock.Result(valkeymock.ValkeyArray(valkeymock.ValkeyInt64(1)))
			mockClient.EXPECT().
				Do(ctx, valkeymock.MatchFn(func(cmd []string) bool {
					return cmd[0] == "EVAL" &&
						cmd[len(cmd)-2] == "ogem:disabled:openai:us-east1:gpt-6.2-sol" &&
						cmd[len(cmd)-1] == "100"
				}, "EVAL script with correct key and interval")).
				Return(mockResponse)

			allowed, wait, err := manager.Allow(
				ctx, "openai", "us-east1", "gpt-6.2-sol", 100*time.Millisecond)

			assert.NoError(t, err)
			assert.True(t, allowed)
			assert.Equal(t, time.Duration(0), wait)
		})

		t.Run("not allowed when disabled", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockResponse := valkeymock.Result(valkeymock.ValkeyArray(
				valkeymock.ValkeyInt64(0),
				valkeymock.ValkeyInt64(50000),
			))

			mockClient.EXPECT().
				Do(ctx, valkeymock.MatchFn(func(cmd []string) bool {
					return cmd[0] == "EVAL" &&
						cmd[len(cmd)-2] == "ogem:disabled:anthropic:us-east1:claude-sonnet-5-5" &&
						cmd[len(cmd)-1] == "100"
				}, "EVAL script with correct key and interval")).
				Return(mockResponse)

			// Parameters here do not matter because the mock response is always
			// the same.
			allowed, wait, err := manager.Allow(
				ctx, "anthropic", "us-east1", "claude-sonnet-5-5", 100*time.Millisecond)

			assert.NoError(t, err)
			assert.False(t, allowed)
			assert.Equal(t, 50*time.Millisecond, wait)
		})

		t.Run("handles error", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, gomock.Any()).
				Return(valkeymock.ErrorResult(fmt.Errorf("redis error")))

			allowed, wait, err := manager.Allow(ctx, "google", "us-central1", "gemini-3.8-flash", 100*time.Millisecond)

			assert.Error(t, err)
			assert.False(t, allowed)
			assert.Equal(t, time.Duration(0), wait)
		})

		t.Run("bounds check empty and short script responses", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, gomock.Any()).
				Return(valkeymock.Result(valkeymock.ValkeyArray()))

			allowed, wait, err := manager.Allow(ctx, "openai", "us-east1", "gpt-6.2-sol", 100*time.Millisecond)
			assert.Error(t, err)
			assert.False(t, allowed)
			assert.Equal(t, time.Duration(0), wait)

			mockClient.EXPECT().
				Do(ctx, gomock.Any()).
				Return(valkeymock.Result(valkeymock.ValkeyArray(valkeymock.ValkeyInt64(0))))

			allowed, wait, err = manager.Allow(ctx, "openai", "us-east1", "gpt-6.2-sol", 100*time.Millisecond)
			assert.Error(t, err)
			assert.False(t, allowed)
			assert.Equal(t, time.Duration(0), wait)
		})

		t.Run("clamps sub-millisecond durations to 1ms", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, valkeymock.MatchFn(func(cmd []string) bool {
					return cmd[0] == "EVAL" && cmd[len(cmd)-1] == "1"
				}, "EVAL Allow clamped to 1ms")).
				Return(valkeymock.Result(valkeymock.ValkeyArray(valkeymock.ValkeyInt64(1))))

			allowed, _, err := manager.Allow(ctx, "google", "us-central1", "gemini-3.8-flash", 500*time.Microsecond)
			assert.NoError(t, err)
			assert.True(t, allowed)

			mockClient.EXPECT().
				Do(ctx, valkeymock.MatchFn(func(cmd []string) bool {
					return cmd[0] == "EVAL" && cmd[len(cmd)-1] == "1"
				}, "EVAL Disable clamped to 1ms")).
				Return(valkeymock.Result(valkeymock.ValkeyInt64(1000)))

			err = manager.Disable(ctx, "google", "us-central1", "gemini-3.8-flash", 250*time.Microsecond)
			assert.NoError(t, err)
		})
	})

	t.Run("CanAllow method", func(t *testing.T) {
		t.Run("returns true when eligible and executes strictly read-only script", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			var peeker RateLimitPeeker = NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, valkeymock.MatchFn(func(cmd []string) bool {
					if len(cmd) < 4 || cmd[0] != "EVAL" {
						return false
					}
					script := strings.ToUpper(cmd[1])
					// Must inspect TIME + GET without mutating state via SET/PEXPIRE/DEL.
					return cmd[2] == "1" &&
						cmd[3] == "ogem:disabled:openai:us-east1:gpt-6.2-sol" &&
						strings.Contains(script, "TIME") &&
						strings.Contains(script, "GET") &&
						!strings.Contains(script, "SET") &&
						!strings.Contains(script, "PEXPIRE") &&
						!strings.Contains(script, "DEL")
				}, "read-only EVAL script with correct key")).
				Return(valkeymock.Result(valkeymock.ValkeyInt64(1))).
				Times(3)

			// Repeated CanAllow calls must all succeed without mutating Valkey state.
			for i := 0; i < 3; i++ {
				allowed, err := peeker.CanAllow(ctx, "openai", "us-east1", "gpt-6.2-sol", 100*time.Millisecond)
				assert.NoError(t, err)
				assert.True(t, allowed)
			}
		})

		t.Run("returns false when rate-limited or disabled", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, valkeymock.MatchFn(func(cmd []string) bool {
					return len(cmd) >= 4 &&
						cmd[0] == "EVAL" &&
						cmd[3] == "ogem:disabled:anthropic:us-east1:claude-sonnet-5-5"
				}, "read-only EVAL script for disabled key")).
				Return(valkeymock.Result(valkeymock.ValkeyInt64(0)))

			allowed, err := manager.CanAllow(ctx, "anthropic", "us-east1", "claude-sonnet-5-5", 100*time.Millisecond)
			assert.NoError(t, err)
			assert.False(t, allowed)
		})

		t.Run("handles errors, unexpected responses, canceled context, and nil client", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			// Valkey error fails closed.
			mockClient.EXPECT().
				Do(ctx, gomock.Any()).
				Return(valkeymock.ErrorResult(fmt.Errorf("valkey unreachable")))

			allowed, err := manager.CanAllow(ctx, "google", "us-central1", "gemini-3.8-flash", 100*time.Millisecond)
			assert.Error(t, err)
			assert.False(t, allowed)

			// Unexpected response code fails closed.
			mockClient.EXPECT().
				Do(ctx, gomock.Any()).
				Return(valkeymock.Result(valkeymock.ValkeyInt64(99)))

			allowed, err = manager.CanAllow(ctx, "google", "us-central1", "gemini-3.8-flash", 100*time.Millisecond)
			assert.Error(t, err)
			assert.False(t, allowed)

			// Canceled context fails closed without calling client.Do.
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			allowed, err = manager.CanAllow(canceledCtx, "google", "us-central1", "gemini-3.8-flash", 100*time.Millisecond)
			assert.ErrorIs(t, err, context.Canceled)
			assert.False(t, allowed)

			// Nil manager / nil client fails closed.
			var nilManager *ValkeyManager
			allowed, err = nilManager.CanAllow(ctx, "google", "us-central1", "gemini-3.8-flash", 100*time.Millisecond)
			assert.Error(t, err)
			assert.False(t, allowed)

			emptyManager := NewValkeyManager(nil)
			allowed, err = emptyManager.CanAllow(ctx, "google", "us-central1", "gemini-3.8-flash", 100*time.Millisecond)
			assert.Error(t, err)
			assert.False(t, allowed)
		})
	})

	t.Run("Cache operations", func(t *testing.T) {
		t.Run("SaveCache success", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("SET", "test-key", "test-value", "EX", "1")).
				Return(valkeymock.Result(valkeymock.ValkeyString("OK")))

			err := manager.SaveCache(ctx, "test-key", []byte("test-value"), time.Second)
			assert.NoError(t, err)
		})

		t.Run("SaveCache uses PX for sub-second durations", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("SET", "k-1ms", "v1", "PX", "1")).
				Return(valkeymock.Result(valkeymock.ValkeyString("OK")))
			assert.NoError(t, manager.SaveCache(ctx, "k-1ms", []byte("v1"), time.Millisecond))

			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("SET", "k-250ms", "v2", "PX", "250")).
				Return(valkeymock.Result(valkeymock.ValkeyString("OK")))
			assert.NoError(t, manager.SaveCache(ctx, "k-250ms", []byte("v2"), 250*time.Millisecond))

			// Sub-millisecond positive duration clamps to 1ms instead of 0.
			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("SET", "k-subms", "v3", "PX", "1")).
				Return(valkeymock.Result(valkeymock.ValkeyString("OK")))
			assert.NoError(t, manager.SaveCache(ctx, "k-subms", []byte("v3"), 500*time.Microsecond))
		})

		t.Run("DeleteCache and Enable send DEL commands", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			var deleter CacheDeleter = manager
			var enabler EndpointEnabler = manager
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("DEL", "cache-key-1")).
				Return(valkeymock.Result(valkeymock.ValkeyInt64(1)))
			assert.NoError(t, deleter.DeleteCache(ctx, "cache-key-1"))

			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("DEL", "ogem:disabled:openai:us-east-1:gpt-5.4")).
				Return(valkeymock.Result(valkeymock.ValkeyInt64(1)))
			assert.NoError(t, enabler.Enable(ctx, "openai", "us-east-1", "gpt-5.4"))

			// Canceled context & nil client fail closed.
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			assert.ErrorIs(t, deleter.DeleteCache(canceledCtx, "k"), context.Canceled)
			assert.ErrorIs(t, enabler.Enable(canceledCtx, "p", "r", "m"), context.Canceled)

			nilClientMgr := NewValkeyManager(nil)
			assert.Error(t, nilClientMgr.DeleteCache(ctx, "k"))
			assert.Error(t, nilClientMgr.Enable(ctx, "p", "r", "m"))
		})

		t.Run("LoadCache success", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			expectedValue := []byte("test-value")
			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("GET", "test-key")).
				Return(valkeymock.Result(valkeymock.ValkeyBlobString(string(expectedValue))))

			value, err := manager.LoadCache(ctx, "test-key")
			assert.NoError(t, err)
			assert.Equal(t, expectedValue, value)
		})

		t.Run("LoadCache handles nil value", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("GET", "test-key")).
				Return(valkeymock.Result(valkeymock.ValkeyNil()))

			value, err := manager.LoadCache(ctx, "test-key")
			assert.NoError(t, err)
			assert.Nil(t, value)
		})
	})

	t.Run("Edge cases", func(t *testing.T) {
		t.Run("context cancellation", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			mockClient.EXPECT().
				Do(ctx, gomock.Any()).
				Return(valkeymock.ErrorResult(context.Canceled))

			err := manager.SaveCache(ctx, "test-key", []byte("test-value"), time.Second)
			assert.Error(t, err)
			assert.Equal(t, context.Canceled, err)
		})

		t.Run("zero duration", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			mockClient.EXPECT().
				Do(ctx, valkeymock.Match("SET", "test-key", "test-value", "EX", "0")).
				Return(valkeymock.Result(valkeymock.ValkeyString("OK")))

			err := manager.SaveCache(ctx, "test-key", []byte("test-value"), 0)
			assert.NoError(t, err)
		})

		t.Run("large values", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockClient := valkeymock.NewClient(ctrl)
			manager := NewValkeyManager(mockClient)
			ctx := context.Background()

			largeValue := make([]byte, 1024*1024) // 1MB
			mockClient.EXPECT().
				Do(ctx, valkeymock.MatchFn(func(cmd []string) bool {
					return cmd[0] == "SET" &&
						cmd[1] == "test-key" &&
						len(cmd[2]) == 1024*1024 &&
						cmd[3] == "EX" &&
						cmd[4] == "1"
				}, "SET with large value")).
				Return(valkeymock.Result(valkeymock.ValkeyString("OK")))

			err := manager.SaveCache(ctx, "test-key", largeValue, time.Second)
			assert.NoError(t, err)
		})
	})
}
