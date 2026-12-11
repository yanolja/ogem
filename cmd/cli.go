package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/migrate"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/server"
)

const maxCLIImportBytes = 10 << 20 // 10 MiB

// serveRunner is overridable in package tests so CLI flag parsing for `serve`
// can be verified cleanly without binding a live TCP listener.
var serveRunner = runServe

// runCLI is the unified, os.Exit-free CLI entry point invoked by main().
func runCLI(args []string, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	if len(args) == 0 {
		return cmdServe(nil, stdout, stderr)
	}

	switch args[0] {
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	case "version", "-v", "--version":
		return cmdVersion(stdout)
	case "serve":
		return cmdServe(args[1:], stdout, stderr)
	case "run":
		return cmdRun(args[1:], os.Stdin, stdout, stderr)
	case "init":
		return cmdInit(args[1:], stdout, stderr)
	case "migrate":
		return cmdMigrate(args[1:], stdout, stderr)
	case "env":
		return cmdEnv(args[1:], stdout, stderr)
	case "doctor":
		return cmdDoctor(args[1:], stdout, stderr)
	case "providers":
		return cmdProviders(args[1:], stdout, stderr)
	case "login":
		return cmdLogin(args[1:], os.Stdin, stdout, stderr)
	default:
		if strings.HasPrefix(args[0], "-") {
			return cmdServe(args, stdout, stderr)
		}
		_, _ = fmt.Fprintf(stderr, "Error: unknown command %q\nRun 'ogem help' for usage.\n", args[0])
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `ogem — One-Click Enterprise AI Gateway (137+ providers, OpenAI/Anthropic/Gemini/OpenRouter parity)

Usage:
  ogem [flags]                                Start the gateway server (alias for 'ogem serve')
  ogem serve [flags]                          Start the gateway server
  ogem run [flags] -- <command> [args...]     Run a command against a one-shot in-process ogem proxy
  ogem init [flags]                           Auto-detect providers and generate config.yaml + .env
  ogem migrate --from <source> <file> [flags] Migrate a LiteLLM or CLIProxyAPI config to ogem
  ogem env [flags]                            Print shell-safe client exports (Claude Code, Codex, Gemini CLI, etc.)
  ogem doctor [flags]                         Verify config, providers, storage permissions, and auth mode
  ogem providers [flags]                      List all 137 built-in providers (17 native + 120 compat presets)
  ogem login <provider> [flags]               Manage opt-in consumer OAuth pool accounts (claude, codex, copilot, gemini)
  ogem version                                Print build version, commit, and Go runtime
  ogem help                                   Show this help message

Serve flags:
  --config <path>       Path to config YAML file (default "config.yaml")
  --auto                Force zero-config environment auto-discovery
  --detect-local        Probe local inference engines (ollama, lmstudio, vllm, sglang)
  --watch               Watch config file and hot-reload on changes
  --port <port>         Override HTTP listen port (1-65535)

Run flags:
  --config <path>       Path to config YAML file (default "config.yaml", auto-discovers if missing)
  --auto                Force zero-config environment auto-discovery
  --detect-local        Probe local inference engines (ollama, lmstudio, vllm, sglang)
  --target <name>       Client env vars to inject: all, claude-code, codex, gemini-cli, openai, openrouter, cursor (default "all")
  --listen <addr>       Loopback listen address for ephemeral proxy (default "127.0.0.1:0")

Init flags:
  --output <path>       Output config YAML path (default "config.yaml")
  --env <path>          Output secrets .env path (default ".env")
  --port <port>         Proxy listen port (default 8080)
  --detect-local        Probe local inference engines during init
  --force               Overwrite existing output files

Migrate flags:
  --from <source>       Source format: litellm or cliproxyapi (required)
  --output <path>       Output config YAML path, or "-" for stdout (default "config.yaml")
  --env <path>          Output .env draft path, or "" to skip (default ".env")
  --force               Overwrite existing output files

Env flags:
  --target <name>       Target: all, claude-code, codex, gemini-cli, openai, openrouter, cursor (default "all")
  --url <url>           Proxy base URL (default "http://localhost:8080")
  --key <token>         Client API key (defaults to ${OPEN_GEMINI_API_KEY} reference)
  --shell <shell>       Output shell syntax: sh, fish, powershell (default "sh")

Doctor flags:
  --config <path>       Path to config YAML file (default "config.yaml")
  --auto                Run checks against zero-config auto-discovery
  --detect-local        Probe local inference engines during discovery

Providers flags:
  --category <cat>      Filter by category: enterprise, inference, aggregator, regional, local
  --configured          Show only providers currently detected in environment

Login flags:
  --config <path>       Path to config YAML file (default "config.yaml")
  --enable              Allow CLI OAuth pool login even when oauth_pool.enabled is false
  --store-dir <dir>     Override encrypted OAuth token store directory (implies --enable)
  --list                List all accounts currently stored in the OAuth pool
  --status              Show OAuth pool health summary
  --remove <id>         Remove an account from the OAuth pool by account ID
  --label <text>        Optional human-friendly label for the new account
  --proxy <url>         Optional HTTP/SOCKS5 proxy URL for OAuth & upstream calls
  --flow <mode>         Auth flow: auto, pkce, or device (default "auto")
  --no-loopback         Disable localhost callback listener and paste code/URL manually
  --code <code-or-url>  Non-interactive authorization code or full callback URL (implies --no-loopback)
`)
}

func cmdVersion(stdout io.Writer) int {
	_, _ = fmt.Fprintf(stdout, "ogem %s (commit %s, %s)\n", version, commit, runtime.Version())
	return 0
}

func cmdServe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	configPath := fs.String("config", "config.yaml", "path to config file")
	autoDiscover := fs.Bool("auto", false, "enable zero-config environment auto-discovery")
	detectLocal := fs.Bool("detect-local", false, "probe local inference engines (ollama, lmstudio, vllm, sglang)")
	watch := fs.Bool("watch", false, "watch config file and hot-reload on changes")
	port := fs.Int("port", 0, "override HTTP listen port")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if *port < 0 || *port > 65535 {
		_, _ = fmt.Fprintf(stderr, "Error: invalid --port %d (must be 0..65535)\n", *port)
		return 2
	}

	logger, err := zap.NewProduction()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to initialize logger: %v\n", err)
		return 1
	}
	defer func() { _ = logger.Sync() }()

	err = serveRunner(serveOptions{
		ConfigPath:   *configPath,
		AutoDiscover: *autoDiscover,
		DetectLocal:  *detectLocal,
		Watch:        *watch,
		Port:         *port,
	}, logger.Sugar())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)

	outputPath := fs.String("output", "config.yaml", "path to write starter config.yaml")
	envPath := fs.String("env", ".env", "path to write secrets .env file")
	port := fs.Int("port", 8080, "listen port for ogem proxy")
	detectLocal := fs.Bool("detect-local", false, "probe local inference engines (ollama, lmstudio, vllm, sglang)")
	force := fs.Bool("force", false, "overwrite existing files")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if *port < 1 || *port > 65535 {
		_, _ = fmt.Fprintf(stderr, "Error: invalid --port %d (must be 1..65535)\n", *port)
		return 2
	}

	cfgOut := strings.TrimSpace(*outputPath)
	envOut := strings.TrimSpace(*envPath)
	if cfgOut == "" || envOut == "" {
		_, _ = fmt.Fprintln(stderr, "Error: --output and --env paths must not be empty")
		return 2
	}

	if !*force {
		if err := ensureNotExists(cfgOut); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: %v (pass --force to overwrite)\n", err)
			return 1
		}
		if err := ensureNotExists(envOut); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: %v (pass --force to overwrite)\n", err)
			return 1
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), autoDiscoverTimeout)
	defer cancel()
	_, detected := config.DiscoverConfig(ctx, config.AutoDiscoverOptions{
		DetectLocal: *detectLocal,
	})

	providerNames := make([]string, 0, len(detected))
	for _, d := range detected {
		providerNames = append(providerNames, d.Name)
	}

	clientKey, err := migrate.GenerateSecretToken("ogem_")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to generate client API key: %v\n", err)
		return 1
	}
	masterKey, err := migrate.GenerateSecretToken("ogem_master_")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to generate master API key: %v\n", err)
		return 1
	}

	configYAML, envDraft, err := migrate.GenerateStarterFiles(providerNames, *port, clientKey, masterKey)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to generate starter files: %v\n", err)
		return 1
	}

	if err := writeFileSafe(cfgOut, []byte(configYAML), 0o644, *force); err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to write %s: %v\n", cfgOut, err)
		return 1
	}
	if err := writeFileSafe(envOut, []byte(envDraft), 0o600, *force); err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to write %s: %v\n", envOut, err)
		return 1
	}

	clientExports, err := migrate.GenerateClientEnv(migrate.ClientEnvOptions{
		BaseURL: fmt.Sprintf("http://localhost:%d", *port),
		Target:  migrate.TargetAll,
		Shell:   "sh",
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to generate client exports: %v\n", err)
		return 1
	}

	_, _ = fmt.Fprintf(stdout, "Initialized ogem starter files:\n")
	_, _ = fmt.Fprintf(stdout, "  Config: %s (0644, secret-free)\n", cfgOut)
	_, _ = fmt.Fprintf(stdout, "  Env:    %s (0600, contains generated OPEN_GEMINI_API_KEY & MASTER_API_KEY)\n", envOut)
	if len(providerNames) > 0 {
		_, _ = fmt.Fprintf(stdout, "  Detected providers (%d): %s\n", len(providerNames), strings.Join(providerNames, ", "))
	} else {
		_, _ = fmt.Fprintf(stdout, "  Providers: starter defaults (claude, openai, studio) — add your API keys to %s\n", envOut)
	}
	_, _ = fmt.Fprintf(stdout, "\nQuick start:\n  set -a && source %s && set +a\n  ogem --config %s\n\n", envOut, cfgOut)
	_, _ = fmt.Fprintf(stdout, "Client exports (Claude Code, Codex, Gemini CLI, OpenRouter):\n%s", clientExports)
	return 0
}

func cmdMigrate(args []string, stdout, stderr io.Writer) int {
	reordered := reorderFlagsFirst(args, map[string]bool{
		"from":   true,
		"output": true,
		"env":    true,
	})

	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fromFormat := fs.String("from", "", "source config format: litellm or cliproxyapi")
	outputPath := fs.String("output", "config.yaml", `output config.yaml path, or "-" for stdout`)
	envPath := fs.String("env", ".env", `output .env draft path, or "" to skip`)
	force := fs.Bool("force", false, "overwrite existing files")

	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		return 2
	}

	source := strings.ToLower(strings.TrimSpace(*fromFormat))
	if source != "litellm" && source != "cliproxyapi" {
		_, _ = fmt.Fprintf(stderr, "Error: --from must be 'litellm' or 'cliproxyapi' (got %q)\n", *fromFormat)
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(stderr, "Error: migrate requires exactly one <input-file> argument")
		return 2
	}

	envFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "env" {
			envFlagSet = true
		}
	})

	inputPath := strings.TrimSpace(fs.Arg(0))
	data, err := readBoundedFile(inputPath, maxCLIImportBytes)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to read %s: %v\n", inputPath, err)
		return 1
	}

	var res *migrate.MigrationResult
	switch source {
	case "litellm":
		res, err = migrate.FromLiteLLM(data)
	case "cliproxyapi":
		res, err = migrate.FromCLIProxyAPI(data)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: migration failed: %v\n", err)
		return 1
	}

	cfgOut := strings.TrimSpace(*outputPath)
	envOut := strings.TrimSpace(*envPath)
	writeStdout := cfgOut == "-"
	writeEnv := envOut != "" && (!writeStdout || envFlagSet)

	if !*force {
		if !writeStdout {
			if err := ensureNotExists(cfgOut); err != nil {
				_, _ = fmt.Fprintf(stderr, "Error: %v (pass --force to overwrite)\n", err)
				return 1
			}
		}
		if writeEnv {
			if err := ensureNotExists(envOut); err != nil {
				_, _ = fmt.Fprintf(stderr, "Error: %v (pass --force to overwrite)\n", err)
				return 1
			}
		}
	}

	if writeStdout {
		_, _ = io.WriteString(stdout, res.ConfigYAML)
	} else {
		if err := writeFileSafe(cfgOut, []byte(res.ConfigYAML), 0o644, *force); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: failed to write %s: %v\n", cfgOut, err)
			return 1
		}
	}
	if writeEnv {
		if err := writeFileSafe(envOut, []byte(res.EnvDraft), 0o600, *force); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: failed to write %s: %v\n", envOut, err)
			return 1
		}
	}

	summaryOut := stdout
	if writeStdout {
		summaryOut = stderr
	}
	_, _ = fmt.Fprintln(summaryOut, res.Summary)
	if !writeStdout {
		_, _ = fmt.Fprintf(summaryOut, "Wrote config: %s (0644)\n", cfgOut)
	}
	if writeEnv {
		_, _ = fmt.Fprintf(summaryOut, "Wrote env draft: %s (0600)\n", envOut)
	}
	for _, w := range res.Warnings {
		_, _ = fmt.Fprintf(summaryOut, "Warning: %s\n", w)
	}
	return 0
}

func cmdEnv(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	fs.SetOutput(stderr)

	target := fs.String("target", "all", "client target: all, claude-code, codex, gemini-cli, openai, openrouter, cursor")
	baseURL := fs.String("url", "http://localhost:8080", "ogem proxy base URL")
	apiKey := fs.String("key", "", "ogem API key (optional; defaults to OPEN_GEMINI_API_KEY env ref)")
	shell := fs.String("shell", "sh", "shell syntax: sh, fish, powershell")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	parsedTarget, err := migrate.ParseClientTarget(*target)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}

	out, err := migrate.GenerateClientEnv(migrate.ClientEnvOptions{
		BaseURL: *baseURL,
		APIKey:  *apiKey,
		Target:  parsedTarget,
		Shell:   *shell,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}

	_, _ = io.WriteString(stdout, out)
	return 0
}

func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)

	configPath := fs.String("config", "config.yaml", "path to config file")
	autoDiscover := fs.Bool("auto", false, "check zero-config environment auto-discovery")
	detectLocal := fs.Bool("detect-local", false, "probe local inference engines during discovery")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	failures := 0
	warnings := 0

	cfg, autoDiscovered, detected, err := loadOrDiscoverConfig(*configPath, *autoDiscover, *detectLocal, 0, zap.NewNop().Sugar())
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "[FAIL] Config: %v\n", err)
		_, _ = fmt.Fprintln(stdout, "Doctor: FAILED (1 error, 0 warnings)")
		return 1
	}

	if autoDiscovered {
		_, _ = fmt.Fprintln(stdout, "[PASS] Config: zero-config auto-discovery active")
	} else {
		_, _ = fmt.Fprintf(stdout, "[PASS] Config: loaded %s\n", *configPath)
	}

	providerCount, accountCount := countConfigProvidersAndAccounts(cfg, detected)
	if providerCount > 0 {
		_, _ = fmt.Fprintf(stdout, "[PASS] Providers: %d configured (%d account(s))\n", providerCount, accountCount)
	} else {
		warnings++
		_, _ = fmt.Fprintln(stdout, "[WARN] Providers: 0 configured (set provider API keys in environment or configure providers in config.yaml)")
	}

	// Auth mode audit (never prints secret values).
	if cfg.AllowUnauthenticated {
		warnings++
		_, _ = fmt.Fprintln(stdout, "[WARN] Auth: ALLOW_UNAUTHENTICATED=true (open proxy; disable in production)")
	} else {
		modes := make([]string, 0, 3)
		if strings.TrimSpace(cfg.OgemApiKey) != "" {
			modes = append(modes, "static_key")
		}
		if strings.TrimSpace(cfg.MasterApiKey) != "" {
			modes = append(modes, "master_key")
		}
		if cfg.EnableVirtualKeys {
			modes = append(modes, "virtual_keys")
		}
		if len(modes) == 0 {
			warnings++
			_, _ = fmt.Fprintln(stdout, "[WARN] Auth: fail-closed with no OPEN_GEMINI_API_KEY, MASTER_API_KEY, or virtual keys set (requests will return 401)")
		} else {
			_, _ = fmt.Fprintf(stdout, "[PASS] Auth: fail-closed (%s)\n", strings.Join(modes, ", "))
		}
	}

	// Storage writability checks.
	if fileDir := strings.TrimSpace(cfg.FileStorageDir); fileDir != "" {
		if err := checkDirWritable(fileDir); err != nil {
			failures++
			_, _ = fmt.Fprintf(stdout, "[FAIL] Storage (FILE_STORAGE_DIR=%s): %v\n", fileDir, err)
		} else {
			_, _ = fmt.Fprintf(stdout, "[PASS] Storage (FILE_STORAGE_DIR=%s): writable\n", fileDir)
		}
	}

	if keyStorePath := strings.TrimSpace(cfg.KeyStorePath); keyStorePath != "" {
		if err := checkFilePathWritable(keyStorePath); err != nil {
			failures++
			_, _ = fmt.Fprintf(stdout, "[FAIL] KeyStore (KEY_STORE_PATH=%s): %v\n", keyStorePath, err)
		} else {
			_, _ = fmt.Fprintf(stdout, "[PASS] KeyStore (KEY_STORE_PATH=%s): writable\n", keyStorePath)
		}
	}

	if failures > 0 {
		_, _ = fmt.Fprintf(stdout, "Doctor: FAILED (%d error(s), %d warning(s))\n", failures, warnings)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Doctor: OK (%d warning(s))\n", warnings)
	return 0
}

func cmdProviders(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("providers", flag.ContinueOnError)
	fs.SetOutput(stderr)

	category := fs.String("category", "", "filter by category: enterprise, inference, aggregator, regional, local")
	configuredOnly := fs.Bool("configured", false, "show only providers configured in the current environment")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	catFilter := strings.ToLower(strings.TrimSpace(*category))
	if catFilter != "" {
		switch catFilter {
		case compat.CategoryEnterprise.String(),
			compat.CategoryInference.String(),
			compat.CategoryAggregator.String(),
			compat.CategoryRegional.String(),
			compat.CategoryLocal.String():
		default:
			_, _ = fmt.Fprintf(stderr, "Error: invalid --category %q (expected enterprise, inference, aggregator, regional, or local)\n", *category)
			return 2
		}
	}

	_, detected := config.DiscoverConfig(context.Background(), config.AutoDiscoverOptions{
		DetectLocal: false,
	})
	accountCounts := make(map[string]int, len(detected))
	for _, d := range detected {
		accountCounts[d.Name] = d.AccountCount
	}

	all := server.CatalogProviderSummaries(accountCounts)
	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PROVIDER\tTYPE\tCATEGORY\tZDR\tCONFIGURED\tACCOUNTS")

	shown := 0
	nativeCount := 0
	presetCount := 0
	for _, p := range all {
		if catFilter != "" && p.Category != catFilter {
			continue
		}
		if *configuredOnly && !p.Configured {
			continue
		}
		zdrStr := "no"
		if p.ZDR {
			zdrStr = "yes"
		}
		cfgStr := "no"
		if p.Configured {
			cfgStr = "yes"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", p.Name, p.Type, p.Category, zdrStr, cfgStr, p.Accounts)
		shown++
		if p.Type == "native" {
			nativeCount++
		} else {
			presetCount++
		}
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintf(stdout, "\nTotal: %d provider(s) (%d native, %d compat presets)\n", shown, nativeCount, presetCount)
	return 0
}

func reorderFlagsFirst(args []string, valueFlags map[string]bool) []string {
	flagsPart := make([]string, 0, len(args))
	posPart := make([]string, 0, len(args))

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posPart = append(posPart, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			flagsPart = append(flagsPart, arg)
			name := strings.TrimLeft(arg, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flagsPart = append(flagsPart, args[i])
			}
			continue
		}
		posPart = append(posPart, arg)
	}
	return append(flagsPart, posPart...)
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	cleaned := filepath.Clean(path)
	// #nosec G304 -- cleaned is an operator-supplied CLI input config path
	f, err := os.Open(cleaned)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%q is a directory", cleaned)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum allowed size of %d bytes", maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum allowed size of %d bytes", maxBytes)
	}
	return data, nil
}

func ensureNotExists(path string) error {
	cleaned := filepath.Clean(path)
	if _, err := os.Stat(cleaned); err == nil {
		return fmt.Errorf("file %q already exists", cleaned)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writeFileSafe(path string, data []byte, perm os.FileMode, force bool) error {
	cleaned := filepath.Clean(path)
	if dir := filepath.Dir(cleaned); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}

	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}

	// #nosec G304,G306 -- cleaned is an operator-configured CLI output path; secret .env files always use 0600 while secret-free config.yaml uses 0644
	f, err := os.OpenFile(cleaned, flags, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if force {
		// Enforce target permissions even when overwriting a pre-existing file.
		if err := os.Chmod(cleaned, perm); err != nil {
			return err
		}
	}
	return nil
}

func checkDirWritable(dir string) error {
	cleaned := filepath.Clean(dir)
	probeDir := cleaned
	for {
		info, err := os.Stat(probeDir)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%q is not a directory", probeDir)
			}
			tmp, createErr := os.CreateTemp(probeDir, ".ogem-doctor-*")
			if createErr != nil {
				return createErr
			}
			tmpName := tmp.Name()
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(probeDir)
		if parent == probeDir {
			return err
		}
		probeDir = parent
	}
}

func checkFilePathWritable(filePath string) error {
	cleaned := filepath.Clean(filePath)
	if info, err := os.Stat(cleaned); err == nil {
		if info.IsDir() {
			return fmt.Errorf("%q is a directory, expected file path", cleaned)
		}
		// #nosec G304 -- cleaned is an operator-configured KEY_STORE_PATH checked for writability
		f, openErr := os.OpenFile(cleaned, os.O_WRONLY|os.O_APPEND, 0)
		if openErr != nil {
			return openErr
		}
		_ = f.Close()
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return checkDirWritable(filepath.Dir(cleaned))
}

func countConfigProvidersAndAccounts(cfg *config.Config, detected []config.DetectedProvider) (providers int, accounts int) {
	if len(detected) > 0 {
		totalAccts := 0
		for _, d := range detected {
			totalAccts += d.AccountCount
		}
		return len(detected), totalAccts
	}
	if cfg == nil {
		return 0, 0
	}
	for name := range cfg.Providers {
		providers++
		lower := strings.ToLower(strings.TrimSpace(name))
		if keys := cfg.ProviderAPIKeys[lower]; len(keys) > 0 {
			accounts += len(keys)
		} else {
			accounts++
		}
	}
	return providers, accounts
}
