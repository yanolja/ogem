// Package extension lets a distribution of Ogem, a binary that runs the gateway
// through package app, add host integrations without changing Ogem: routes a
// host platform calls, and the host console's own sign-in tokens.
//
// Register the hooks once, before app.Serve.
package extension

import (
	"net/http"
	"sync"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
)

// Hooks are the integration points. A nil field leaves Ogem as it is.
type Hooks struct {
	// Handler wraps the gateway's HTTP handler, for extra routes or middleware.
	// It runs once, when the server starts.
	Handler func(next http.Handler, cfg *config.Config) http.Handler

	// Authenticate accepts bearer tokens that are neither a virtual key nor a
	// master key (a host console's signed JWT, for example).
	Authenticate auth.ExternalAuthenticator
}

var (
	mu    sync.RWMutex
	hooks Hooks
)

// Register sets the hooks, replacing any registered before.
func Register(h Hooks) {
	mu.Lock()
	hooks = h
	mu.Unlock()
}

// Current returns the registered hooks.
func Current() Hooks {
	mu.RLock()
	defer mu.RUnlock()
	return hooks
}
