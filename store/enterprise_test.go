package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterprisePlatformTablesCRUD(t *testing.T) {
	ctx := context.Background()
	st, err := Open(Config{Driver: "sqlite", DSN: ":memory:"})
	require.NoError(t, err)
	defer func() { _ = st.Close() }()

	// SCIM Tokens
	tok := &SCIMTokenRecord{
		Name:           "okta-prod",
		TokenHash:      "sha256-hash-1",
		OrgID:          "org-1",
		AllowedDomains: []string{"example.com"},
		Active:         true,
	}
	require.NoError(t, st.CreateSCIMToken(ctx, tok))
	assert.ErrorIs(t, st.CreateSCIMToken(ctx, &SCIMTokenRecord{Name: "dup", TokenHash: "sha256-hash-1", Active: true}), ErrAlreadyExists)
	gotTok, err := st.GetSCIMTokenByHash(ctx, "sha256-hash-1")
	require.NoError(t, err)
	assert.Equal(t, "okta-prod", gotTok.Name)
	assert.Equal(t, []string{"example.com"}, gotTok.AllowedDomains)
	require.NoError(t, st.TouchSCIMToken(ctx, tok.ID, time.Now().UTC()))
	toks, err := st.ListSCIMTokens(ctx)
	require.NoError(t, err)
	require.Len(t, toks, 1)
	assert.NotNil(t, toks[0].LastUsedAt)
	require.NoError(t, st.DeleteSCIMToken(ctx, tok.ID))

	// BlockUserVirtualKeys
	user := &User{Email: "scim-user@example.com", Role: "viewer", Status: "active"}
	require.NoError(t, st.CreateUser(ctx, user))
	vk := &VirtualKeyRecord{ID: "vk-1", KeyHash: "khash-1", KeyPrefix: "ogem_", Name: "user-key", UserID: user.ID, IsActive: true}
	require.NoError(t, st.InsertVirtualKey(ctx, vk))
	n, err := st.BlockUserVirtualKeys(ctx, user.ID, "scim_deprovisioned")
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	gotVK, err := st.GetVirtualKeyByID(ctx, vk.ID)
	require.NoError(t, err)
	assert.True(t, gotVK.Blocked)
	assert.False(t, gotVK.IsActive)
	assert.Equal(t, "scim_deprovisioned", gotVK.BlockedReason)

	// MCP Servers
	require.NoError(t, st.UpsertMCPServer(ctx, &MCPServerRecord{Name: "github", ConfigJSON: `{"url":"https://mcp.example.com"}`, Enabled: true}))
	mcps, err := st.ListMCPServers(ctx)
	require.NoError(t, err)
	require.Len(t, mcps, 1)
	require.NoError(t, st.DeleteMCPServer(ctx, "github"))

	// A2A Agents + Kill Switch
	ag := &A2AAgentRecord{Name: "researcher", Adapter: "a2a", EndpointURL: "https://agent.example.com", AllowedTeams: []string{"team-1"}, Enabled: true}
	require.NoError(t, st.UpsertA2AAgent(ctx, ag))
	require.NoError(t, st.SetA2AAgentKilled(ctx, "researcher", true, "incident"))
	gotAg, err := st.GetA2AAgent(ctx, "researcher")
	require.NoError(t, err)
	assert.True(t, gotAg.Killed)
	assert.Equal(t, "incident", gotAg.KilledReason)
	ags, err := st.ListA2AAgents(ctx)
	require.NoError(t, err)
	require.Len(t, ags, 1)
	require.NoError(t, st.DeleteA2AAgent(ctx, "researcher"))

	// Guardrail Policies
	require.NoError(t, st.UpsertGuardrailPolicy(ctx, &GuardrailPolicyRecord{Name: "presidio-pii", Kind: "presidio", Mode: "pre_call", ConfigJSON: `{"score_threshold":0.7}`, ScopeTeamID: "team-1", Enabled: true}))
	pols, err := st.ListGuardrailPolicies(ctx)
	require.NoError(t, err)
	require.Len(t, pols, 1)
	require.NoError(t, st.DeleteGuardrailPolicy(ctx, "presidio-pii"))

	// Vector Stores, Files & Chunks
	vs := &VectorStoreRecord{Name: "docs", TenantID: "t1", EmbeddingModel: "text-embedding-3-small", Dimensions: 3}
	require.NoError(t, st.CreateVectorStore(ctx, vs))
	vsf := &VectorStoreFileRecord{VectorStoreID: vs.ID, FileID: "file-1", Filename: "guide.md", UsageBytes: 120}
	require.NoError(t, st.AddVectorStoreFileAndChunks(ctx, vsf, []*VectorChunkRecord{
		{Content: "hello world", Embedding: []float64{0.1, 0.2, 0.3}, Attributes: map[string]string{"src": "guide"}},
	}))
	chunks, err := st.ListVectorChunks(ctx, vs.ID)
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.Equal(t, []float64{0.1, 0.2, 0.3}, chunks[0].Embedding)
	gotVS, err := st.GetVectorStore(ctx, vs.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotVS.FileCount)
	assert.Equal(t, int64(120), gotVS.UsageBytes)
	require.NoError(t, st.DeleteVectorStoreFile(ctx, vs.ID, vsf.ID))
	require.NoError(t, st.DeleteVectorStore(ctx, vs.ID))

	// Prompts & Versions
	pr := &PromptRecord{Name: "welcome", TenantID: "t1", Tags: []string{"prod"}}
	require.NoError(t, st.CreatePrompt(ctx, pr, &PromptVersionRecord{Template: "Hi {{name}}", Variables: []string{"name"}}))
	v2, err := st.AddPromptVersion(ctx, pr.ID, &PromptVersionRecord{Template: "Hello {{name}}!", Variables: []string{"name"}, CommitMessage: "formal"})
	require.NoError(t, err)
	assert.Equal(t, 2, v2.Version)
	gotV, err := st.GetPromptVersion(ctx, pr.ID, 0)
	require.NoError(t, err)
	assert.Equal(t, "Hello {{name}}!", gotV.Template)
	vers, err := st.ListPromptVersions(ctx, pr.ID)
	require.NoError(t, err)
	require.Len(t, vers, 2)
	require.NoError(t, st.DeletePrompt(ctx, pr.ID))

	// Evals & Runs
	ev := &EvalRecord{Name: "qa-eval", TenantID: "t1", TestingCriteria: `[{"type":"contains","expected":"paris"}]`}
	require.NoError(t, st.CreateEval(ctx, ev))
	run := &EvalRunRecord{EvalID: ev.ID, Name: "run-1", Status: "completed", Model: "gpt-4o", ResultCounts: `{"passed":1,"failed":0}`}
	require.NoError(t, st.SaveEvalRun(ctx, run))
	gotRun, err := st.GetEvalRun(ctx, ev.ID, run.ID)
	require.NoError(t, err)
	assert.Equal(t, "completed", gotRun.Status)
	require.NoError(t, st.DeleteEval(ctx, ev.ID))

	// Video Jobs
	vj := &VideoJobRecord{TenantID: "t1", Provider: "openai", Model: "sora-2", Prompt: "sunrise", Status: "queued", Seconds: 5, Size: "1280x720"}
	require.NoError(t, st.SaveVideoJob(ctx, vj))
	vj.Status = "completed"
	vj.Progress = 100
	require.NoError(t, st.SaveVideoJob(ctx, vj))
	gotVJ, err := st.GetVideoJob(ctx, vj.ID)
	require.NoError(t, err)
	assert.Equal(t, "completed", gotVJ.Status)
	require.NoError(t, st.DeleteVideoJob(ctx, vj.ID))
}
