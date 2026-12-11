package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
)

// DefaultWatcherDebounce is the default debounce window coalescing rapid write
// bursts (such as editor save-and-rename sequences) before reloading config.
const DefaultWatcherDebounce = 300 * time.Millisecond

var (
	// ErrInvalidWatcherConfig indicates WatcherConfig is missing required fields.
	ErrInvalidWatcherConfig = errors.New("invalid config watcher configuration")
	// ErrWatcherAlreadyStarted indicates Start was called while already running.
	ErrWatcherAlreadyStarted = errors.New("config watcher already started")
)

// WatcherConfig configures ConfigWatcher hot-reload behavior.
type WatcherConfig struct {
	// ConfigPath is the path to the YAML configuration file to watch.
	ConfigPath string
	// Debounce coalesces rapid filesystem write events before triggering a
	// reload (default DefaultWatcherDebounce = 300ms).
	Debounce time.Duration
	// Logger receives structured hot-reload telemetry. Defaults to a no-op logger.
	Logger *zap.SugaredLogger
	// OnReload is invoked sequentially whenever the watched file's SHA-256
	// content hash changes. Panics and errors are caught and logged so an
	// invalid YAML edit never crashes the server.
	OnReload func(ctx context.Context) error
}

// WatcherStats captures point-in-time counters and state for ConfigWatcher.
type WatcherStats struct {
	Running          bool      `json:"running"`
	ReloadsSucceeded int64     `json:"reloads_succeeded"`
	ReloadsFailed    int64     `json:"reloads_failed"`
	PanicsRecovered  int64     `json:"panics_recovered"`
	NoOpSkipped      int64     `json:"noop_skipped"`
	LastHash         string    `json:"last_hash,omitempty"`
	LastReloadAt     time.Time `json:"last_reload_at,omitempty"`
	LastError        string    `json:"last_error,omitempty"`
}

// ConfigWatcher monitors the parent directory of a configuration file via
// fsnotify so in-place edits, atomic renames (vim/sed/ansible), and Kubernetes
// ConfigMap "..data" symlink swaps all trigger debounced, SHA-256-deduplicated,
// panic-isolated hot reloads.
type ConfigWatcher struct {
	absPath   string
	parentDir string
	debounce  time.Duration
	logger    *zap.SugaredLogger
	onReload  func(ctx context.Context) error

	mu               sync.Mutex
	running          bool
	cancel           context.CancelFunc
	stopCh           chan struct{}
	stopOnce         sync.Once
	fsWatcher        *fsnotify.Watcher
	wg               sync.WaitGroup
	lastHash         string
	reloadsSucceeded int64
	reloadsFailed    int64
	panicsRecovered  int64
	noOpSkipped      int64
	lastReloadAt     time.Time
	lastError        string
}

// NewConfigWatcher validates cfg and creates a ConfigWatcher ready to Start.
func NewConfigWatcher(cfg WatcherConfig) (*ConfigWatcher, error) {
	rawPath := filepath.Clean(cfg.ConfigPath)
	if cfg.ConfigPath == "" || rawPath == "." {
		return nil, fmt.Errorf("%w: config path is required", ErrInvalidWatcherConfig)
	}
	if cfg.OnReload == nil {
		return nil, fmt.Errorf("%w: OnReload callback is required", ErrInvalidWatcherConfig)
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve config path: %w", ErrInvalidWatcherConfig, err)
	}

	debounce := cfg.Debounce
	if debounce <= 0 {
		debounce = DefaultWatcherDebounce
	}

	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	return &ConfigWatcher{
		absPath:   absPath,
		parentDir: filepath.Dir(absPath),
		debounce:  debounce,
		logger:    logger,
		onReload:  cfg.OnReload,
	}, nil
}

// Start begins watching the config file's parent directory in a background
// goroutine. It computes the initial SHA-256 hash before listening so initial
// no-op touches do not cause redundant reloads.
func (w *ConfigWatcher) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.running {
		return ErrWatcherAlreadyStarted
	}

	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create fsnotify watcher: %w", err)
	}
	if err := fsw.Add(w.parentDir); err != nil {
		_ = fsw.Close()
		return fmt.Errorf("watch config parent directory %q: %w", w.parentDir, err)
	}

	// Capture initial SHA-256 hash if file already exists.
	if hash, hashErr := hashFileSHA256(w.absPath); hashErr == nil {
		w.lastHash = hash
	}

	runCtx, cancel := context.WithCancel(ctx)
	w.running = true
	w.cancel = cancel
	w.stopCh = make(chan struct{})
	w.stopOnce = sync.Once{}
	w.fsWatcher = fsw

	w.wg.Add(1)
	go w.loop(runCtx, fsw, w.stopCh)

	w.logger.Infow("Config hot-reload watcher started",
		"config_path", w.absPath,
		"watch_dir", w.parentDir,
		"debounce", w.debounce.String(),
	)
	return nil
}

// Stop terminates the background watcher goroutine and closes the fsnotify
// watcher cleanly, waiting for any in-flight reload to finish. Stop is
// idempotent and safe to call even if Start was never called.
func (w *ConfigWatcher) Stop() error {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return nil
	}
	cancel := w.cancel
	stopCh := w.stopCh
	w.stopOnce.Do(func() {
		close(stopCh)
	})
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.wg.Wait()

	w.mu.Lock()
	w.running = false
	fsw := w.fsWatcher
	w.fsWatcher = nil
	w.cancel = nil
	w.mu.Unlock()

	if fsw != nil {
		if err := fsw.Close(); err != nil && !errors.Is(err, fsnotify.ErrClosed) {
			return err
		}
	}
	return nil
}

// Stats returns a thread-safe snapshot of watcher counters and status.
func (w *ConfigWatcher) Stats() WatcherStats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return WatcherStats{
		Running:          w.running,
		ReloadsSucceeded: w.reloadsSucceeded,
		ReloadsFailed:    w.reloadsFailed,
		PanicsRecovered:  w.panicsRecovered,
		NoOpSkipped:      w.noOpSkipped,
		LastHash:         w.lastHash,
		LastReloadAt:     w.lastReloadAt,
		LastError:        w.lastError,
	}
}

func (w *ConfigWatcher) loop(ctx context.Context, fsw *fsnotify.Watcher, stopCh <-chan struct{}) {
	defer w.wg.Done()
	defer func() {
		w.mu.Lock()
		w.running = false
		w.mu.Unlock()
		_ = fsw.Close()
	}()

	var (
		debounceTimer *time.Timer
		debounceCh    <-chan time.Time
	)

	stopTimer := func() {
		if debounceTimer == nil {
			return
		}
		if !debounceTimer.Stop() {
			select {
			case <-debounceTimer.C:
			default:
			}
		}
		debounceCh = nil
	}
	defer stopTimer()

	armDebounce := func() {
		if debounceTimer == nil {
			debounceTimer = time.NewTimer(w.debounce)
		} else {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceTimer.Reset(w.debounce)
		}
		debounceCh = debounceTimer.C
	}

	for {
		select {
		case <-stopCh:
			return
		case <-ctx.Done():
			return

		case event, ok := <-fsw.Events:
			if !ok {
				return
			}
			if w.isRelevantEvent(event) {
				armDebounce()
			}

		case watchErr, ok := <-fsw.Errors:
			if !ok {
				return
			}
			if watchErr != nil {
				w.logger.Warnw("Config watcher fsnotify error", "error", watchErr)
			}

		case <-debounceCh:
			debounceCh = nil
			w.handleDebouncedChange(ctx)
		}
	}
}

func (w *ConfigWatcher) isRelevantEvent(event fsnotify.Event) bool {
	if !event.Has(fsnotify.Write) &&
		!event.Has(fsnotify.Create) &&
		!event.Has(fsnotify.Rename) &&
		!event.Has(fsnotify.Remove) {
		return false
	}
	cleanName := filepath.Clean(event.Name)
	if cleanName == w.absPath {
		return true
	}
	// Kubernetes ConfigMap volume updates atomically replace the "..data"
	// symlink inside the mounted directory rather than renaming config.yaml.
	if filepath.Base(cleanName) == "..data" {
		return true
	}
	// If config.yaml itself is a symlink to another file in the watched directory,
	// react when that target path changes as well.
	if target, err := os.Readlink(w.absPath); err == nil {
		resolved := target
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(w.parentDir, resolved)
		}
		if filepath.Clean(resolved) == cleanName {
			return true
		}
	}
	return false
}

func (w *ConfigWatcher) handleDebouncedChange(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	hash, err := hashFileSHA256(w.absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			w.logger.Warnw("Watched config file temporarily unavailable; skipping reload", "config_path", w.absPath)
			return
		}
		w.logger.Warnw("Failed to read watched config file for hash check", "config_path", w.absPath, "error", err)
		return
	}

	w.mu.Lock()
	prevHash := w.lastHash
	if hash == prevHash {
		w.noOpSkipped++
		w.mu.Unlock()
		w.logger.Debugw("Config file unchanged (SHA-256 match); skipping reload", "config_path", w.absPath)
		return
	}
	w.mu.Unlock()

	reloadErr, panicked := w.invokeReloadSafely(ctx)

	w.mu.Lock()
	w.lastHash = hash
	w.lastReloadAt = time.Now().UTC()
	switch {
	case panicked:
		w.panicsRecovered++
		w.reloadsFailed++
		w.lastError = reloadErr.Error()
	case reloadErr != nil:
		w.reloadsFailed++
		w.lastError = reloadErr.Error()
	default:
		w.reloadsSucceeded++
		w.lastError = ""
	}
	w.mu.Unlock()

	if panicked {
		w.logger.Errorw("Recovered panic during config hot-reload; keeping prior active configuration",
			"config_path", w.absPath,
			"error", reloadErr,
		)
		return
	}
	if reloadErr != nil {
		w.logger.Errorw("Config hot-reload failed; keeping prior active configuration",
			"config_path", w.absPath,
			"error", reloadErr,
		)
		return
	}

	w.logger.Infow("Config hot-reload succeeded",
		"config_path", w.absPath,
		"sha256", hash[:12],
	)
}

func (w *ConfigWatcher) invokeReloadSafely(ctx context.Context) (err error, panicked bool) {
	defer func() {
		if rec := recover(); rec != nil {
			panicked = true
			err = fmt.Errorf("reload panic: %v", rec)
		}
	}()
	return w.onReload(ctx), false
}

func hashFileSHA256(path string) (string, error) {
	// #nosec G304 -- config path is explicitly configured by the server operator.
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
