package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/oauthpool"
)

const (
	defaultLoginTimeout = 10 * time.Minute
)

// loginSleep waits for d or returns ctx.Err() if cancelled. Overridable in tests
// so RFC 8628 device polling tests run instantaneously without sleeping.
var loginSleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func cmdLogin(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}

	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)

	configPath := fs.String("config", "config.yaml", "path to config file")
	enable := fs.Bool("enable", false, "allow CLI OAuth pool operations even when oauth_pool.enabled is false")
	storeDir := fs.String("store-dir", "", "override encrypted OAuth token store directory (implies --enable)")
	listFlag := fs.Bool("list", false, "list accounts stored in the OAuth pool")
	statusFlag := fs.Bool("status", false, "show OAuth pool health summary")
	removeID := fs.String("remove", "", "remove an account by account ID")
	label := fs.String("label", "", "optional label for the new account")
	proxyURL := fs.String("proxy", "", "optional HTTP/SOCKS5 proxy URL for OAuth & upstream calls")
	flowMode := fs.String("flow", "auto", "OAuth flow mode: auto, pkce, or device")
	noLoopback := fs.Bool("no-loopback", false, "disable localhost callback listener and enter authorization code/URL manually")
	codeInput := fs.String("code", "", "non-interactive authorization code or full callback URL (implies --no-loopback)")
	jsonOut := fs.Bool("json", false, "emit JSON output for --list and --status")

	reordered := reorderFlagsFirst(args, map[string]bool{
		"config":    true,
		"store-dir": true,
		"remove":    true,
		"label":     true,
		"proxy":     true,
		"flow":      true,
		"code":      true,
	})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		return 2
	}

	configExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			configExplicit = true
		}
	})

	actionCount := 0
	if *listFlag {
		actionCount++
	}
	if *statusFlag {
		actionCount++
	}
	if strings.TrimSpace(*removeID) != "" {
		actionCount++
	}
	if fs.NArg() > 0 {
		actionCount++
	}
	if actionCount == 0 {
		_, _ = fmt.Fprintln(stderr, "Error: specify a provider (<claude|codex|copilot|gemini>) or one of --list, --status, --remove <account-id>")
		_, _ = fmt.Fprintln(stderr, "Run 'ogem help' for usage.")
		return 2
	}
	if actionCount > 1 {
		_, _ = fmt.Fprintln(stderr, "Error: provider login, --list, --status, and --remove are mutually exclusive")
		return 2
	}
	if fs.NArg() > 1 {
		_, _ = fmt.Fprintf(stderr, "Error: expected a single provider name, got: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	poolCfg, err := resolveLoginPoolConfig(*configPath, configExplicit, *enable, *storeDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	pool, err := oauthpool.NewPool(poolCfg, oauthpool.WithLogger(zap.NewNop().Sugar()))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to initialize OAuth pool: %v\n", err)
		return 1
	}
	defer func() { _ = pool.Close() }()

	if *listFlag {
		return runLoginList(pool, *jsonOut, stdout, stderr)
	}
	if *statusFlag {
		return runLoginStatus(pool, *jsonOut, stdout, stderr)
	}
	if id := strings.TrimSpace(*removeID); id != "" {
		if err := pool.DeleteAccount(id); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: failed to remove account %q: %v\n", id, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "Removed OAuth account %s\n", id)
		return 0
	}

	prov, err := oauthpool.ParseProviderType(fs.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: unsupported provider %q (expected one of: claude, codex, copilot, gemini)\n", fs.Arg(0))
		return 2
	}

	mode := strings.ToLower(strings.TrimSpace(*flowMode))
	switch mode {
	case "", "auto", oauthpool.FlowTypePKCE, oauthpool.FlowTypeDevice:
	default:
		_, _ = fmt.Fprintf(stderr, "Error: invalid --flow %q (expected auto, pkce, or device)\n", *flowMode)
		return 2
	}

	useDevice := mode == oauthpool.FlowTypeDevice || (mode != oauthpool.FlowTypePKCE && prov == oauthpool.ProviderCopilot)
	if useDevice && prov != oauthpool.ProviderCopilot && prov != oauthpool.ProviderCodex {
		_, _ = fmt.Fprintf(stderr, "Error: provider %q does not support device code flow; use --flow=pkce\n", prov)
		return 2
	}
	if !useDevice && prov == oauthpool.ProviderCopilot {
		_, _ = fmt.Fprintln(stderr, "Error: provider \"copilot\" requires RFC 8628 device code flow; use --flow=device or --flow=auto")
		return 2
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	ctx, cancel := context.WithTimeout(sigCtx, defaultLoginTimeout)
	defer cancel()

	startOpts := oauthpool.AuthStartOptions{
		Label:         strings.TrimSpace(*label),
		ProxyURL:      strings.TrimSpace(*proxyURL),
		StartLoopback: !*noLoopback && strings.TrimSpace(*codeInput) == "",
	}

	if useDevice {
		return runLoginDeviceFlow(ctx, pool, prov, startOpts, stdout, stderr)
	}
	return runLoginPKCEFlow(ctx, pool, prov, startOpts, strings.TrimSpace(*codeInput), stdin, stdout, stderr)
}

func resolveLoginPoolConfig(configPath string, configExplicit, forceEnable bool, storeDirOverride string) (oauthpool.Config, error) {
	trimmedPath := strings.TrimSpace(configPath)
	if trimmedPath == "" {
		trimmedPath = "config.yaml"
	}
	trimmedStoreDir := strings.TrimSpace(storeDirOverride)

	var cfg *config.Config
	if _, statErr := os.Stat(trimmedPath); statErr == nil {
		loaded, err := config.LoadConfig(trimmedPath, zap.NewNop().Sugar())
		if err != nil {
			return oauthpool.Config{}, fmt.Errorf("failed to load config %q: %w", trimmedPath, err)
		}
		cfg = loaded
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return oauthpool.Config{}, fmt.Errorf("failed to stat config %q: %w", trimmedPath, statErr)
	} else if configExplicit {
		return oauthpool.Config{}, fmt.Errorf("config file %q not found", trimmedPath)
	}

	poolCfg := oauthpool.DefaultConfig()
	if cfg != nil && cfg.OAuthPool != nil {
		poolCfg = *cfg.OAuthPool
	}
	if trimmedStoreDir != "" {
		poolCfg.StoreDir = trimmedStoreDir
		poolCfg.Enabled = true
	}
	if forceEnable {
		poolCfg.Enabled = true
	}

	if !poolCfg.Enabled {
		return oauthpool.Config{}, fmt.Errorf(
			"consumer OAuth pool is disabled (oauth_pool.enabled is false); enable oauth_pool.enabled: true in %s or pass --enable / --store-dir <dir> for local CLI login",
			trimmedPath,
		)
	}

	return poolCfg, nil
}

func runLoginList(pool *oauthpool.Pool, jsonOut bool, stdout, stderr io.Writer) int {
	accounts := pool.ListAccounts()
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{
			"enabled":  pool.Enabled(),
			"count":    len(accounts),
			"accounts": accounts,
		}); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: failed to encode account list: %v\n", err)
			return 1
		}
		return 0
	}

	if len(accounts) == 0 {
		_, _ = fmt.Fprintln(stdout, "No OAuth pool accounts configured.")
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tPROVIDER\tEMAIL\tLABEL\tSTATUS\tEXPIRES")
	for _, acct := range accounts {
		exp := "-"
		if !acct.ExpiresAt.IsZero() {
			exp = acct.ExpiresAt.UTC().Format(time.RFC3339)
		}
		email := acct.Email
		if email == "" {
			email = "-"
		}
		lbl := acct.Label
		if lbl == "" {
			lbl = "-"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			acct.ID, acct.Provider, email, lbl, acct.Status, exp)
	}
	_ = tw.Flush()
	return 0
}

func runLoginStatus(pool *oauthpool.Pool, jsonOut bool, stdout, stderr io.Writer) int {
	status := pool.Status()
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(status); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: failed to encode pool status: %v\n", err)
			return 1
		}
		return 0
	}

	_, _ = fmt.Fprintf(stdout, "OAuth Pool Status\n")
	_, _ = fmt.Fprintf(stdout, "  Enabled:            %v\n", status.Enabled)
	_, _ = fmt.Fprintf(stdout, "  Store Dir:          %s\n", pool.Config().StoreDir)
	_, _ = fmt.Fprintf(stdout, "  Selection Strategy: %s\n", status.SelectionStrategy)
	_, _ = fmt.Fprintf(stdout, "  Refresh Ahead:      %s\n", status.RefreshAhead)
	_, _ = fmt.Fprintf(stdout, "  Cooldown Default:   %s\n", status.CooldownDefault)
	_, _ = fmt.Fprintf(stdout, "  Accounts:           total=%d active=%d cooling_down=%d expired=%d disabled=%d error=%d\n",
		status.TotalAccounts, status.ActiveAccounts, status.CoolingDownAccounts,
		status.ExpiredAccounts, status.DisabledAccounts, status.ErrorAccounts)

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "\nPROVIDER\tENDPOINT\tTOTAL\tACTIVE\tCOOLING\tEXPIRED\tDISABLED\tERROR")
	for _, prov := range oauthpool.AllProviders() {
		ph := status.Providers[prov]
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n",
			prov, ph.EndpointName, ph.Total, ph.Active, ph.CoolingDown, ph.Expired, ph.Disabled, ph.Error)
	}
	_ = tw.Flush()
	return 0
}

func runLoginPKCEFlow(
	ctx context.Context,
	pool *oauthpool.Pool,
	prov oauthpool.ProviderType,
	opts oauthpool.AuthStartOptions,
	codeFlag string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	session, err := pool.StartLogin(ctx, prov, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to start %s OAuth login: %v\n", prov, err)
		return 1
	}

	_, _ = fmt.Fprintf(stdout, "Starting %s OAuth login...\n", prov)
	_, _ = fmt.Fprintf(stdout, "Open this URL in your browser to authorize:\n\n  %s\n\n", session.AuthorizeURL)

	if session.LoopbackActive {
		_, _ = fmt.Fprintf(stdout, "Waiting for browser callback on %s ...\n", session.RedirectURI)
		acct, err := pool.Flows().WaitLoopback(ctx, session.SessionID)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: OAuth callback failed: %v\n", err)
			return 1
		}
		pub := acct.ToPublic(nil)
		printLoginSuccess(stdout, &pub)
		return 0
	}

	rawCode := codeFlag
	if rawCode == "" {
		_, _ = fmt.Fprint(stdout, "Paste the authorization code or full callback URL here: ")
		reader := bufio.NewReader(stdin)
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			_, _ = fmt.Fprintf(stderr, "Error: failed to read authorization code: %v\n", readErr)
			return 1
		}
		rawCode = strings.TrimSpace(line)
	}
	if rawCode == "" {
		_, _ = fmt.Fprintln(stderr, "Error: empty authorization code")
		return 1
	}

	pub, err := pool.CompleteLogin(ctx, session.SessionID, rawCode, session.State)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to complete %s OAuth login: %v\n", prov, err)
		return 1
	}
	printLoginSuccess(stdout, pub)
	return 0
}

func runLoginDeviceFlow(
	ctx context.Context,
	pool *oauthpool.Pool,
	prov oauthpool.ProviderType,
	opts oauthpool.AuthStartOptions,
	stdout, stderr io.Writer,
) int {
	session, err := pool.StartDeviceLogin(ctx, prov, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: failed to start %s device login: %v\n", prov, err)
		return 1
	}

	_, _ = fmt.Fprintf(stdout, "Starting %s Device Code login...\n", prov)
	if session.VerificationURIComplete != "" {
		_, _ = fmt.Fprintf(stdout, "Open:      %s\n", session.VerificationURIComplete)
	} else {
		_, _ = fmt.Fprintf(stdout, "Open:      %s\n", session.VerificationURI)
	}
	_, _ = fmt.Fprintf(stdout, "User Code: %s\n", session.UserCode)
	_, _ = fmt.Fprintln(stdout, "Waiting for authorization...")

	interval := time.Duration(session.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}

	for {
		if !session.ExpiresAt.IsZero() && time.Now().UTC().After(session.ExpiresAt) {
			_, _ = fmt.Fprintln(stderr, "Error: device authorization code expired before approval")
			return 1
		}
		if err := loginSleep(ctx, interval); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: login cancelled: %v\n", err)
			return 1
		}

		pub, err := pool.PollDeviceLogin(ctx, session.SessionID)
		if err == nil {
			printLoginSuccess(stdout, pub)
			return 0
		}
		if errors.Is(err, oauthpool.ErrAuthorizationPending) {
			continue
		}
		if errors.Is(err, oauthpool.ErrSlowDown) {
			interval += 5 * time.Second
			continue
		}
		_, _ = fmt.Fprintf(stderr, "Error: %s device login failed: %v\n", prov, err)
		return 1
	}
}

func printLoginSuccess(stdout io.Writer, acct *oauthpool.PublicAccount) {
	if acct == nil {
		return
	}
	_, _ = fmt.Fprintf(stdout, "Successfully authenticated %s account!\n", acct.Provider)
	_, _ = fmt.Fprintf(stdout, "  Account ID: %s\n", acct.ID)
	if acct.Email != "" {
		_, _ = fmt.Fprintf(stdout, "  Email:      %s\n", acct.Email)
	}
	if acct.Label != "" {
		_, _ = fmt.Fprintf(stdout, "  Label:      %s\n", acct.Label)
	}
	if !acct.ExpiresAt.IsZero() {
		_, _ = fmt.Fprintf(stdout, "  Expires At: %s\n", acct.ExpiresAt.UTC().Format(time.RFC3339))
	}
}
