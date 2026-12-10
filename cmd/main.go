package main

import (
	"net/http"
	"os"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/app"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/server"
)

// Build-time metadata injected via ldflags (-X main.version=... -X main.commit=...).
var (
	version = "dev"
	commit  = "none"
)

type serveOptions = app.ServeOptions

// autoDiscoverTimeout bounds provider detection for `ogem doctor` / `ogem env`.
const autoDiscoverTimeout = 2 * time.Second

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func run(configPath string, sugar *zap.SugaredLogger) error {
	return runServe(serveOptions{ConfigPath: configPath}, sugar)
}

func runServe(opts serveOptions, sugar *zap.SugaredLogger) error {
	return app.Serve(opts, sugar)
}

func loadOrDiscoverConfig(configPath string, autoDiscover, detectLocal bool, portOverride int, logger *zap.SugaredLogger) (*config.Config, bool, []config.DetectedProvider, error) {
	return app.LoadOrDiscoverConfig(configPath, autoDiscover, detectLocal, portOverride, logger)
}

func buildHandler(proxy *server.ModelProxy, cfg *config.Config) http.Handler {
	return app.BuildHandler(proxy, cfg)
}
