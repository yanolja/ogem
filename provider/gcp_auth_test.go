package provider

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

func resetSharedGCPAuthForTest(t *testing.T, fn func(context.Context, ...string) (*google.Credentials, error)) {
	t.Helper()
	sharedGCPAuthMu.Lock()
	origFn := findDefaultGoogleCreds
	origCreds := sharedGCPCredsByKey
	origTrans := sharedGCPTransByKey
	origByCreds := sharedGCPTransByCreds
	findDefaultGoogleCreds = fn
	sharedGCPCredsByKey = nil
	sharedGCPTransByKey = nil
	sharedGCPTransByCreds = nil
	sharedGCPAuthMu.Unlock()

	t.Cleanup(func() {
		sharedGCPAuthMu.Lock()
		findDefaultGoogleCreds = origFn
		sharedGCPCredsByKey = origCreds
		sharedGCPTransByKey = origTrans
		sharedGCPTransByCreds = origByCreds
		sharedGCPAuthMu.Unlock()
	})
}

func TestVertexAIBaseURLAndNormalization(t *testing.T) {
	cases := []struct {
		region   string
		wantNorm string
		wantURL  string
	}{
		{"global", "global", "https://aiplatform.googleapis.com"},
		{"GLOBAL", "global", "https://aiplatform.googleapis.com"},
		{"  Global  ", "global", "https://aiplatform.googleapis.com"},
		{"us", "us", "https://aiplatform.us.rep.googleapis.com"},
		{"US", "us", "https://aiplatform.us.rep.googleapis.com"},
		{"eu", "eu", "https://aiplatform.eu.rep.googleapis.com"},
		{"EU", "eu", "https://aiplatform.eu.rep.googleapis.com"},
		{"us-east5", "us-east5", "https://us-east5-aiplatform.googleapis.com"},
		{" us-central1 ", "us-central1", "https://us-central1-aiplatform.googleapis.com"},
		{"europe-west4", "europe-west4", "https://europe-west4-aiplatform.googleapis.com"},
	}

	for _, tc := range cases {
		t.Run(tc.region, func(t *testing.T) {
			assert.Equal(t, tc.wantNorm, NormalizeVertexRegion(tc.region))
			got := VertexAIBaseURL(tc.region)
			assert.Equal(t, tc.wantURL, got)
			assert.NotContains(t, got, "global-aiplatform.googleapis.com")
		})
	}
}

func TestSharedGoogleCredentialsCachingAndTransportReuse(t *testing.T) {
	var discoveryCalls atomic.Int32
	fakeCreds := &google.Credentials{
		ProjectID:   "demo-proj",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "cached-token"}),
	}

	resetSharedGCPAuthForTest(t, func(ctx context.Context, scopes ...string) (*google.Credentials, error) {
		discoveryCalls.Add(1)
		return fakeCreds, nil
	})

	// Simulate 32 concurrent Vertex regions initializing at startup.
	const regions = 32
	credsList := make([]*google.Credentials, regions)
	transList := make([]*oauth2.Transport, regions)
	clients := make([]*http.Client, regions)

	var wg sync.WaitGroup
	wg.Add(regions)
	for i := 0; i < regions; i++ {
		go func(idx int) {
			defer wg.Done()
			c, err := SharedGoogleCredentials(context.Background())
			require.NoError(t, err)
			credsList[idx] = c

			tr, err := SharedGoogleOAuthTransport(context.Background())
			require.NoError(t, err)
			transList[idx] = tr

			hc, err := NewGoogleAuthorizedHTTPClient(context.Background())
			require.NoError(t, err)
			clients[idx] = hc
		}(i)
	}
	wg.Wait()

	assert.Equal(t, int32(1), discoveryCalls.Load(), "ADC discovery must run only once across all regions")

	sharedTr := SharedDefaultTransport()
	for i := 0; i < regions; i++ {
		assert.Same(t, fakeCreds, credsList[i])
		assert.Same(t, transList[0], transList[i], "all regions must share one *oauth2.Transport")
		assert.Same(t, sharedTr, transList[i].Base, "shared OAuth transport must back onto SharedDefaultTransport")
		assert.Same(t, transList[0], clients[i].Transport)
		assert.True(t, isSharedDefaultTransport(clients[i].Transport), "shared OAuth transport must be recognized as backed by SharedDefaultTransport")
	}

	// WrapHTTPClientWithGoogleCredentials reuses the cached *oauth2.Transport when client uses SharedDefaultTransport.
	wrappedDefault := WrapHTTPClientWithGoogleCredentials(NewHTTPClient(), fakeCreds)
	assert.Same(t, transList[0], wrappedDefault.Transport)

	// Re-wrapping an already authorized client is a no-op.
	assert.Same(t, wrappedDefault, WrapHTTPClientWithGoogleCredentials(wrappedDefault, fakeCreds))

	// Custom transport is wrapped without mutating caller's client or replacing its transport.
	customBase := NewTransport(15 * time.Second)
	customClient := &http.Client{Transport: customBase}
	wrappedCustom := WrapHTTPClientWithGoogleCredentials(customClient, fakeCreds)
	assert.NotSame(t, customClient, wrappedCustom)
	assert.Same(t, customBase, customClient.Transport, "caller client must not be mutated")
	oauthTr, ok := wrappedCustom.Transport.(*oauth2.Transport)
	require.True(t, ok)
	assert.Same(t, customBase, oauthTr.Base)
	assert.False(t, isSharedDefaultTransport(wrappedCustom.Transport))

	// Scope normalization deduplicates and sorts scopes onto the same cache key.
	cA, err := SharedGoogleCredentials(context.Background(), "scope-b", "scope-a", "scope-b")
	require.NoError(t, err)
	cB, err := SharedGoogleCredentials(context.Background(), "scope-a", "scope-b")
	require.NoError(t, err)
	assert.Same(t, cA, cB)
	assert.Equal(t, int32(2), discoveryCalls.Load())
}

func TestSharedGoogleCredentialsDoesNotCacheErrors(t *testing.T) {
	var calls atomic.Int32
	goodCreds := &google.Credentials{
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "recovered-token"}),
	}
	resetSharedGCPAuthForTest(t, func(ctx context.Context, scopes ...string) (*google.Credentials, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("temporary metadata outage")
		}
		return goodCreds, nil
	})

	_, err := SharedGoogleCredentials(context.Background())
	require.ErrorContains(t, err, "failed to find default credentials")

	creds, err := SharedGoogleCredentials(context.Background())
	require.NoError(t, err)
	assert.Same(t, goodCreds, creds)
	assert.Equal(t, int32(2), calls.Load())
}
