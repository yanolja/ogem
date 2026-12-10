package extension

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
)

func TestRegisterReplacesHooks(t *testing.T) {
	t.Cleanup(func() { Register(Hooks{}) })
	assert.Nil(t, Current().Handler)

	Register(Hooks{
		Handler:      func(next http.Handler, _ *config.Config) http.Handler { return next },
		Authenticate: func(*http.Request, string) (*auth.VirtualKey, bool) { return nil, false },
	})
	assert.NotNil(t, Current().Handler)
	assert.NotNil(t, Current().Authenticate)

	Register(Hooks{})
	assert.Nil(t, Current().Handler)
	assert.Nil(t, Current().Authenticate)
}
