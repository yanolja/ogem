package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigWatcherInPlaceAtomicRenameAndDebounce(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("port: 8080\n"), 0o600))

	var reloadCalls atomic.Int32
	var lastContent atomic.Value

	w, err := NewConfigWatcher(WatcherConfig{
		ConfigPath: cfgPath,
		Debounce:   120 * time.Millisecond,
		OnReload: func(_ context.Context) error {
			// #nosec G304 -- reading test temp config file
			b, readErr := os.ReadFile(cfgPath)
			if readErr != nil {
				return readErr
			}
			lastContent.Store(string(b))
			reloadCalls.Add(1)
			return nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, w.Start(context.Background()))
	// Double Start fails cleanly.
	assert.ErrorIs(t, w.Start(context.Background()), ErrWatcherAlreadyStarted)
	defer func() { require.NoError(t, w.Stop()) }()

	// 1. Rapid write burst (8 edits in <20ms) should coalesce into 1 reload!
	for i := 1; i <= 8; i++ {
		require.NoError(t, os.WriteFile(cfgPath, []byte(fmt.Sprintf("port: %d\n", 8080+i)), 0o600))
		time.Sleep(2 * time.Millisecond)
	}
	require.Eventually(t, func() bool {
		return reloadCalls.Load() == 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "port: 8088\n", lastContent.Load())

	// 2. Identical content rewrite (SHA-256 unchanged) MUST be skipped as no-op!
	require.NoError(t, os.WriteFile(cfgPath, []byte("port: 8088\n"), 0o600))
	require.Eventually(t, func() bool {
		return w.Stats().NoOpSkipped >= 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(1), reloadCalls.Load())

	// 3. Atomic save-and-rename (vim/sed/ansible style: write temp file then os.Rename)!
	tmpPath := filepath.Join(dir, ".config.yaml.tmp")
	require.NoError(t, os.WriteFile(tmpPath, []byte("port: 9090\n"), 0o600))
	require.NoError(t, os.Rename(tmpPath, cfgPath))

	require.Eventually(t, func() bool {
		return reloadCalls.Load() == 2
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "port: 9090\n", lastContent.Load())
	assert.Equal(t, int64(2), w.Stats().ReloadsSucceeded)
}

func TestConfigWatcherKubernetesConfigMapSymlinkSwap(t *testing.T) {
	dir := t.TempDir()
	v1Dir := filepath.Join(dir, "..2026_12_11_01")
	v2Dir := filepath.Join(dir, "..2026_12_11_02")
	require.NoError(t, os.MkdirAll(v1Dir, 0o700))
	require.NoError(t, os.MkdirAll(v2Dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(v1Dir, "config.yaml"), []byte("version: 1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(v2Dir, "config.yaml"), []byte("version: 2\n"), 0o600))

	dataLink := filepath.Join(dir, "..data")
	cfgLink := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Symlink("..2026_12_11_01", dataLink))
	require.NoError(t, os.Symlink(filepath.Join("..data", "config.yaml"), cfgLink))

	var sawVersion atomic.Value
	var calls atomic.Int32

	w, err := NewConfigWatcher(WatcherConfig{
		ConfigPath: cfgLink,
		Debounce:   30 * time.Millisecond,
		OnReload: func(_ context.Context) error {
			// #nosec G304 -- reading test temp symlinked config file
			b, err := os.ReadFile(cfgLink)
			if err != nil {
				return err
			}
			sawVersion.Store(string(b))
			calls.Add(1)
			return nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, w.Start(context.Background()))
	defer func() { require.NoError(t, w.Stop()) }()

	// Simulate kubelet atomic ConfigMap update: create ..data_tmp -> v2Dir, rename onto ..data!
	dataTmp := filepath.Join(dir, "..data_tmp")
	require.NoError(t, os.Symlink("..2026_12_11_02", dataTmp))
	require.NoError(t, os.Rename(dataTmp, dataLink))

	require.Eventually(t, func() bool {
		return calls.Load() == 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "version: 2\n", sawVersion.Load())
}

func TestConfigWatcherErrorAndPanicIsolation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("valid: true\n"), 0o600))

	var step atomic.Int32
	w, err := NewConfigWatcher(WatcherConfig{
		ConfigPath: cfgPath,
		Debounce:   25 * time.Millisecond,
		OnReload: func(_ context.Context) error {
			switch step.Add(1) {
			case 1:
				return errors.New("invalid YAML syntax")
			case 2:
				panic("unexpected reload panic")
			default:
				return nil
			}
		},
	})
	require.NoError(t, err)
	require.NoError(t, w.Start(context.Background()))
	defer func() { require.NoError(t, w.Stop()) }()

	// Step 1: failing reload does not kill watcher.
	require.NoError(t, os.WriteFile(cfgPath, []byte("broken: [\n"), 0o600))
	require.Eventually(t, func() bool {
		return w.Stats().ReloadsFailed == 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, w.Stats().LastError, "invalid YAML")

	// Step 2: panicking reload is recovered cleanly.
	require.NoError(t, os.WriteFile(cfgPath, []byte("panic: trigger\n"), 0o600))
	require.Eventually(t, func() bool {
		return w.Stats().PanicsRecovered == 1
	}, 2*time.Second, 10*time.Millisecond)

	// Step 3: subsequent valid edit still reloads cleanly!
	require.NoError(t, os.WriteFile(cfgPath, []byte("valid: restored\n"), 0o600))
	require.Eventually(t, func() bool {
		return w.Stats().ReloadsSucceeded == 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Empty(t, w.Stats().LastError)
}

func TestConfigWatcherValidationLifecycleAndZeroLeak(t *testing.T) {
	_, err := NewConfigWatcher(WatcherConfig{ConfigPath: "", OnReload: func(context.Context) error { return nil }})
	assert.ErrorIs(t, err, ErrInvalidWatcherConfig)

	_, err = NewConfigWatcher(WatcherConfig{ConfigPath: "/tmp/x.yaml", OnReload: nil})
	assert.ErrorIs(t, err, ErrInvalidWatcherConfig)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("ok: true\n"), 0o600))

	base := runtime.NumGoroutine()
	for i := 0; i < 15; i++ {
		w, err := NewConfigWatcher(WatcherConfig{
			ConfigPath: cfgPath,
			Debounce:   20 * time.Millisecond,
			OnReload:   func(context.Context) error { return nil },
		})
		require.NoError(t, err)
		require.NoError(t, w.Start(context.Background()))
		require.NoError(t, w.Stop())
		// Idempotent second Stop.
		require.NoError(t, w.Stop())
	}

	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= base+5
	}, 2*time.Second, 10*time.Millisecond)
}
