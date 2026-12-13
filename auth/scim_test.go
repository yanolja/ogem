package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/store"
)

func openSCIMTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(store.Config{Driver: "sqlite", DSN: ":memory:"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func doSCIMRequest(t *testing.T, handler http.Handler, method, target, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reqBody []byte
	if body != nil {
		var err error
		reqBody, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(reqBody))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", scimContentType)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestSCIMTokenGenerationAndAuth(t *testing.T) {
	ctx := context.Background()
	st := openSCIMTestStore(t)

	rawTok, hashTok, err := GenerateSCIMToken()
	require.NoError(t, err)
	assert.NotEmpty(t, rawTok)
	assert.Equal(t, HashSCIMToken(rawTok), hashTok)

	tokRec := &store.SCIMTokenRecord{
		Name:           "idp-token",
		TokenHash:      hashTok,
		AllowedDomains: []string{"Example.COM"},
		Active:         true,
	}
	require.NoError(t, st.CreateSCIMToken(ctx, tokRec))

	inactiveRaw, inactiveHash, err := GenerateSCIMToken()
	require.NoError(t, err)
	require.NoError(t, st.CreateSCIMToken(ctx, &store.SCIMTokenRecord{
		Name:      "revoked-token",
		TokenHash: inactiveHash,
		Active:    false,
	}))

	handler := NewSCIMHandler(SCIMConfig{
		Enabled:      true,
		StaticTokens: []string{"static-secret-token"},
	}, st, nil, nil, zap.NewNop().Sugar())

	assert.True(t, handler.Enabled())

	// Missing auth -> 401 RFC 7644 Error JSON.
	rec := doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/ServiceProviderConfig", "", nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, scimContentType, rec.Header().Get("Content-Type"))
	var errResp SCIMErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, []string{scimSchemaError}, errResp.Schemas)
	assert.Equal(t, "401", errResp.Status)

	// Invalid token -> 401.
	rec = doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/Users", "wrong-token", nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// Inactive DB token -> 401.
	rec = doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/Users", inactiveRaw, nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// Static token -> 200.
	rec = doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/ServiceProviderConfig", "static-secret-token", nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, scimContentType, rec.Header().Get("Content-Type"))

	// Store-backed hashed token -> 200 and updates last_used_at.
	rec = doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/Users", rawTok, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	updatedTok, err := st.GetSCIMTokenByHash(ctx, hashTok)
	require.NoError(t, err)
	assert.NotNil(t, updatedTok.LastUsedAt)

	// Token-scoped AllowedDomains enforced case-insensitively.
	rec = doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Users", rawTok, map[string]any{
		"userName": "outsider@other.org",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, scimContentType, rec.Header().Get("Content-Type"))

	rec = doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Users", rawTok, map[string]any{
		"userName": "inside@EXAMPLE.com",
	})
	assert.Equal(t, http.StatusCreated, rec.Code)
}

func TestSCIMDiscoveryEndpoints(t *testing.T) {
	st := openSCIMTestStore(t)
	handler := NewSCIMHandler(SCIMConfig{
		Enabled:      true,
		StaticTokens: []string{"tok"},
	}, st, nil, nil, nil)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	rec := doSCIMRequest(t, mux, http.MethodGet, "/scim/v2/ServiceProviderConfig", "tok", nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	var spc map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &spc))
	assert.Contains(t, spc["schemas"], scimSchemaSPConfig)

	rec = doSCIMRequest(t, mux, http.MethodGet, "/scim/v2/ResourceTypes", "tok", nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	var listResp SCIMListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Equal(t, 2, listResp.TotalResults)

	rec = doSCIMRequest(t, mux, http.MethodGet, "/scim/v2/ResourceTypes/User", "tok", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = doSCIMRequest(t, mux, http.MethodGet, "/scim/v2/ResourceTypes/Unknown", "tok", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = doSCIMRequest(t, mux, http.MethodGet, "/scim/v2/Schemas", "tok", nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Equal(t, 2, listResp.TotalResults)

	rec = doSCIMRequest(t, mux, http.MethodGet, "/scim/v2/Schemas/"+scimSchemaUser, "tok", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = doSCIMRequest(t, mux, http.MethodGet, "/scim/v2/Schemas/"+scimSchemaGroup, "tok", nil)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestSCIMUsersLifecycleFilterPaginationAndDeprovision(t *testing.T) {
	ctx := context.Background()
	st := openSCIMTestStore(t)

	org := &store.Organization{ID: "org-acme", Name: "Acme", Slug: "acme", Status: "active"}
	require.NoError(t, st.CreateOrganization(ctx, org))

	sessionMgr := security.NewSessionManager(nil)
	var (
		mu          sync.Mutex
		revokedIDs  []string
		auditEvents []SCIMAuditEvent
	)
	handler := NewSCIMHandler(
		SCIMConfig{
			Enabled:        true,
			StaticTokens:   []string{"scim-secret"},
			DefaultOrgID:   org.ID,
			AllowedDomains: []string{"acme.io"},
		},
		st,
		func(userID string) {
			mu.Lock()
			revokedIDs = append(revokedIDs, userID)
			mu.Unlock()
			sessionMgr.RevokeUserSessions(userID)
		},
		func(_ context.Context, ev SCIMAuditEvent) {
			mu.Lock()
			auditEvents = append(auditEvents, ev)
			mu.Unlock()
		},
		zap.NewNop().Sugar(),
	)

	// 1. Domain rejection -> 403.
	rec := doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Users", "scim-secret", map[string]any{
		"schemas":  []string{scimSchemaUser},
		"userName": "bob@evil.example",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 2. Create Alice -> 201.
	rec = doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Users", "scim-secret", map[string]any{
		"schemas":     []string{scimSchemaUser},
		"externalId":  "ext-alice",
		"userName":    "Alice@ACME.IO",
		"displayName": "Alice Smith",
		"name":        map[string]any{"givenName": "Alice", "familyName": "Smith"},
		"emails":      []map[string]any{{"value": "Alice@ACME.IO", "type": "work", "primary": true}},
		"active":      true,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var alice SCIMUser
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &alice))
	assert.NotEmpty(t, alice.ID)
	assert.Equal(t, "ext-alice", alice.ExternalID)
	assert.Equal(t, "alice@acme.io", alice.Emails[0].Value)
	assert.True(t, *alice.Active)
	assert.Equal(t, "/scim/v2/Users/"+alice.ID, rec.Header().Get("Location"))

	// Duplicate email -> 409 uniqueness.
	rec = doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Users", "scim-secret", map[string]any{
		"userName": "alice@acme.io",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	var errResp SCIMErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, "uniqueness", errResp.SCIMType)

	// Create Bob (active) and Carol (inactive).
	rec = doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Users", "scim-secret", map[string]any{
		"externalId":  "ext-bob",
		"userName":    "bob@acme.io",
		"displayName": "Bob Jones",
		"active":      true,
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var bob SCIMUser
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &bob))

	rec = doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Users", "scim-secret", map[string]any{
		"externalId":  "ext-carol",
		"userName":    "carol@acme.io",
		"displayName": "Carol Lee",
		"active":      false,
	})
	require.Equal(t, http.StatusCreated, rec.Code)

	// 3. Test RFC 7644 Filters.
	filterCases := []struct {
		filter string
		want   int
	}{
		{`userName eq "alice@acme.io"`, 1},
		{`externalId eq "ext-bob"`, 1},
		{`emails.value eq "CAROL@ACME.IO"`, 1},
		{`active eq true`, 2},
		{`active eq false`, 1},
		{`active eq true and userName sw "bob"`, 1},
	}
	for _, tc := range filterCases {
		target := "/scim/v2/Users?filter=" + url.QueryEscape(tc.filter)
		r := doSCIMRequest(t, handler, http.MethodGet, target, "scim-secret", nil)
		require.Equal(t, http.StatusOK, r.Code, "filter=%s", tc.filter)
		var lr SCIMListResponse
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &lr))
		assert.Equal(t, tc.want, lr.TotalResults, "filter=%s", tc.filter)
	}

	// Malformed filter -> 400 invalidFilter.
	rec = doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/Users?filter="+url.QueryEscape(`userName badop "x"`), "scim-secret", nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, "invalidFilter", errResp.SCIMType)

	// 4. Test startIndex/count pagination.
	rec = doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/Users?startIndex=2&count=1", "scim-secret", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var pageResp SCIMListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pageResp))
	assert.Equal(t, 3, pageResp.TotalResults)
	assert.Equal(t, 2, pageResp.StartIndex)
	assert.Equal(t, 1, pageResp.ItemsPerPage)
	assert.Len(t, pageResp.Resources, 1)

	// 5. Provision active sessions and virtual keys for Alice and Bob.
	aliceSess, err := sessionMgr.CreateSession(alice.ID, org.ID, "viewer", "127.0.0.1", "test", nil)
	require.NoError(t, err)
	bobSess, err := sessionMgr.CreateSession(bob.ID, org.ID, "viewer", "127.0.0.1", "test", nil)
	require.NoError(t, err)

	aliceVK := &store.VirtualKeyRecord{
		ID: "vk-alice", KeyHash: "hash-alice", KeyPrefix: "ogem_", Name: "alice-key", UserID: alice.ID, IsActive: true,
	}
	bobVK := &store.VirtualKeyRecord{
		ID: "vk-bob", KeyHash: "hash-bob", KeyPrefix: "ogem_", Name: "bob-key", UserID: bob.ID, IsActive: true,
	}
	require.NoError(t, st.InsertVirtualKey(ctx, aliceVK))
	require.NoError(t, st.InsertVirtualKey(ctx, bobVK))

	// 6. PATCH Alice active=false -> revokes session + blocks virtual keys + sets inactive + emits audit!
	rec = doSCIMRequest(t, handler, http.MethodPatch, "/scim/v2/Users/"+alice.ID, "scim-secret", map[string]any{
		"schemas": []string{scimSchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": false},
			{"op": "replace", "path": "displayName", "value": "Alice Deactivated"},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var patchedAlice SCIMUser
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &patchedAlice))
	assert.False(t, *patchedAlice.Active)
	assert.Equal(t, "Alice Deactivated", patchedAlice.DisplayName)

	// Session must be immediately revoked.
	_, err = sessionMgr.ValidateSession(aliceSess.ID)
	assert.ErrorIs(t, err, security.ErrSessionNotFound)

	// Virtual key must be blocked with scim_deprovisioned.
	gotAliceVK, err := st.GetVirtualKeyByID(ctx, aliceVK.ID)
	require.NoError(t, err)
	assert.True(t, gotAliceVK.Blocked)
	assert.False(t, gotAliceVK.IsActive)
	assert.Equal(t, "scim_deprovisioned", gotAliceVK.BlockedReason)

	// Store user status must be inactive.
	gotAliceUser, err := st.GetUser(ctx, alice.ID)
	require.NoError(t, err)
	assert.Equal(t, "inactive", gotAliceUser.Status)

	// 7. PUT Alice back active and test GET.
	rec = doSCIMRequest(t, handler, http.MethodPut, "/scim/v2/Users/"+alice.ID, "scim-secret", map[string]any{
		"schemas":     []string{scimSchemaUser},
		"externalId":  "ext-alice-2",
		"userName":    "alice@acme.io",
		"displayName": "Alice Restored",
		"active":      true,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/Users/"+alice.ID, "scim-secret", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &patchedAlice))
	assert.True(t, *patchedAlice.Active)
	assert.Equal(t, "ext-alice-2", patchedAlice.ExternalID)

	// 8. DELETE Bob -> immediately revokes session, blocks virtual keys BEFORE delete, deletes user.
	rec = doSCIMRequest(t, handler, http.MethodDelete, "/scim/v2/Users/"+bob.ID, "scim-secret", nil)
	require.Equal(t, http.StatusNoContent, rec.Code)

	_, err = sessionMgr.ValidateSession(bobSess.ID)
	assert.ErrorIs(t, err, security.ErrSessionNotFound)

	gotBobVK, err := st.GetVirtualKeyByID(ctx, bobVK.ID)
	require.NoError(t, err)
	assert.True(t, gotBobVK.Blocked)
	assert.False(t, gotBobVK.IsActive)
	assert.Equal(t, "scim_deprovisioned", gotBobVK.BlockedReason)

	_, err = st.GetUser(ctx, bob.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Second DELETE -> 404.
	rec = doSCIMRequest(t, handler, http.MethodDelete, "/scim/v2/Users/"+bob.ID, "scim-secret", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, revokedIDs, alice.ID)
	assert.Contains(t, revokedIDs, bob.ID)
	var sawDeprovision, sawDelete bool
	for _, ev := range auditEvents {
		if ev.Action == "scim.user.deprovision" && ev.ResourceID == alice.ID {
			sawDeprovision = true
		}
		if ev.Action == "scim.user.delete" && ev.ResourceID == bob.ID {
			sawDelete = true
		}
	}
	assert.True(t, sawDeprovision)
	assert.True(t, sawDelete)
}

func TestSCIMGroupsCRUDAndMemberPatch(t *testing.T) {
	ctx := context.Background()
	st := openSCIMTestStore(t)

	handler := NewSCIMHandler(SCIMConfig{
		Enabled:            true,
		StaticTokens:       []string{"tok"},
		AllowGroupRoleSync: true,
		GroupRoleMapping: map[string]string{
			"platform-ops": "team_admin",
		},
	}, st, nil, nil, nil)

	// Create two users.
	u1 := &store.User{Email: "u1@example.com", Name: "User One", Role: "viewer", Status: "active"}
	u2 := &store.User{Email: "u2@example.com", Name: "User Two", Role: "viewer", Status: "active"}
	require.NoError(t, st.CreateUser(ctx, u1))
	require.NoError(t, st.CreateUser(ctx, u2))

	// Create Group mapped to store.Team with initial member u1.
	rec := doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Groups", "tok", map[string]any{
		"schemas":     []string{scimSchemaGroup},
		"externalId":  "grp-ext-1",
		"displayName": "platform-ops",
		"members":     []map[string]any{{"value": u1.ID}},
	})
	require.Equal(t, http.StatusCreated, rec.Code)
	var grp SCIMGroup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grp))
	assert.NotEmpty(t, grp.ID)
	assert.Equal(t, "platform-ops", grp.DisplayName)
	require.Len(t, grp.Members, 1)
	assert.Equal(t, u1.ID, grp.Members[0].Value)

	// Verify u1 got TeamID and synced role team_admin.
	gotU1, err := st.GetUser(ctx, u1.ID)
	require.NoError(t, err)
	assert.Equal(t, grp.ID, gotU1.TeamID)
	assert.Equal(t, "team_admin", gotU1.Role)

	// Duplicate group name -> 409.
	rec = doSCIMRequest(t, handler, http.MethodPost, "/scim/v2/Groups", "tok", map[string]any{
		"displayName": "platform-ops",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)

	// PATCH add u2 to group.
	rec = doSCIMRequest(t, handler, http.MethodPatch, "/scim/v2/Groups/"+grp.ID, "tok", map[string]any{
		"schemas": []string{scimSchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "add", "path": "members", "value": []map[string]any{{"value": u2.ID}}},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grp))
	assert.Len(t, grp.Members, 2)

	gotU2, err := st.GetUser(ctx, u2.ID)
	require.NoError(t, err)
	assert.Equal(t, grp.ID, gotU2.TeamID)
	assert.Equal(t, "team_admin", gotU2.Role)

	// PATCH remove u1 via RFC 7644 valuePath filter.
	rec = doSCIMRequest(t, handler, http.MethodPatch, "/scim/v2/Groups/"+grp.ID, "tok", map[string]any{
		"schemas": []string{scimSchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "remove", "path": `members[value eq "` + u1.ID + `"]`},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grp))
	require.Len(t, grp.Members, 1)
	assert.Equal(t, u2.ID, grp.Members[0].Value)

	gotU1, err = st.GetUser(ctx, u1.ID)
	require.NoError(t, err)
	assert.Empty(t, gotU1.TeamID)
	assert.Equal(t, "viewer", gotU1.Role)

	// PATCH replace members with [u1] and rename group.
	rec = doSCIMRequest(t, handler, http.MethodPatch, "/scim/v2/Groups/"+grp.ID, "tok", map[string]any{
		"schemas": []string{scimSchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "members", "value": []map[string]any{{"value": u1.ID}}},
			{"op": "replace", "path": "displayName", "value": "platform-core"},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grp))
	assert.Equal(t, "platform-core", grp.DisplayName)
	require.Len(t, grp.Members, 1)
	assert.Equal(t, u1.ID, grp.Members[0].Value)

	gotU2, err = st.GetUser(ctx, u2.ID)
	require.NoError(t, err)
	assert.Empty(t, gotU2.TeamID)

	// GET /Groups with filter.
	rec = doSCIMRequest(t, handler, http.MethodGet, "/scim/v2/Groups?filter="+url.QueryEscape(`displayName eq "platform-core"`), "tok", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var lr SCIMListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &lr))
	assert.Equal(t, 1, lr.TotalResults)

	// PUT replace group.
	rec = doSCIMRequest(t, handler, http.MethodPut, "/scim/v2/Groups/"+grp.ID, "tok", map[string]any{
		"displayName": "platform-v2",
		"externalId":  "grp-ext-2",
		"members":     []map[string]any{{"value": u2.ID}},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grp))
	assert.Equal(t, "platform-v2", grp.DisplayName)
	require.Len(t, grp.Members, 1)
	assert.Equal(t, u2.ID, grp.Members[0].Value)

	// DELETE group -> detaches u2 and deletes team.
	rec = doSCIMRequest(t, handler, http.MethodDelete, "/scim/v2/Groups/"+grp.ID, "tok", nil)
	require.Equal(t, http.StatusNoContent, rec.Code)

	gotU2, err = st.GetUser(ctx, u2.ID)
	require.NoError(t, err)
	assert.Empty(t, gotU2.TeamID)

	_, err = st.GetTeam(ctx, grp.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}
