package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/gateway"
	"github.com/yanolja/ogem/migrate"
)

const (
	defaultRunListenAddr    = "127.0.0.1:0"
	runShutdownTimeout      = 5 * time.Second
	exitCodeCommandNotFound = 127
)

func cmdRun(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return cmdRunContext(context.Background(), args, stdin, stdout, stderr)
}

func cmdRunContext(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)

	configPath := fs.String("config", "config.yaml", "path to config YAML file")
	autoDiscover := fs.Bool("auto", false, "force zero-config environment auto-discovery")
	detectLocal := fs.Bool("detect-local", false, "probe local inference engines (ollama, lmstudio, vllm, sglang)")
	targetFlag := fs.String("target", "all", "client env vars to inject: all, claude-code, codex, gemini-cli, openai, openrouter, cursor")
	listenFlag := fs.String("listen", defaultRunListenAddr, "loopback listen address for ephemeral proxy")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		return 2
	}
	if fs.NArg() == 0 || strings.TrimSpace(fs.Arg(0)) == "" {
		_, _ = fmt.Fprintln(stderr, "Error: missing command to run (usage: ogem run [flags] -- <command> [args...])")
		return 2
	}

	target, err := migrate.ParseClientTarget(*targetFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}

	listenAddr := strings.TrimSpace(*listenFlag)
	if listenAddr == "" {
		listenAddr = defaultRunListenAddr
	}
	if _, port, splitErr := net.SplitHostPort(listenAddr); splitErr != nil || strings.TrimSpace(port) == "" {
		_, _ = fmt.Fprintf(stderr, "Error: invalid --listen address %q: expected host:port\n", listenAddr)
		return 2
	}

	cmdName := fs.Arg(0)
	cmdArgs := fs.Args()[1:]
	cmdPath, err := exec.LookPath(cmdName)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: command not found: %q: %v\n", cmdName, err)
		return exitCodeCommandNotFound
	}

	// Keep logging silent by default so server logs never corrupt interactive CLI/TUI output.
	logger := zap.NewNop().Sugar()

	cfg, _, _, err := loadOrDiscoverConfig(*configPath, *autoDiscover, *detectLocal, 0, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to load config: %v\n", err)
		return 1
	}

	sessionKey, err := resolveRunSessionKey(cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	gw, err := gateway.NewBuilder().
		WithConfig(cfg).
		WithListenAddr(listenAddr).
		WithLogger(logger).
		WithDisablePingLoop(true).
		WithDisableTracing(true).
		Build(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to initialize ephemeral gateway: %v\n", err)
		return 1
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), runShutdownTimeout)
		defer closeCancel()
		_ = gw.Close(closeCtx)
	}()

	gwURL, err := gw.Start(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to start ephemeral gateway: %v\n", err)
		return 1
	}

	injectVars, err := migrate.ClientEnvVars(migrate.ClientEnvOptions{
		BaseURL: gwURL,
		APIKey:  sessionKey,
		Target:  target,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to build client environment: %v\n", err)
		return 1
	}

	mergedEnv := mergeEnv(os.Environ(), injectVars)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	// #nosec G204 -- intentional user-invoked CLI subprocess wrapper (ogem run -- <cmd>)
	cmd := exec.CommandContext(ctx, cmdPath, cmdArgs...)
	cmd.Env = mergedEnv
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to start %q: %v\n", cmdName, err)
		return 1
	}

	waitDone := make(chan struct{})
	var sigWG sync.WaitGroup
	sigWG.Add(1)
	go func() {
		defer sigWG.Done()
		forwardChildSignals(sigCh, waitDone, cmd.Process)
	}()

	waitErr := cmd.Wait()
	close(waitDone)
	signal.Stop(sigCh)
	sigWG.Wait()

	return exitCodeFromError(waitErr, stderr)
}

func resolveRunSessionKey(cfg *config.Config) (string, error) {
	if existing := strings.TrimSpace(cfg.OgemApiKey); existing != "" {
		cfg.OgemApiKey = existing
		return existing, nil
	}
	if cfg.AllowUnauthenticated {
		return "", nil
	}
	sessionKey, err := migrate.GenerateSecretToken("ogem_run_")
	if err != nil {
		return "", fmt.Errorf("failed to generate ephemeral session key: %w", err)
	}
	cfg.OgemApiKey = sessionKey
	return sessionKey, nil
}

// mergeEnv merges overrides onto base ("KEY=VALUE" entries), replacing any
// existing matching keys without mutating base or introducing duplicate keys.
func mergeEnv(base []string, overrides []migrate.EnvVar) []string {
	overrideKeys := make(map[string]struct{}, len(overrides))
	dedupOverrides := make([]migrate.EnvVar, 0, len(overrides))
	indexByName := make(map[string]int, len(overrides))
	for _, ov := range overrides {
		if ov.Name == "" {
			continue
		}
		overrideKeys[ov.Name] = struct{}{}
		if idx, exists := indexByName[ov.Name]; exists {
			dedupOverrides[idx] = ov
		} else {
			indexByName[ov.Name] = len(dedupOverrides)
			dedupOverrides = append(dedupOverrides, ov)
		}
	}

	merged := make([]string, 0, len(base)+len(dedupOverrides))
	for _, entry := range base {
		if key, _, ok := strings.Cut(entry, "="); ok {
			if _, replaced := overrideKeys[key]; replaced {
				continue
			}
		}
		merged = append(merged, entry)
	}
	for _, ov := range dedupOverrides {
		merged = append(merged, ov.Name+"="+ov.Value)
	}
	return merged
}

func forwardChildSignals(sigCh <-chan os.Signal, done <-chan struct{}, proc *os.Process) {
	if proc == nil {
		return
	}
	for {
		select {
		case <-done:
			return
		case sig, ok := <-sigCh:
			if !ok {
				return
			}
			_ = proc.Signal(sig)
		}
	}
}

func exitCodeFromError(err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
		return 1
	}
	_, _ = fmt.Fprintf(stderr, "Error: command failed: %v\n", err)
	return 1
}
