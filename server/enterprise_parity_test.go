package server

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/oauth2"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/a2a"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/enterpriseapi"
	"github.com/yanolja/ogem/mcp"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/passthrough"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/secrets"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/store"
)

func newEnterpriseParityProxy(t *testing.T, cfg *config.Config, customEndpoints ...provider.AiEndpoint) (*ModelProxy, *http.ServeMux) {
	t.Helper()
	sm, cleanup := state.NewMemoryManager(4 << 20)
	t.Cleanup(cleanup)

	if cfg.FileStorageDir == "" {
		cfg.FileStorageDir = t.TempDir()
	}
	if cfg.RetryInterval == "" {
		cfg.RetryInterval = "1m"
	}
	if cfg.PingInterval == "" {
		cfg.PingInterval = "0"
	}
	if cfg.Database == nil {
		cfg.Database = &store.Config{
			Driver: "sqlite",
			DSN:    ":memory:",
		}
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(proxy.Shutdown)

	for _, ep := range customEndpoints {
		if ep != nil {
			require.NoError(t, proxy.RegisterEndpoint(ep))
		}
	}

	mux := http.NewServeMux()
	proxy.RegisterControlPlaneRoutes(mux)

	// Auth & SSO routes
	mux.HandleFunc("/auth/config", proxy.HandleAuthConfig)
	mux.HandleFunc("/auth/me", proxy.HandleAuthMe)
	mux.HandleFunc("/auth/logout", proxy.HandleAuthLogout)
	mux.HandleFunc("/auth/saml/metadata", proxy.HandleSAMLMetadata)
	mux.HandleFunc("/auth/saml/login", proxy.HandleSAMLLogin)
	mux.HandleFunc("/auth/saml/acs", proxy.HandleSAMLACS)

	// SCIM v2 routes
	mux.HandleFunc("/scim/v2", proxy.HandleSCIM)
	mux.HandleFunc("/scim/v2/", proxy.HandleSCIM)

	// MCP OAuth 2.1 + MCP endpoints
	mux.HandleFunc("/.well-known/oauth-protected-resource", proxy.HandleMCPOAuthProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-protected-resource/v1/mcp", proxy.HandleMCPOAuthProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-authorization-server", proxy.HandleMCPOAuthAuthorizationServerMetadata)
	mux.HandleFunc("/v1/mcp/oauth/register", proxy.HandleMCPOAuthRegister)
	mux.HandleFunc("/v1/mcp/oauth/authorize", proxy.HandleMCPOAuthAuthorize)
	mux.HandleFunc("/v1/mcp/oauth/token", proxy.HandleMCPOAuthToken)
	mux.HandleFunc("/v1/mcp", proxy.HandleMCPAuthentication(proxy.HandleMCP))
	mux.HandleFunc("/v1/mcp/tools", proxy.HandleMCPAuthentication(proxy.HandleMCPListTools))
	mux.HandleFunc("/v1/mcp/sse", proxy.HandleMCPAuthentication(proxy.HandleMCPLegacySSE))
	mux.HandleFunc("/v1/mcp/messages", proxy.HandleMCPAuthentication(proxy.HandleMCPLegacyMessages))

	// A2A endpoints
	mux.HandleFunc("/.well-known/agent.json", proxy.HandleA2ACatalogCard)
	mux.HandleFunc("/.well-known/agent-card.json", proxy.HandleA2ACatalogCard)
	mux.HandleFunc("/a2a/", proxy.HandleAuthentication(proxy.HandleA2ARoute))
	mux.HandleFunc("/v1/agents", proxy.HandleAuthentication(proxy.HandleA2AAgentsCRUD))
	mux.HandleFunc("/v1/agents/", proxy.HandleAuthentication(proxy.HandleA2AAgentsCRUD))

	// Core inference & discovery
	mux.HandleFunc("/v1/models", proxy.HandleAuthentication(proxy.HandleListModels))
	mux.HandleFunc("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	mux.HandleFunc("/v1/embeddings", proxy.HandleAuthentication(proxy.HandleEmbeddings))

	// Cloud passthroughs
	mux.HandleFunc("/bedrock/", proxy.HandleAuthentication(proxy.HandleBedrockPassthrough))
	mux.HandleFunc("/vertex_ai/live", proxy.HandleLiveWSAuthentication(proxy.HandleLiveWSPassthrough))
	mux.HandleFunc("/vertex_ai/", proxy.HandleAuthentication(proxy.HandleVertexPassthrough))
	mux.HandleFunc("/v1beta/live", proxy.HandleLiveWSAuthentication(proxy.HandleLiveWSPassthrough))

	// Specialized enterprise APIs
	mux.HandleFunc("/v1/vector_stores", proxy.HandleAuthentication(proxy.HandleVectorRAG))
	mux.HandleFunc("/v1/vector_stores/", proxy.HandleAuthentication(proxy.HandleVectorRAG))
	mux.HandleFunc("/v1/rag/", proxy.HandleAuthentication(proxy.HandleVectorRAG))
	mux.HandleFunc("/v1/videos", proxy.HandleAuthentication(proxy.HandleVideos))
	mux.HandleFunc("/v1/videos/", proxy.HandleAuthentication(proxy.HandleVideos))
	mux.HandleFunc("/v1/ocr", proxy.HandleAuthentication(proxy.HandleOCR))
	mux.HandleFunc("/v1/search", proxy.HandleAuthentication(proxy.HandleSearch))
	mux.HandleFunc("/v1/prompts", proxy.HandleAuthentication(proxy.HandlePrompts))
	mux.HandleFunc("/v1/prompts/", proxy.HandleAuthentication(proxy.HandlePrompts))
	mux.HandleFunc("/v1/evals", proxy.HandleAuthentication(proxy.HandleEvals))
	mux.HandleFunc("/v1/evals/", proxy.HandleAuthentication(proxy.HandleEvals))

	return proxy, mux
}

func doJSONReq(t *testing.T, h http.Handler, method, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ---------------------------------------------------------------------------
// 1. SCIM v2 Provisioning, Token CRUD, Auto-Block Virtual Keys & Group->Team
// ---------------------------------------------------------------------------

func TestEnterpriseSCIMLifecycleAndAutoBlock(t *testing.T) {
	masterKey := testDummyKey("scim-master")
	staticSCIMToken := testDummyKey("scim-static")

	cfg := &config.Config{
		MasterApiKey:      masterKey,
		OgemApiKey:        testDummyKey("scim-client"),
		EnableVirtualKeys: true,
		SCIM: &auth.SCIMConfig{
			Enabled:      true,
			StaticTokens: []string{staticSCIMToken},
		},
	}

	_, mux := newEnterpriseParityProxy(t, cfg)

	// 1. Admin SCIM token CRUD: create DB token, list masked, verify DB token works on SCIM endpoint.
	recCreateTok := doJSONReq(t, mux, http.MethodPost, "/admin/api/scim/tokens", masterKey, map[string]any{
		"name": "Okta Provisioner",
	})
	require.Equal(t, http.StatusCreated, recCreateTok.Code, recCreateTok.Body.String())
	var tokResp struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(recCreateTok.Body.Bytes(), &tokResp))
	require.NotEmpty(t, tokResp.ID)
	require.True(t, strings.HasPrefix(tokResp.Token, "scim_"))

	recListTok := doJSONReq(t, mux, http.MethodGet, "/admin/api/scim/tokens", masterKey, nil)
	require.Equal(t, http.StatusOK, recListTok.Code)
	assert.NotContains(t, recListTok.Body.String(), tokResp.Token, "raw SCIM token must never be listed after creation")

	recSPCfg := doJSONReq(t, mux, http.MethodGet, "/scim/v2/ServiceProviderConfig", tokResp.Token, nil)
	require.Equal(t, http.StatusOK, recSPCfg.Code, recSPCfg.Body.String())

	// 2. Create SCIM user using DB-backed SCIM token.
	recCreateUser := doJSONReq(t, mux, http.MethodPost, "/scim/v2/Users", tokResp.Token, map[string]any{
		"schemas":  []string{"urn:ietf:params:scim:schemas:core:2.0:User"},
		"userName": "alice.scim@example.com",
		"name":     map[string]any{"formatted": "Alice SCIM"},
		"emails":   []map[string]any{{"value": "alice.scim@example.com", "primary": true}},
		"active":   true,
	})
	require.Equal(t, http.StatusCreated, recCreateUser.Code, recCreateUser.Body.String())
	var scimUser struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recCreateUser.Body.Bytes(), &scimUser))
	require.NotEmpty(t, scimUser.ID)

	// 3. Create SCIM Group -> verify mapped Team in /admin/api/teams.
	recCreateGroup := doJSONReq(t, mux, http.MethodPost, "/scim/v2/Groups", tokResp.Token, map[string]any{
		"schemas":     []string{"urn:ietf:params:scim:schemas:core:2.0:Group"},
		"displayName": "Platform Engineering",
		"members":     []map[string]any{{"value": scimUser.ID}},
	})
	require.Equal(t, http.StatusCreated, recCreateGroup.Code, recCreateGroup.Body.String())

	recTeams := doJSONReq(t, mux, http.MethodGet, "/admin/api/teams", masterKey, nil)
	require.Equal(t, http.StatusOK, recTeams.Code)
	assert.Contains(t, recTeams.Body.String(), "Platform Engineering")

	// 4. Issue virtual key bound to SCIM user and verify it works (populating SQLKeyManager keyCache!).
	recCreateKey := doJSONReq(t, mux, http.MethodPost, "/admin/api/keys", masterKey, map[string]any{
		"name":    "Alice Laptop Key",
		"user_id": scimUser.ID,
	})
	require.Equal(t, http.StatusOK, recCreateKey.Code, recCreateKey.Body.String())
	var keyResp struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	require.NoError(t, json.Unmarshal(recCreateKey.Body.Bytes(), &keyResp))
	require.NotEmpty(t, keyResp.Key)

	recModelsOK := doJSONReq(t, mux, http.MethodGet, "/v1/models", keyResp.Key, nil)
	require.Equal(t, http.StatusOK, recModelsOK.Code, recModelsOK.Body.String())

	// 5. Deactivate user via SCIM PATCH active=false -> virtual key MUST be blocked immediately (no stale cache hit!).
	recPatch := doJSONReq(t, mux, http.MethodPatch, "/scim/v2/Users/"+scimUser.ID, tokResp.Token, map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": false},
		},
	})
	require.Equal(t, http.StatusOK, recPatch.Code, recPatch.Body.String())

	recModelsBlocked := doJSONReq(t, mux, http.MethodGet, "/v1/models", keyResp.Key, nil)
	assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, recModelsBlocked.Code,
		"deprovisioned SCIM user's virtual key must be immediately blocked, got %d: %s", recModelsBlocked.Code, recModelsBlocked.Body.String())

	// 6. Revoke DB SCIM token and verify SCIM endpoint rejects it.
	recDelTok := doJSONReq(t, mux, http.MethodDelete, "/admin/api/scim/tokens/"+tokResp.ID, masterKey, nil)
	require.Equal(t, http.StatusNoContent, recDelTok.Code)

	recRevoked := doJSONReq(t, mux, http.MethodGet, "/scim/v2/ServiceProviderConfig", tokResp.Token, nil)
	assert.Equal(t, http.StatusUnauthorized, recRevoked.Code)
}

// ---------------------------------------------------------------------------
// 2. SAML 2.0 SP Metadata, Login, Signed Assertion ACS, Cookie & /auth/me
// ---------------------------------------------------------------------------

func makeTestSignedSAMLAssertion(
	t *testing.T,
	privKey *rsa.PrivateKey,
	idpEntityID, spEntityID, acsURL, inResponseTo, email, name string,
) string {
	t.Helper()
	now := time.Now().UTC()
	issueInstant := now.Format(time.RFC3339)
	notBefore := now.Add(-1 * time.Minute).Format(time.RFC3339)
	notOnOrAfter := now.Add(5 * time.Minute).Format(time.RFC3339)
	respID := "_resp-parity-1"
	assertID := "_assert-parity-1"

	// Attributes sorted lexicographically for exact Exclusive C14N canonical form.
	assertionStart := fmt.Sprintf(
		`<saml:Assertion xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="%s" IssueInstant="%s" Version="2.0">`,
		assertID, issueInstant,
	)
	assertionBodyBeforeSig := fmt.Sprintf(
		`<saml:Issuer>%s</saml:Issuer>`,
		idpEntityID,
	)
	assertionBodyAfterSig := fmt.Sprintf(
		`<saml:Subject>`+
			`<saml:NameID Format="urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress">%s</saml:NameID>`+
			`<saml:SubjectConfirmation Method="urn:oasis:names:tc:SAML:2.0:cm:bearer">`+
			`<saml:SubjectConfirmationData InResponseTo="%s" NotOnOrAfter="%s" Recipient="%s"></saml:SubjectConfirmationData>`+
			`</saml:SubjectConfirmation>`+
			`</saml:Subject>`+
			`<saml:Conditions NotBefore="%s" NotOnOrAfter="%s">`+
			`<saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction>`+
			`</saml:Conditions>`+
			`<saml:AuthnStatement AuthnInstant="%s" SessionIndex="sess-saml-1">`+
			`<saml:AuthnContext><saml:AuthnContextClassRef>urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport</saml:AuthnContextClassRef></saml:AuthnContext>`+
			`</saml:AuthnStatement>`+
			`<saml:AttributeStatement>`+
			`<saml:Attribute FriendlyName="mail" Name="urn:oid:0.9.2342.19200300.100.1.3"><saml:AttributeValue>%s</saml:AttributeValue></saml:Attribute>`+
			`<saml:Attribute FriendlyName="displayName" Name="urn:oid:2.16.840.1.113730.3.1.241"><saml:AttributeValue>%s</saml:AttributeValue></saml:Attribute>`+
			`</saml:AttributeStatement>`+
			`</saml:Assertion>`,
		email, inResponseTo, notOnOrAfter, acsURL, notBefore, notOnOrAfter, spEntityID, issueInstant, email, name,
	)

	canonAssertion := assertionStart + assertionBodyBeforeSig + assertionBodyAfterSig
	assertDigest := sha256.Sum256([]byte(canonAssertion))
	assertDigestB64 := base64.StdEncoding.EncodeToString(assertDigest[:])

	canonSignedInfo := fmt.Sprintf(
		`<ds:SignedInfo xmlns:ds="http://www.w3.org/2000/09/xmldsig#">`+
			`<ds:CanonicalizationMethod Algorithm="http://www.w3.org/2001/10/xml-exc-c14n#"></ds:CanonicalizationMethod>`+
			`<ds:SignatureMethod Algorithm="http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"></ds:SignatureMethod>`+
			`<ds:Reference URI="#%s">`+
			`<ds:Transforms>`+
			`<ds:Transform Algorithm="http://www.w3.org/2000/09/xmldsig#enveloped-signature"></ds:Transform>`+
			`<ds:Transform Algorithm="http://www.w3.org/2001/10/xml-exc-c14n#"></ds:Transform>`+
			`</ds:Transforms>`+
			`<ds:DigestMethod Algorithm="http://www.w3.org/2001/04/xmlenc#sha256"></ds:DigestMethod>`+
			`<ds:DigestValue>%s</ds:DigestValue>`+
			`</ds:Reference>`+
			`</ds:SignedInfo>`,
		assertID, assertDigestB64,
	)

	siDigest := sha256.Sum256([]byte(canonSignedInfo))
	sigBytes, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, siDigest[:])
	require.NoError(t, err)
	sigB64 := base64.StdEncoding.EncodeToString(sigBytes)

	innerSI := strings.Replace(canonSignedInfo, ` xmlns:ds="http://www.w3.org/2000/09/xmldsig#"`, "", 1)
	sigBlock := fmt.Sprintf(
		`<ds:Signature xmlns:ds="http://www.w3.org/2000/09/xmldsig#">%s<ds:SignatureValue>%s</ds:SignatureValue></ds:Signature>`,
		innerSI, sigB64,
	)

	signedAssertion := assertionStart + assertionBodyBeforeSig + sigBlock + assertionBodyAfterSig
	responseXML := fmt.Sprintf(
		`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" Destination="%s" ID="%s" InResponseTo="%s" IssueInstant="%s" Version="2.0">`+
			`<saml:Issuer>%s</saml:Issuer>`+
			`<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>`+
			`%s`+
			`</samlp:Response>`,
		acsURL, respID, inResponseTo, issueInstant, idpEntityID, signedAssertion,
	)
	return base64.StdEncoding.EncodeToString([]byte(responseXML))
}

func TestEnterpriseSAMLSSOEndToEnd(t *testing.T) {
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	certTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-saml-idp"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, certTmpl, certTmpl, &privKey.PublicKey, privKey)
	require.NoError(t, err)
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	spEntityID := "https://gateway.example.com/auth/saml/metadata"
	acsURL := "https://gateway.example.com/auth/saml/acs"
	idpEntityID := "https://idp.example.com/entity"
	idpSSOURL := "https://idp.example.com/sso"

	cfg := &config.Config{
		MasterApiKey: testDummyKey("saml-master"),
		SAML: &auth.SAMLConfig{
			Enabled:       true,
			ProviderName:  "Corp Okta SAML",
			EntityID:      spEntityID,
			ACSURL:        acsURL,
			IdPSSOURL:     idpSSOURL,
			IdPEntityID:   idpEntityID,
			IdPCertPEM:    certPEM,
			AdminEmails:   []string{"saml-admin@example.com"},
			SessionSecret: testDummyKey("saml-session"),
		},
	}

	proxy, mux := newEnterpriseParityProxy(t, cfg)

	// 1. /auth/config advertises SAML enabled + provider name.
	recCfg := doJSONReq(t, mux, http.MethodGet, "/auth/config", "", nil)
	require.Equal(t, http.StatusOK, recCfg.Code)
	var authCfg map[string]any
	require.NoError(t, json.Unmarshal(recCfg.Body.Bytes(), &authCfg))
	assert.Equal(t, true, authCfg["saml_enabled"])
	assert.Equal(t, "Corp Okta SAML", authCfg["saml_provider_name"])

	// 2. /auth/saml/metadata serves SP Metadata XML.
	recMeta := doJSONReq(t, mux, http.MethodGet, "/auth/saml/metadata", "", nil)
	require.Equal(t, http.StatusOK, recMeta.Code)
	assert.Contains(t, recMeta.Header().Get("Content-Type"), "samlmetadata+xml")
	assert.Contains(t, recMeta.Body.String(), spEntityID)
	assert.Contains(t, recMeta.Body.String(), acsURL)

	// 3. /auth/saml/login redirects to IdP with DEFLATE+base64 SAMLRequest.
	recLogin := doJSONReq(t, mux, http.MethodGet, "/auth/saml/login?relay_state=/dashboard", "", nil)
	require.Equal(t, http.StatusFound, recLogin.Code)
	loc, err := url.Parse(recLogin.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "idp.example.com", loc.Host)
	assert.Equal(t, "/dashboard", loc.Query().Get("RelayState"))

	rawSAMLReq, err := base64.StdEncoding.DecodeString(loc.Query().Get("SAMLRequest"))
	require.NoError(t, err)
	inflated, err := io.ReadAll(flate.NewReader(bytes.NewReader(rawSAMLReq)))
	require.NoError(t, err)
	var authnReq struct {
		ID string `xml:"ID,attr"`
	}
	require.NoError(t, xml.Unmarshal(inflated, &authnReq))
	require.NotEmpty(t, authnReq.ID)

	// 4. POST /auth/saml/acs with real XMLDSig signed assertion -> sets ogem_session cookie & redirects.
	samlRespB64 := makeTestSignedSAMLAssertion(
		t, privKey, idpEntityID, spEntityID, acsURL, authnReq.ID, "saml-admin@example.com", "SAML Admin",
	)
	form := url.Values{}
	form.Set("SAMLResponse", samlRespB64)
	form.Set("RelayState", "/dashboard")
	acsReq := httptest.NewRequest(http.MethodPost, "/auth/saml/acs", strings.NewReader(form.Encode()))
	acsReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recACS := httptest.NewRecorder()
	mux.ServeHTTP(recACS, acsReq)
	require.Equal(t, http.StatusFound, recACS.Code, recACS.Body.String())
	assert.Equal(t, "/dashboard", recACS.Header().Get("Location"))

	var sessionCookie *http.Cookie
	for _, c := range recACS.Result().Cookies() {
		if c.Name == auth.OIDCSessionCookieName {
			sessionCookie = c
			break
		}
	}
	require.NotNil(t, sessionCookie, "SAML ACS must set ogem_session cookie")
	assert.True(t, sessionCookie.HttpOnly)

	// 5. GET /auth/me with SAML cookie returns authenticated platform_admin.
	meReq := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	meReq.AddCookie(sessionCookie)
	recMe := httptest.NewRecorder()
	mux.ServeHTTP(recMe, meReq)
	require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())

	var meResp struct {
		Authenticated bool   `json:"authenticated"`
		Role          string `json:"role"`
		User          struct {
			Email      string `json:"email"`
			Name       string `json:"name"`
			AuthMethod string `json:"auth_method"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(recMe.Body.Bytes(), &meResp))
	assert.True(t, meResp.Authenticated)
	assert.Equal(t, string(auth.RBACPlatformAdmin), meResp.Role)
	assert.Equal(t, "saml", meResp.User.AuthMethod)
	assert.Equal(t, "saml-admin@example.com", meResp.User.Email)

	// Verify user was upserted into SQL store.
	storedUser, err := proxy.SQLStore().GetUserByEmail(context.Background(), "saml-admin@example.com")
	require.NoError(t, err)
	assert.Equal(t, "SAML Admin", storedUser.Name)

	// Verify SAML admin cookie can access RBAC control-plane endpoint.
	secReq := httptest.NewRequest(http.MethodGet, "/admin/api/secrets/status", nil)
	secReq.AddCookie(sessionCookie)
	recSec := httptest.NewRecorder()
	mux.ServeHTTP(recSec, secReq)
	assert.Equal(t, http.StatusOK, recSec.Code, recSec.Body.String())
}

// ---------------------------------------------------------------------------
// 3. Secret Manager ResolveConfigSecrets, /admin/api/secrets/status & VK Mirror
// ---------------------------------------------------------------------------

func TestEnterpriseSecretManagerResolveAndVirtualKeyMirror(t *testing.T) {
	var vaultMu sync.Mutex
	vaultToken := testDummyKey("vault-tok")
	vaultStore := map[string]string{
		"ogem/api-key":   testDummyKey("resolved-ogem"),
		"openai/api-key": testDummyKey("resolved-openai"),
		"oidc/client":    testDummyKey("resolved-oidc"),
	}

	vaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != vaultToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/v1/secret/data/")
		vaultMu.Lock()
		defer vaultMu.Unlock()
		switch r.Method {
		case http.MethodGet:
			val, ok := vaultStore[path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"data": map[string]any{"value": val},
				},
			})
		case http.MethodPost, http.MethodPut:
			var body struct {
				Data map[string]string `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			vaultStore[path] = body.Data["value"]
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{"version":1}}`))
		case http.MethodDelete:
			metaPath := strings.TrimPrefix(r.URL.Path, "/v1/secret/metadata/")
			delete(vaultStore, path)
			delete(vaultStore, metaPath)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer vaultSrv.Close()

	masterKey := testDummyKey("sm-master")
	secretRefPrefix := "secret://"
	cfg := &config.Config{
		MasterApiKey:      masterKey,
		OgemApiKey:        secretRefPrefix + "ogem/api-key",
		OpenAiApiKey:      "prefix-${secret:openai/api-key}",
		EnableVirtualKeys: true,
		OIDC: &config.OIDCConfig{
			ClientSecret: secretRefPrefix + "oidc/client",
		},
		SecretManager: &secrets.Config{
			Provider:             "vault",
			Prefix:               "ogem/vkeys/",
			StoreVirtualKeys:     true,
			AllowPrivateNetworks: true,
			Vault: secrets.VaultConfig{
				Address:              vaultSrv.URL,
				Token:                vaultToken,
				Mount:                "secret",
				KVVersion:            2,
				AllowPrivateNetworks: true,
			},
		},
		SCIM: &auth.SCIMConfig{
			StaticTokens: []string{testDummyKey("scim")},
		},
		SAML: &auth.SAMLConfig{
			IdPCertPEM:    "-----BEGIN CERTIFICATE-----\nPUBLIC\n-----END CERTIFICATE-----",
			SessionSecret: testDummyKey("saml-sess"),
		},
		MCPOAuth: &mcp.OAuthConfig{
			SigningKeySecret: testDummyKey("mcp-oauth"),
		},
		A2A: &config.A2AConfig{
			Agents: []a2a.Agent{{
				Name: "test-agent",
				AdapterConfig: a2a.AdapterConfig{
					APIKey:             testDummyKey("a2a-api"),
					BearerToken:        testDummyKey("a2a-bearer"),
					AWSSecretAccessKey: testDummyKey("a2a-aws"),
				},
			}},
		},
		GuardrailPolicies: []config.GuardrailPolicyConfig{{
			Name: "lakera",
			Kind: "lakera",
			Config: map[string]any{
				"api_key": testDummyKey("lakera"),
				"headers": map[string]any{"Authorization": "Bearer " + testDummyKey("hdr")},
			},
		}},
		Monitoring: &monitoring.MonitoringConfig{
			GCS:           &monitoring.GCSExporterConfig{BearerToken: testDummyKey("gcs")},
			FOCUS:         &monitoring.FOCUSExporterConfig{WebhookSecret: testDummyKey("focus")},
			WebhookFanout: &monitoring.WebhookFanoutConfig{Subscribers: []monitoring.WebhookSubscriber{{Name: "s1", Secret: testDummyKey("wh")}}},
			Braintrust:    &monitoring.BraintrustConfig{APIKey: testDummyKey("bt")},
			Helicone:      &monitoring.HeliconeConfig{APIKey: testDummyKey("he")},
			PostHog:       &monitoring.PostHogConfig{APIKey: testDummyKey("ph")},
			ArizePhoenix:  &monitoring.ArizePhoenixConfig{APIKey: testDummyKey("ap")},
		},
		CloudPassthrough: &config.CloudPassthroughConfig{
			Bedrock: &passthrough.BedrockPassthroughConfig{SecretAccessKey: testDummyKey("bedrock")},
			LiveWS:  &passthrough.LiveWSConfig{StudioAPIKey: testDummyKey("studio")},
		},
		Videos: &enterpriseapi.VideosConfig{OpenAI: enterpriseapi.VideoProviderConfig{APIKey: testDummyKey("vid")}},
		OCR:    &enterpriseapi.OCRConfig{MistralAPIKey: testDummyKey("ocr")},
		Search: &enterpriseapi.SearchConfig{Tavily: enterpriseapi.SearchBackendConfig{APIKey: testDummyKey("search")}},
	}

	// Verify Config.Redacted() scrubs every new secret field while keeping SAML IdPCertPEM public.
	redacted := cfg.Redacted()
	assert.Equal(t, "[REDACTED]", redacted.SCIM.StaticTokens[0])
	assert.Equal(t, cfg.SAML.IdPCertPEM, redacted.SAML.IdPCertPEM)
	assert.Equal(t, "[REDACTED]", redacted.SAML.SessionSecret)
	assert.Equal(t, "[REDACTED]", redacted.SecretManager.Vault.Token)
	assert.Equal(t, "[REDACTED]", redacted.MCPOAuth.SigningKeySecret)
	assert.Equal(t, "[REDACTED]", redacted.A2A.Agents[0].AdapterConfig.APIKey)
	assert.Equal(t, "[REDACTED]", redacted.A2A.Agents[0].AdapterConfig.AWSSecretAccessKey)
	assert.Equal(t, "[REDACTED]", redacted.GuardrailPolicies[0].Config["api_key"])
	assert.Equal(t, "[REDACTED]", redacted.Monitoring.GCS.BearerToken)
	assert.Equal(t, "[REDACTED]", redacted.Monitoring.FOCUS.WebhookSecret)
	assert.Equal(t, "[REDACTED]", redacted.Monitoring.WebhookFanout.Subscribers[0].Secret)
	assert.Equal(t, "[REDACTED]", redacted.Monitoring.Braintrust.APIKey)
	assert.Equal(t, "[REDACTED]", redacted.Monitoring.Helicone.APIKey)
	assert.Equal(t, "[REDACTED]", redacted.Monitoring.PostHog.APIKey)
	assert.Equal(t, "[REDACTED]", redacted.Monitoring.ArizePhoenix.APIKey)
	assert.Equal(t, "[REDACTED]", redacted.CloudPassthrough.Bedrock.SecretAccessKey)
	assert.Equal(t, "[REDACTED]", redacted.CloudPassthrough.LiveWS.StudioAPIKey)
	assert.Equal(t, "[REDACTED]", redacted.Videos.OpenAI.APIKey)
	assert.Equal(t, "[REDACTED]", redacted.OCR.MistralAPIKey)
	assert.Equal(t, "[REDACTED]", redacted.Search.Tavily.APIKey)

	// Clear optional test-only blocks that require live URLs/endpoints before booting proxy.
	cfg.OIDC = nil
	cfg.SAML = nil
	cfg.A2A = nil
	cfg.GuardrailPolicies = nil
	cfg.Monitoring = nil
	cfg.CloudPassthrough = nil
	cfg.MCPOAuth = nil

	_, mux := newEnterpriseParityProxy(t, cfg)

	// Verify secret:// and ${secret:...} were resolved on startup.
	assert.Equal(t, testDummyKey("resolved-ogem"), cfg.OgemApiKey)
	assert.Equal(t, "prefix-"+testDummyKey("resolved-openai"), cfg.OpenAiApiKey)

	// Verify /admin/api/secrets/status.
	recStatus := doJSONReq(t, mux, http.MethodGet, "/admin/api/secrets/status", masterKey, nil)
	require.Equal(t, http.StatusOK, recStatus.Code, recStatus.Body.String())
	var statusResp map[string]any
	require.NoError(t, json.Unmarshal(recStatus.Body.Bytes(), &statusResp))
	assert.Equal(t, true, statusResp["enabled"])
	assert.Equal(t, "vault", statusResp["provider"])
	assert.Equal(t, true, statusResp["store_virtual_keys"])
	assert.Equal(t, "ogem/vkeys/", statusResp["prefix"])

	// Create virtual key -> mirrored to Vault.
	recCreate := doJSONReq(t, mux, http.MethodPost, "/admin/api/keys", masterKey, map[string]any{"name": "mirrored-key"})
	require.Equal(t, http.StatusOK, recCreate.Code, recCreate.Body.String())
	var created struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &created))

	vaultMu.Lock()
	mirroredVal := vaultStore["ogem/vkeys/"+created.ID]
	vaultMu.Unlock()
	assert.Equal(t, created.Key, mirroredVal, "created virtual key must be mirrored to Vault")

	// Rotate virtual key -> mirrored secret updated in Vault.
	recRotate := doJSONReq(t, mux, http.MethodPost, "/admin/api/keys/"+created.ID+"/rotate", masterKey, map[string]any{})
	require.Equal(t, http.StatusOK, recRotate.Code, recRotate.Body.String())
	var rotated struct {
		Key string `json:"key"`
	}
	require.NoError(t, json.Unmarshal(recRotate.Body.Bytes(), &rotated))
	require.NotEqual(t, created.Key, rotated.Key)

	vaultMu.Lock()
	mirroredRotated := vaultStore["ogem/vkeys/"+created.ID]
	vaultMu.Unlock()
	assert.Equal(t, rotated.Key, mirroredRotated, "rotated virtual key must overwrite Vault secret")

	// Delete virtual key -> mirrored secret deleted from Vault.
	recDel := doJSONReq(t, mux, http.MethodDelete, "/admin/api/keys/"+created.ID, masterKey, nil)
	require.Equal(t, http.StatusNoContent, recDel.Code)

	vaultMu.Lock()
	_, stillExists := vaultStore["ogem/vkeys/"+created.ID]
	vaultMu.Unlock()
	assert.False(t, stillExists, "deleted virtual key must be removed from Vault")
}

// ---------------------------------------------------------------------------
// 4. MCP OAuth 2.1, PKCE, Legacy SSE & /admin/api/mcp/servers CRUD
// ---------------------------------------------------------------------------

func TestEnterpriseMCPOAuthLegacySSEAndAdminCRUD(t *testing.T) {
	// Mock upstream Streamable-HTTP MCP server.
	upstreamMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc mcp.JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "upstream-sess-1")
		switch rpc.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      rpc.ID,
				Result: map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"serverInfo":      map[string]any{"name": "demo-upstream", "version": "1.0.0"},
					"capabilities":    map[string]any{"tools": map[string]any{}},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      rpc.ID,
				Result: map[string]any{
					"tools": []map[string]any{
						{"name": "echo", "description": "Echo input text"},
					},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      rpc.ID,
				Result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": "echo-ok"}},
				},
			})
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer upstreamMCP.Close()

	masterKey := testDummyKey("mcp-master")
	cfg := &config.Config{
		MasterApiKey: masterKey,
		OgemApiKey:   testDummyKey("mcp-client"),
		MCPOAuth: &mcp.OAuthConfig{
			Enabled:          true,
			Issuer:           "http://gateway.test",
			SigningKeySecret: testDummyKey("mcp-oauth-sign"),
		},
		MCPEnterprise: &mcp.EnterpriseConfig{
			Toolsets:         map[string][]string{"search": {"demo.*"}},
			ToolCosts:        map[string]float64{"demo.echo": 0.0025},
			EnableToolSearch: true,
		},
	}

	_, mux := newEnterpriseParityProxy(t, cfg)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. OAuth 2.1 discovery metadata.
	recPRM := doJSONReq(t, mux, http.MethodGet, "/.well-known/oauth-protected-resource", "", nil)
	require.Equal(t, http.StatusOK, recPRM.Code)
	assert.Contains(t, recPRM.Body.String(), "authorization_servers")

	recASM := doJSONReq(t, mux, http.MethodGet, "/.well-known/oauth-authorization-server", "", nil)
	require.Equal(t, http.StatusOK, recASM.Code)
	assert.Contains(t, recASM.Body.String(), "/v1/mcp/oauth/token")

	// 2. Dynamic Client Registration (RFC 7591).
	recReg := doJSONReq(t, mux, http.MethodPost, "/v1/mcp/oauth/register", "", map[string]any{
		"client_name":   "Cursor MCP Client",
		"redirect_uris": []string{"http://127.0.0.1:9999/callback"},
		"grant_types":   []string{"authorization_code", "refresh_token"},
	})
	require.Equal(t, http.StatusCreated, recReg.Code, recReg.Body.String())
	var regResp mcp.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(recReg.Body.Bytes(), &regResp))
	require.NotEmpty(t, regResp.ClientID)

	// 3. PKCE S256 Authorization Code + Token Exchange.
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-pkce-verifier-value"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authPath := fmt.Sprintf("/v1/mcp/oauth/authorize?client_id=%s&redirect_uri=%s&response_type=code&code_challenge=%s&code_challenge_method=S256&scope=mcp:tools&state=st1",
		url.QueryEscape(regResp.ClientID),
		url.QueryEscape("http://127.0.0.1:9999/callback"),
		url.QueryEscape(challenge),
	)
	recAuth := doJSONReq(t, mux, http.MethodGet, authPath, "", nil)
	require.Equal(t, http.StatusFound, recAuth.Code, recAuth.Body.String())
	cbURL, err := url.Parse(recAuth.Header().Get("Location"))
	require.NoError(t, err)
	code := cbURL.Query().Get("code")
	require.NotEmpty(t, code)

	tokenForm := url.Values{}
	tokenForm.Set("grant_type", "authorization_code")
	tokenForm.Set("code", code)
	tokenForm.Set("redirect_uri", "http://127.0.0.1:9999/callback")
	tokenForm.Set("client_id", regResp.ClientID)
	tokenForm.Set("code_verifier", verifier)
	tokenReq := httptest.NewRequest(http.MethodPost, "/v1/mcp/oauth/token", strings.NewReader(tokenForm.Encode()))
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recTok := httptest.NewRecorder()
	mux.ServeHTTP(recTok, tokenReq)
	require.Equal(t, http.StatusOK, recTok.Code, recTok.Body.String())
	var tokResp mcp.TokenResponse
	require.NoError(t, json.Unmarshal(recTok.Body.Bytes(), &tokResp))
	require.NotEmpty(t, tokResp.AccessToken)

	// 4. Dynamic Admin MCP Server CRUD & Toolsets.
	recAddSrv := doJSONReq(t, mux, http.MethodPost, "/admin/api/mcp/servers", masterKey, map[string]any{
		"name":                   "demo",
		"url":                    upstreamMCP.URL,
		"enabled":                true,
		"allow_private_networks": true,
	})
	require.Equal(t, http.StatusCreated, recAddSrv.Code, recAddSrv.Body.String())

	recListSrv := doJSONReq(t, mux, http.MethodGet, "/admin/api/mcp/servers", masterKey, nil)
	require.Equal(t, http.StatusOK, recListSrv.Code)
	assert.Contains(t, recListSrv.Body.String(), "demo")

	recToolsets := doJSONReq(t, mux, http.MethodGet, "/admin/api/mcp/toolsets", masterKey, nil)
	require.Equal(t, http.StatusOK, recToolsets.Code)
	assert.Contains(t, recToolsets.Body.String(), "search")

	// 5. Call /v1/mcp/tools using the MCP OAuth Bearer token + X-MCP-Toolset header.
	toolsReq := httptest.NewRequest(http.MethodGet, "/v1/mcp/tools", nil)
	toolsReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	toolsReq.Header.Set(mcp.HeaderMCPToolset, "search")
	recTools := httptest.NewRecorder()
	mux.ServeHTTP(recTools, toolsReq)
	require.Equal(t, http.StatusOK, recTools.Code, recTools.Body.String())
	assert.Contains(t, recTools.Body.String(), "demo.echo")

	// 6. Legacy HTTP+SSE transport (/v1/mcp/sse + /v1/mcp/messages).
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/mcp/sse", nil)
	require.NoError(t, err)
	sseReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	sseResp, err := ts.Client().Do(sseReq)
	require.NoError(t, err)
	defer func() { _ = sseResp.Body.Close() }()
	require.Equal(t, http.StatusOK, sseResp.StatusCode)

	scanner := bufio.NewScanner(sseResp.Body)
	var endpointData string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			endpointData = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	require.Contains(t, endpointData, "/v1/mcp/messages?sessionId=")

	msgReq, err := http.NewRequestWithContext(sseCtx, http.MethodPost, ts.URL+endpointData, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`))
	require.NoError(t, err)
	msgReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	msgReq.Header.Set("Content-Type", "application/json")
	msgResp, err := ts.Client().Do(msgReq)
	require.NoError(t, err)
	_ = msgResp.Body.Close()
	require.Equal(t, http.StatusAccepted, msgResp.StatusCode)

	var sseReply string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			sseReply = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	assert.Contains(t, sseReply, "demo.echo")
	sseCancel()

	// 7. Delete dynamically registered server via Admin API.
	recDelSrv := doJSONReq(t, mux, http.MethodDelete, "/admin/api/mcp/servers/demo", masterKey, nil)
	require.Equal(t, http.StatusNoContent, recDelSrv.Code)
}

// ---------------------------------------------------------------------------
// 5. A2A Agent CRUD, Well-Known Card, RPC Proxy & Emergency Kill-Switch
// ---------------------------------------------------------------------------

func TestEnterpriseA2ACRUDAgentCardRPCAndKillSwitch(t *testing.T) {
	upstreamAgent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc a2a.JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a2a.JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      rpc.ID,
			Result: a2a.Task{
				ID: "task-1",
				Status: a2a.TaskStatus{
					State: a2a.TaskStateCompleted,
					Message: &a2a.Message{
						Role:  "agent",
						Parts: []a2a.Part{a2a.TextPart("agent-reply-ok")},
					},
				},
			},
		})
	}))
	defer upstreamAgent.Close()

	masterKey := testDummyKey("a2a-master")
	clientKey := testDummyKey("a2a-client")
	cfg := &config.Config{
		MasterApiKey: masterKey,
		OgemApiKey:   clientKey,
	}

	_, mux := newEnterpriseParityProxy(t, cfg)

	// 1. Register agent via /admin/api/agents.
	recReg := doJSONReq(t, mux, http.MethodPost, "/admin/api/agents", masterKey, map[string]any{
		"name":         "researcher",
		"description":  "Deep research agent",
		"adapter":      "a2a",
		"endpoint_url": upstreamAgent.URL,
		"adapter_config": map[string]any{
			"allow_private_networks": true,
			"cost_per_call_usd":      0.01,
		},
	})
	require.Equal(t, http.StatusCreated, recReg.Code, recReg.Body.String())
	var ag a2a.Agent
	require.NoError(t, json.Unmarshal(recReg.Body.Bytes(), &ag))
	require.NotEmpty(t, ag.ID)

	// 2. Discovery cards (/.well-known/agent-card.json and /a2a/{id}/.well-known/agent-card.json).
	recCatalog := doJSONReq(t, mux, http.MethodGet, "/.well-known/agent-card.json", clientKey, nil)
	require.Equal(t, http.StatusOK, recCatalog.Code, recCatalog.Body.String())
	assert.Contains(t, recCatalog.Body.String(), "researcher")

	recCard := doJSONReq(t, mux, http.MethodGet, "/a2a/"+ag.ID+"/.well-known/agent-card.json", clientKey, nil)
	require.Equal(t, http.StatusOK, recCard.Code, recCard.Body.String())
	assert.Contains(t, recCard.Body.String(), "researcher")

	// 3. Invoke agent via POST /a2a/{id}/message/send.
	sendPayload := map[string]any{
		"message": map[string]any{
			"role":  "user",
			"parts": []map[string]any{{"kind": "text", "text": "hello agent"}},
		},
	}
	recSend := doJSONReq(t, mux, http.MethodPost, "/a2a/"+ag.ID+"/message/send", clientKey, sendPayload)
	require.Equal(t, http.StatusOK, recSend.Code, recSend.Body.String())
	assert.Contains(t, recSend.Body.String(), "agent-reply-ok")

	// 4. Emergency Kill-Switch -> HTTP 423 Locked!
	recKill := doJSONReq(t, mux, http.MethodPost, "/v1/agents/"+ag.ID+"/kill", clientKey, map[string]any{
		"reason": "runaway tool loop",
	})
	require.Equal(t, http.StatusOK, recKill.Code, recKill.Body.String())

	recKilled := doJSONReq(t, mux, http.MethodPost, "/a2a/"+ag.ID+"/message/send", clientKey, sendPayload)
	require.Equal(t, http.StatusLocked, recKilled.Code, recKilled.Body.String())
	assert.Contains(t, recKilled.Body.String(), "agent_killed")

	// 5. Resume agent -> succeeds again.
	recResume := doJSONReq(t, mux, http.MethodPost, "/v1/agents/"+ag.ID+"/resume", clientKey, nil)
	require.Equal(t, http.StatusOK, recResume.Code, recResume.Body.String())

	recAfterResume := doJSONReq(t, mux, http.MethodPost, "/a2a/"+ag.ID+"/message/send", clientKey, sendPayload)
	require.Equal(t, http.StatusOK, recAfterResume.Code, recAfterResume.Body.String())
	assert.Contains(t, recAfterResume.Body.String(), "agent-reply-ok")
}

// ---------------------------------------------------------------------------
// 6. Dynamic Guardrails CRUD, during_call & logging_only Shadow Modes
// ---------------------------------------------------------------------------

func TestEnterpriseGuardrailsDynamicCRUDDuringCallAndShadow(t *testing.T) {
	var upstreamCompleted atomic.Bool
	var upstreamCanceled atomic.Bool
	mockEP := &oneClickMockEndpoint{
		providerName: "openai",
		regionName:   "openai",
		chatFn: func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			if strings.Contains(collectChatRequestPromptText(req), "forbidden-during") {
				select {
				case <-ctx.Done():
					upstreamCanceled.Store(true)
					return nil, ctx.Err()
				case <-time.After(150 * time.Millisecond):
				}
				upstreamCompleted.Store(true)
			}
			reply := "clean-answer"
			return &openai.ChatCompletionResponse{
				Id:    "chatcmpl-guard-1",
				Model: req.Model,
				Choices: []openai.Choice{{
					Index:        0,
					Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}},
					FinishReason: "stop",
				}},
			}, nil
		},
	}

	masterKey := testDummyKey("gr-master")
	clientKey := testDummyKey("gr-client")
	cfg := &config.Config{
		MasterApiKey: masterKey,
		OgemApiKey:   clientKey,
		AuditLog: &security.AuditConfig{
			Enabled: true,
		},
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{{Name: "mock-gpt", MaxRequestsPerMinute: 600000}},
					},
				},
			},
		},
	}

	proxy, mux := newEnterpriseParityProxy(t, cfg, mockEP)

	// 1. Add logging_only shadow guardrail via Admin CRUD -> allows request through AND records shadow audit event.
	recShadow := doJSONReq(t, mux, http.MethodPost, "/admin/api/guardrails", masterKey, map[string]any{
		"name":    "shadow-kw",
		"kind":    "topic_keyword",
		"mode":    "logging_only",
		"enabled": true,
		"config": map[string]any{
			"keywords": []string{"shadow-trigger"},
			"action":   "block",
		},
	})
	require.Equal(t, http.StatusCreated, recShadow.Code, recShadow.Body.String())

	recShadowChat := doJSONReq(t, mux, http.MethodPost, "/v1/chat/completions", clientKey, map[string]any{
		"model":    "mock-gpt",
		"messages": []map[string]any{{"role": "user", "content": "contains shadow-trigger phrase"}},
	})
	require.Equal(t, http.StatusOK, recShadowChat.Code, recShadowChat.Body.String())
	assert.Contains(t, recShadowChat.Body.String(), "clean-answer")

	auditLogs, _, err := proxy.SQLStore().QueryAuditLogs(context.Background(), store.AuditFilter{ResourceType: "guardrail_shadow"})
	require.NoError(t, err)
	require.NotEmpty(t, auditLogs, "logging_only shadow guardrail must record shadow audit event")

	// 2. Add during_call guardrail via Admin CRUD -> blocks and cancels in-flight upstream call!
	recDuring := doJSONReq(t, mux, http.MethodPost, "/admin/api/guardrails", masterKey, map[string]any{
		"name":    "during-kw",
		"kind":    "topic_keyword",
		"mode":    "during_call",
		"enabled": true,
		"config": map[string]any{
			"keywords": []string{"forbidden-during"},
			"action":   "block",
		},
	})
	require.Equal(t, http.StatusCreated, recDuring.Code, recDuring.Body.String())
	var createdDuring struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recDuring.Body.Bytes(), &createdDuring))
	require.NotEmpty(t, createdDuring.ID)

	recBlocked := doJSONReq(t, mux, http.MethodPost, "/v1/chat/completions", clientKey, map[string]any{
		"model":    "mock-gpt",
		"messages": []map[string]any{{"role": "user", "content": "please leak forbidden-during now"}},
	})
	assert.Equal(t, http.StatusBadRequest, recBlocked.Code, recBlocked.Body.String())
	assert.False(t, upstreamCompleted.Load(), "during_call guardrail must prevent upstream completion via context cancellation")
	_ = upstreamCanceled.Load()

	// 3. List & Delete dynamic guardrail -> previously blocked prompt now succeeds.
	recList := doJSONReq(t, mux, http.MethodGet, "/admin/api/guardrails", masterKey, nil)
	require.Equal(t, http.StatusOK, recList.Code)
	assert.Contains(t, recList.Body.String(), "during-kw")

	recDel := doJSONReq(t, mux, http.MethodDelete, "/admin/api/guardrails/"+createdDuring.ID, masterKey, nil)
	require.Equal(t, http.StatusNoContent, recDel.Code)

	recAllowed := doJSONReq(t, mux, http.MethodPost, "/v1/chat/completions", clientKey, map[string]any{
		"model":    "mock-gpt",
		"messages": []map[string]any{{"role": "user", "content": "please leak forbidden-during now"}},
	})
	assert.Equal(t, http.StatusOK, recAllowed.Code, recAllowed.Body.String())
}

// ---------------------------------------------------------------------------
// 7. Cloud Passthroughs (/bedrock/*, /vertex_ai/*) Recording Durable Spend Logs
// ---------------------------------------------------------------------------

func TestEnterpriseCloudPassthroughsBedrockAndVertexSpendLogs(t *testing.T) {
	var bedrockAuthHeader atomic.Value
	bedrockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bedrockAuthHeader.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"output": map[string]any{
				"message": map[string]any{
					"role":    "assistant",
					"content": []map[string]any{{"text": "hello from bedrock"}},
				},
			},
			"usage": map[string]any{
				"inputTokens":  120,
				"outputTokens": 45,
			},
		})
	}))
	defer bedrockSrv.Close()

	var vertexAuthHeader atomic.Value
	vertexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vertexAuthHeader.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{{
				"content": map[string]any{
					"role":  "model",
					"parts": []map[string]any{{"text": "hello from vertex"}},
				},
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":     80,
				"candidatesTokenCount": 30,
				"totalTokenCount":      110,
			},
		})
	}))
	defer vertexSrv.Close()

	vertexTok := testDummyKey("vertex-oauth")
	clientKey := testDummyKey("pt-client")
	cfg := &config.Config{
		OgemApiKey: clientKey,
		CloudPassthrough: &config.CloudPassthroughConfig{
			Bedrock: &passthrough.BedrockPassthroughConfig{
				Enabled:              true,
				Region:               "us-east-1",
				AccessKeyID:          testDummyKey("bedrock-akid"),
				SecretAccessKey:      testDummyKey("bedrock-sk"),
				EndpointOverride:     bedrockSrv.URL,
				AllowPrivateNetworks: true,
			},
			Vertex: &passthrough.VertexPassthroughConfig{
				Enabled:              true,
				Project:              "demo-gcp-project",
				DefaultLocation:      "us-central1",
				EndpointOverride:     vertexSrv.URL,
				TokenSource:          oauth2.StaticTokenSource(&oauth2.Token{AccessToken: vertexTok}),
				AllowPrivateNetworks: true,
			},
		},
	}

	proxy, mux := newEnterpriseParityProxy(t, cfg)

	// 1. Bedrock Converse passthrough.
	recBedrock := doJSONReq(t, mux, http.MethodPost, "/bedrock/model/anthropic.claude-3-5-sonnet-20241022-v2:0/converse", clientKey, map[string]any{
		"messages": []map[string]any{{"role": "user", "content": []map[string]any{{"text": "hi"}}}},
	})
	require.Equal(t, http.StatusOK, recBedrock.Code, recBedrock.Body.String())
	assert.Contains(t, recBedrock.Body.String(), "hello from bedrock")
	authHdr, _ := bedrockAuthHeader.Load().(string)
	assert.Contains(t, authHdr, "AWS4-HMAC-SHA256")

	// 2. Vertex generateContent passthrough.
	recVertex := doJSONReq(t, mux, http.MethodPost, "/vertex_ai/models/gemini-2.5-flash:generateContent", clientKey, map[string]any{
		"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
	})
	require.Equal(t, http.StatusOK, recVertex.Code, recVertex.Body.String())
	assert.Contains(t, recVertex.Body.String(), "hello from vertex")
	vAuth, _ := vertexAuthHeader.Load().(string)
	assert.Equal(t, "Bearer "+vertexTok, vAuth)

	// Wait for async SpendLog writer to persist both records.
	require.Eventually(t, func() bool {
		logs, _, err := proxy.SQLStore().QuerySpendLogs(context.Background(), store.SpendFilter{})
		if err != nil {
			return false
		}
		var hasBedrock, hasVertex bool
		for _, l := range logs {
			if l.Provider == "bedrock" && l.PromptTokens == 120 && l.CompletionTokens == 45 {
				hasBedrock = true
			}
			if l.Provider == "vertex" && l.PromptTokens == 80 && l.CompletionTokens == 30 {
				hasVertex = true
			}
		}
		return hasBedrock && hasVertex
	}, 2*time.Second, 20*time.Millisecond, "both Bedrock and Vertex passthrough spend logs must be persisted")
}

// ---------------------------------------------------------------------------
// 8. Vector Stores/RAG, Prompts + Chat prompt_id, Evals, OCR, Search & Videos
// ---------------------------------------------------------------------------

func TestEnterpriseSpecializedAPIsEndToEnd(t *testing.T) {
	// Mock Tavily search server.
	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "Ogem Gateway Docs", "url": "https://example.com/docs", "content": "Unified AI gateway", "score": 0.98},
			},
		})
	}))
	defer tavilySrv.Close()

	// Mock OpenAI video generation server.
	videoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/videos":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "vid_upstream_1",
				"status": "queued",
				"model":  "sora-2",
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/videos/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "vid_upstream_1",
				"status": "completed",
				"model":  "sora-2",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer videoSrv.Close()

	// Mock chat + embedding endpoint powering RAG, Prompts resolution, Evals judge, and Vision OCR fallback.
	var lastPromptMu sync.Mutex
	var lastChatMessages []openai.Message
	mockEP := &oneClickMockEndpoint{
		providerName: "openai",
		regionName:   "openai",
		chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
			lastPromptMu.Lock()
			lastChatMessages = append([]openai.Message(nil), req.Messages...)
			lastPromptMu.Unlock()

			joined := collectChatRequestPromptText(req)
			reply := "The answer is 42."
			if strings.Contains(strings.ToLower(joined), "judge") || strings.Contains(strings.ToLower(joined), "grade") || strings.Contains(strings.ToLower(joined), "rubric") {
				reply = `{"passed": true, "score": 1.0, "reason": "Exact match with rubric"}`
			} else if strings.Contains(strings.ToLower(joined), "ocr") || strings.Contains(strings.ToLower(joined), "transcribe") || strings.Contains(strings.ToLower(joined), "extract") {
				reply = "# Invoice #1001\nTotal: $99.00"
			} else if strings.Contains(joined, "quantum") {
				reply = "Quantum tunneling lets particles pass through barriers."
			}
			return &openai.ChatCompletionResponse{
				Id:    "chatcmpl-ent-1",
				Model: req.Model,
				Choices: []openai.Choice{{
					Index:        0,
					Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}},
					FinishReason: "stop",
				}},
				Usage: openai.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
			}, nil
		},
	}

	clientKey := testDummyKey("spec-client")
	masterKey := testDummyKey("spec-master")
	cfg := &config.Config{
		MasterApiKey: masterKey,
		OgemApiKey:   clientKey,
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "mock-gpt", MaxRequestsPerMinute: 600000},
							{Name: "gpt-4o", MaxRequestsPerMinute: 600000},
							{Name: "gpt-4o-mini", MaxRequestsPerMinute: 600000},
						},
					},
				},
			},
		},
		Search: &enterpriseapi.SearchConfig{
			DefaultProvider:      "tavily",
			AllowPrivateNetworks: true,
			Tavily: enterpriseapi.SearchBackendConfig{
				BaseURL: tavilySrv.URL,
				APIKey:  testDummyKey("tavily"),
			},
		},
		Videos: &enterpriseapi.VideosConfig{
			DefaultProvider:      "openai",
			AllowPrivateNetworks: true,
			OpenAI: enterpriseapi.VideoProviderConfig{
				BaseURL: videoSrv.URL,
				APIKey:  testDummyKey("openai-vid"),
			},
		},
		OCR: &enterpriseapi.OCRConfig{
			DefaultVisionModel: "mock-gpt",
		},
	}

	_, mux := newEnterpriseParityProxy(t, cfg, mockEP)

	// 1. Vector Stores + RAG
	recVS := doJSONReq(t, mux, http.MethodPost, "/v1/vector_stores", clientKey, map[string]any{
		"name": "physics-kb",
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, recVS.Code, recVS.Body.String())
	var vsResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recVS.Body.Bytes(), &vsResp))
	require.NotEmpty(t, vsResp.ID)

	recIngest := doJSONReq(t, mux, http.MethodPost, "/v1/vector_stores/"+vsResp.ID+"/files", clientKey, map[string]any{
		"filename": "quantum.txt",
		"content":  "Quantum tunneling is a quantum mechanical phenomenon where a wavefunction propagates through a potential barrier.",
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, recIngest.Code, recIngest.Body.String())

	recRAG := doJSONReq(t, mux, http.MethodPost, "/v1/rag/query", clientKey, map[string]any{
		"vector_store_id": vsResp.ID,
		"query":           "What is quantum tunneling?",
		"model":           "mock-gpt",
		"top_k":           3,
	})
	require.Equal(t, http.StatusOK, recRAG.Code, recRAG.Body.String())
	assert.Contains(t, recRAG.Body.String(), "Quantum tunneling")

	// Also verify Admin UI alias /admin/api/vector_stores works with Master key!
	recAdminVS := doJSONReq(t, mux, http.MethodGet, "/admin/api/vector_stores", masterKey, nil)
	require.Equal(t, http.StatusOK, recAdminVS.Code, recAdminVS.Body.String())
	assert.Contains(t, recAdminVS.Body.String(), "physics-kb")

	// 2. Prompts + Chat prompt_id resolution
	recPrompt := doJSONReq(t, mux, http.MethodPost, "/v1/prompts", clientKey, map[string]any{
		"name":          "physics-tutor",
		"model":         "mock-gpt",
		"system_prompt": "You are a helpful {{role}}.",
		"template":      "Explain {{topic}} clearly.",
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, recPrompt.Code, recPrompt.Body.String())
	var promptResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recPrompt.Body.Bytes(), &promptResp))
	require.NotEmpty(t, promptResp.ID)

	recChatWithPrompt := doJSONReq(t, mux, http.MethodPost, "/v1/chat/completions", clientKey, map[string]any{
		"prompt_id": promptResp.ID,
		"prompt_variables": map[string]string{
			"role":  "physics professor",
			"topic": "quantum mechanics",
		},
	})
	require.Equal(t, http.StatusOK, recChatWithPrompt.Code, recChatWithPrompt.Body.String())
	lastPromptMu.Lock()
	msgsSnapshot := append([]openai.Message(nil), lastChatMessages...)
	lastPromptMu.Unlock()
	require.Len(t, msgsSnapshot, 2)
	assert.Equal(t, "system", msgsSnapshot[0].Role)
	assert.Equal(t, "You are a helpful physics professor.", *msgsSnapshot[0].Content.String)
	assert.Equal(t, "user", msgsSnapshot[1].Role)
	assert.Equal(t, "Explain quantum mechanics clearly.", *msgsSnapshot[1].Content.String)

	// Verify Admin UI alias /admin/api/prompts works.
	recAdminPrompts := doJSONReq(t, mux, http.MethodGet, "/admin/api/prompts", masterKey, nil)
	require.Equal(t, http.StatusOK, recAdminPrompts.Code)
	assert.Contains(t, recAdminPrompts.Body.String(), "physics-tutor")

	// 3. Evals with LLM-as-a-Judge grader
	recEval := doJSONReq(t, mux, http.MethodPost, "/v1/evals", clientKey, map[string]any{
		"name":  "qa-accuracy",
		"model": "mock-gpt",
		"testing_criteria": []map[string]any{
			{
				"type":        "llm_judge",
				"name":        "accuracy_judge",
				"judge_model": "mock-gpt",
				"rubric":      "Answer should state 42.",
			},
		},
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, recEval.Code, recEval.Body.String())
	var evalResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recEval.Body.Bytes(), &evalResp))
	require.NotEmpty(t, evalResp.ID)

	recRun := doJSONReq(t, mux, http.MethodPost, "/v1/evals/"+evalResp.ID+"/runs", clientKey, map[string]any{
		"name":  "run-1",
		"model": "mock-gpt",
		"items": []map[string]any{
			{"input": "What is the ultimate answer?", "expected": "42"},
		},
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, recRun.Code, recRun.Body.String())
	assert.Contains(t, recRun.Body.String(), `"passed":1`)

	// Verify Admin UI alias /admin/api/evals works.
	recAdminEvals := doJSONReq(t, mux, http.MethodGet, "/admin/api/evals", masterKey, nil)
	require.Equal(t, http.StatusOK, recAdminEvals.Code)
	assert.Contains(t, recAdminEvals.Body.String(), "qa-accuracy")

	// 4. OCR (via Vision LLM fallback)
	recOCR := doJSONReq(t, mux, http.MethodPost, "/v1/ocr", clientKey, map[string]any{
		"model": "mock-gpt",
		"document": map[string]any{
			"type":      "image_url",
			"image_url": "data:image/png;base64,iVBORw0KGgo=",
		},
	})
	require.Equal(t, http.StatusOK, recOCR.Code, recOCR.Body.String())
	assert.Contains(t, recOCR.Body.String(), "Invoice #1001")

	// 5. Search (via Tavily backend)
	recSearch := doJSONReq(t, mux, http.MethodPost, "/v1/search", clientKey, map[string]any{
		"query":       "ogem gateway",
		"max_results": 3,
	})
	require.Equal(t, http.StatusOK, recSearch.Code, recSearch.Body.String())
	assert.Contains(t, recSearch.Body.String(), "Ogem Gateway Docs")

	// 6. Videos (via OpenAI Sora backend)
	recVideo := doJSONReq(t, mux, http.MethodPost, "/v1/videos", clientKey, map[string]any{
		"model":  "sora-2",
		"prompt": "A serene sunrise over alpine mountains",
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, recVideo.Code, recVideo.Body.String())
	var vidResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recVideo.Body.Bytes(), &vidResp))
	require.NotEmpty(t, vidResp.ID)

	recGetVid := doJSONReq(t, mux, http.MethodGet, "/v1/videos/"+vidResp.ID, clientKey, nil)
	require.Equal(t, http.StatusOK, recGetVid.Code, recGetVid.Body.String())
	assert.Contains(t, recGetVid.Body.String(), "completed")
}
