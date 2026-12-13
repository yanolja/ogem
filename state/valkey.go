package state

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/valkey-io/valkey-go"
)

var (
	_ Manager         = (*ValkeyManager)(nil)
	_ RateLimitPeeker = (*ValkeyManager)(nil)
	_ CacheDeleter    = (*ValkeyManager)(nil)
	_ EndpointEnabler = (*ValkeyManager)(nil)
)

type ValkeyManager struct {
	client valkey.Client
}

func NewValkeyManager(client valkey.Client) *ValkeyManager {
	return &ValkeyManager{client: client}
}

func durationToPositiveMillis(d time.Duration) int64 {
	ms := d.Milliseconds()
	if ms < 1 {
		return 1
	}
	return ms
}

func valkeyDisabledKey(provider, region, model string) string {
	return "ogem:disabled:" + provider + ":" + region + ":" + model
}

func (r *ValkeyManager) Allow(ctx context.Context, provider string, region string, model string, interval time.Duration) (bool, time.Duration, error) {
	key := valkeyDisabledKey(provider, region, model)

	script := `
		local current_time_micro = redis.call('TIME')[1] * 1000000 + redis.call('TIME')[2]
		local disabled_until_micro = redis.call('GET', KEYS[1])

		if not disabled_until_micro or tonumber(disabled_until_micro) <= current_time_micro then
			local new_disabled_until_micro = current_time_micro + tonumber(ARGV[1]) * 1000
			redis.call('SET', KEYS[1], new_disabled_until_micro)
			redis.call('PEXPIRE', KEYS[1], ARGV[1])
			return {1}
		else
			return {0, tonumber(disabled_until_micro) - current_time_micro}
		end
	`

	resp := r.client.Do(ctx, r.client.B().Eval().Script(script).Numkeys(1).Key(key).Arg(
		strconv.FormatInt(durationToPositiveMillis(interval), 10),
	).Build())

	result, err := resp.AsIntSlice()
	if err != nil {
		return false, 0, err
	}
	if len(result) == 0 {
		return false, 0, fmt.Errorf("unexpected empty response from valkey allow script")
	}

	if result[0] == 1 {
		return true, 0, nil
	}
	if len(result) < 2 {
		return false, 0, fmt.Errorf("unexpected valkey allow script response length: %d", len(result))
	}
	return false, time.Duration(result[1]) * time.Microsecond, nil
}

// CanAllow reports whether the model in the provider/region is currently
// eligible to be allowed without mutating Valkey state or consuming quota.
func (r *ValkeyManager) CanAllow(ctx context.Context, provider string, region string, model string, interval time.Duration) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	if r == nil || r.client == nil {
		return false, fmt.Errorf("valkey client is not initialized")
	}

	key := valkeyDisabledKey(provider, region, model)

	script := `
		local t = redis.call('TIME')
		local current_time_micro = tonumber(t[1]) * 1000000 + tonumber(t[2])
		local disabled_until_micro = redis.call('GET', KEYS[1])

		if not disabled_until_micro then
			return 1
		end
		local disabled_num = tonumber(disabled_until_micro)
		if not disabled_num then
			return 0
		end
		if disabled_num <= current_time_micro then
			return 1
		end
		return 0
	`

	resp := r.client.Do(ctx, r.client.B().Eval().Script(script).Numkeys(1).Key(key).Build())
	allowed, err := resp.AsInt64()
	if err != nil {
		return false, err
	}
	switch allowed {
	case 1:
		return true, nil
	case 0:
		return false, nil
	default:
		return false, fmt.Errorf("unexpected valkey can_allow script response: %d", allowed)
	}
}

func (r *ValkeyManager) Disable(ctx context.Context, provider string, region string, model string, duration time.Duration) error {
	key := valkeyDisabledKey(provider, region, model)

	script := `
		local current_time_micro = redis.call('TIME')[1] * 1000000 + redis.call('TIME')[2]
		local new_disabled_until_micro = current_time_micro + tonumber(ARGV[1]) * 1000
		redis.call('SET', KEYS[1], new_disabled_until_micro)
		redis.call('PEXPIRE', KEYS[1], ARGV[1])
		return new_disabled_until_micro
	`

	resp := r.client.Do(ctx, r.client.B().Eval().Script(script).Numkeys(1).Key(key).Arg(
		strconv.FormatInt(durationToPositiveMillis(duration), 10),
	).Build())

	return resp.Error()
}

// Enable immediately clears any disabled/cooldown state for provider/region/model.
func (r *ValkeyManager) Enable(ctx context.Context, provider string, region string, model string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if r == nil || r.client == nil {
		return fmt.Errorf("valkey client is not initialized")
	}
	key := valkeyDisabledKey(provider, region, model)
	return r.client.Do(ctx, r.client.B().Del().Key(key).Build()).Error()
}

func (r *ValkeyManager) SaveCache(
	ctx context.Context, key string, value []byte, duration time.Duration,
) error {
	if duration > 0 && duration < time.Second {
		px := time.Duration(durationToPositiveMillis(duration)) * time.Millisecond
		return r.client.Do(
			ctx, r.client.B().Set().
				Key(key).
				Value(valkey.BinaryString(value)).
				Px(px).
				Build(),
		).Error()
	}
	return r.client.Do(
		ctx, r.client.B().Set().
			Key(key).
			Value(valkey.BinaryString(value)).
			Ex(duration).
			Build(),
	).Error()
}

// DeleteCache removes a single cached key from Valkey.
func (r *ValkeyManager) DeleteCache(ctx context.Context, key string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if r == nil || r.client == nil {
		return fmt.Errorf("valkey client is not initialized")
	}
	return r.client.Do(ctx, r.client.B().Del().Key(key).Build()).Error()
}

func (r *ValkeyManager) LoadCache(ctx context.Context, key string) ([]byte, error) {
	valkeyResponse := r.client.Do(ctx, r.client.B().Get().Key(key).Build())
	if err := valkeyResponse.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return nil, nil
		}
		return nil, err
	}
	return valkeyResponse.AsBytes()
}
