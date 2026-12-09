package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/state"
)

func sampleStoredResponse(id, owner, text string) StoredResponse {
	uText := "hello " + id
	return StoredResponse{
		OwnerID: owner,
		Response: &ResponsesResponse{
			ID:         id,
			Object:     "response",
			CreatedAt:  1_700_000_000,
			Status:     "completed",
			Model:      "gpt-6.2-sol",
			OutputText: text,
			Output: []ResponseOutputItem{
				{
					Type:   "message",
					ID:     "msg_" + id,
					Status: "completed",
					Role:   "assistant",
					Content: []ResponseOutputContent{
						{Type: "output_text", Text: text, Annotations: []any{"ref1"}},
					},
					Summary: []ResponseOutputContent{
						{Type: "summary_text", Text: "sum"},
					},
				},
			},
			Usage: &ResponseUsage{
				InputTokens:  10,
				OutputTokens: 20,
				TotalTokens:  30,
				InputTokensDetails: &ResponseInputTokensDetails{
					CachedTokens: 4,
				},
				OutputTokensDetails: &ResponseOutputTokensDetails{
					ReasoningTokens: 5,
				},
			},
			Metadata: map[string]string{"env": "prod"},
		},
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &uText}},
		},
	}
}

func sampleGenerationRecord(id, owner string) GenerationRecord {
	return GenerationRecord{
		ID:               id,
		OwnerID:          owner,
		Provider:         "anthropic",
		Region:           "us-east",
		Model:            "claude-sonnet-5-5",
		PromptTokens:     120,
		CompletionTokens: 45,
		CachedTokens:     30,
		ReasoningTokens:  10,
		TotalCostUSD:     0.00125,
		LatencyMs:        412,
		OverheadUs:       850,
		CacheStatus:      "MISS",
		Hedged:           true,
		Streamed:         true,
	}
}

func TestResponseStoreNilAndZeroValueSafety(t *testing.T) {
	var nilStore *ResponseStore
	nilStore.SaveResponse(sampleStoredResponse("resp_1", "tenant-a", "hi"))
	nilStore.SaveGeneration(sampleGenerationRecord("gen_1", "tenant-a"))
	if got, ok := nilStore.GetResponse("resp_1", "tenant-a", true); got != nil || ok {
		t.Fatalf("nil store GetResponse = (%v, %v), want (nil, false)", got, ok)
	}
	if nilStore.DeleteResponse("resp_1", "tenant-a", true) {
		t.Fatal("nil store DeleteResponse expected false")
	}
	if got, ok := nilStore.GetGeneration("gen_1", "tenant-a", true); got != nil || ok {
		t.Fatalf("nil store GetGeneration = (%v, %v), want (nil, false)", got, ok)
	}

	// Zero-value ResponseStore lazily initializes on first save and reads safely before save.
	var zeroStore ResponseStore
	if _, ok := zeroStore.GetResponse("resp_missing", "tenant-a", true); ok {
		t.Fatal("empty zero store should not find response")
	}
	if zeroStore.DeleteResponse("resp_missing", "tenant-a", true) {
		t.Fatal("empty zero store should not delete response")
	}
	if _, ok := zeroStore.GetGeneration("gen_missing", "tenant-a", true); ok {
		t.Fatal("empty zero store should not find generation")
	}

	zeroStore.SaveResponse(sampleStoredResponse("resp_zero", "tenant-a", "ok"))
	zeroStore.SaveGeneration(sampleGenerationRecord("gen_zero", "tenant-a"))
	if got, ok := zeroStore.GetResponse("resp_zero", "tenant-a", false); !ok || got.Response.OutputText != "ok" {
		t.Fatalf("zero store GetResponse failed: %+v, %v", got, ok)
	}
	if got, ok := zeroStore.GetGeneration("gen_zero", "tenant-a", false); !ok || got.Provider != "anthropic" {
		t.Fatalf("zero store GetGeneration failed: %+v, %v", got, ok)
	}
}

func TestResponseStoreCRUDAndDeepCopyIsolation(t *testing.T) {
	store := NewResponseStore(0, 0) // defaults to 10_000 and 24h

	// Blank IDs and nil ResponsesResponse are ignored fail-safely.
	store.SaveResponse(StoredResponse{Response: nil, OwnerID: "tenant-a"})
	store.SaveResponse(StoredResponse{Response: &ResponsesResponse{ID: "  "}, OwnerID: "tenant-a"})
	store.SaveGeneration(GenerationRecord{ID: "   ", OwnerID: "tenant-a"})
	if _, ok := store.GetResponse("  ", "tenant-a", true); ok {
		t.Fatal("blank ID GetResponse should fail")
	}
	if store.DeleteResponse("", "tenant-a", true) {
		t.Fatal("blank ID DeleteResponse should fail")
	}
	if _, ok := store.GetGeneration("", "tenant-a", true); ok {
		t.Fatal("blank ID GetGeneration should fail")
	}

	rec := sampleStoredResponse("resp_1", "tenant-a", "original answer")
	store.SaveResponse(rec)

	// Mutating caller's input after Save must not affect stored record.
	rec.Response.OutputText = "mutated caller"
	rec.Response.Output[0].Content[0].Text = "mutated content"
	rec.Response.Metadata["env"] = "mutated"
	*rec.Messages[0].Content.String = "mutated msg"

	got, ok := store.GetResponse("resp_1", "tenant-a", false)
	if !ok {
		t.Fatal("expected stored response to be found")
	}
	if got.Response.OutputText != "original answer" ||
		got.Response.Output[0].Content[0].Text != "original answer" ||
		got.Response.Metadata["env"] != "prod" ||
		*got.Messages[0].Content.String != "hello resp_1" {
		t.Fatalf("stored record was mutated via caller input: %+v", got)
	}
	if got.Response.Usage == nil || got.Response.Usage.InputTokensDetails.CachedTokens != 4 || got.Response.Usage.OutputTokensDetails.ReasoningTokens != 5 {
		t.Fatalf("usage details not preserved: %+v", got.Response.Usage)
	}

	// Mutating returned record must not affect stored copy.
	got.Response.OutputText = "mutated return"
	got.Response.Metadata["env"] = "hacked"
	got2, ok := store.GetResponse("resp_1", "tenant-a", false)
	if !ok || got2.Response.OutputText != "original answer" || got2.Response.Metadata["env"] != "prod" {
		t.Fatalf("stored record was mutated via returned pointer: %+v", got2)
	}

	// Overwriting an existing response ID replaces its contents.
	store.SaveResponse(sampleStoredResponse("resp_1", "tenant-a", "updated answer"))
	updated, ok := store.GetResponse("resp_1", "tenant-a", false)
	if !ok || updated.Response.OutputText != "updated answer" {
		t.Fatalf("overwrite response failed: %+v, %v", updated, ok)
	}

	// Delete removes the response cleanly.
	if !store.DeleteResponse("resp_1", "tenant-a", false) {
		t.Fatal("expected owner DeleteResponse to succeed")
	}
	if _, ok := store.GetResponse("resp_1", "tenant-a", true); ok {
		t.Fatal("deleted response should no longer be readable")
	}
	if store.DeleteResponse("resp_1", "tenant-a", true) {
		t.Fatal("second DeleteResponse on missing ID should return false")
	}

	// Generation save, get, and overwrite.
	gen := sampleGenerationRecord("gen_1", "tenant-a")
	store.SaveGeneration(gen)
	gotGen, ok := store.GetGeneration("gen_1", "tenant-a", false)
	if !ok {
		t.Fatal("expected generation record to be found")
	}
	if gotGen.Provider != gen.Provider || gotGen.Region != gen.Region || gotGen.Model != gen.Model ||
		gotGen.PromptTokens != gen.PromptTokens || gotGen.CompletionTokens != gen.CompletionTokens ||
		gotGen.CachedTokens != gen.CachedTokens || gotGen.ReasoningTokens != gen.ReasoningTokens ||
		gotGen.TotalCostUSD != gen.TotalCostUSD || gotGen.LatencyMs != gen.LatencyMs ||
		gotGen.OverheadUs != gen.OverheadUs || gotGen.CacheStatus != gen.CacheStatus ||
		!gotGen.Hedged || !gotGen.Streamed {
		t.Fatalf("generation record fields mismatch: got=%+v want=%+v", gotGen, gen)
	}

	gen.Provider = "openai"
	store.SaveGeneration(gen)
	gotGen2, ok := store.GetGeneration("gen_1", "tenant-a", false)
	if !ok || gotGen2.Provider != "openai" {
		t.Fatalf("generation overwrite failed: %+v, %v", gotGen2, ok)
	}
}

func TestResponseStoreTenantIsolation(t *testing.T) {
	store := NewResponseStore(100, time.Hour)
	store.SaveResponse(sampleStoredResponse("resp_a", "tenant-a", "secret-a"))
	store.SaveResponse(sampleStoredResponse("resp_unowned", "", "master-only"))
	store.SaveGeneration(sampleGenerationRecord("gen_a", "tenant-a"))
	store.SaveGeneration(sampleGenerationRecord("gen_unowned", ""))

	// Cross-tenant read MUST fail closed.
	if got, ok := store.GetResponse("resp_a", "tenant-b", false); got != nil || ok {
		t.Fatalf("tenant-b read tenant-a response: (%v, %v)", got, ok)
	}
	if got, ok := store.GetGeneration("gen_a", "tenant-b", false); got != nil || ok {
		t.Fatalf("tenant-b read tenant-a generation: (%v, %v)", got, ok)
	}

	// Cross-tenant delete MUST fail closed and leave tenant-a's response intact.
	if store.DeleteResponse("resp_a", "tenant-b", false) {
		t.Fatal("tenant-b must not delete tenant-a response")
	}
	if _, ok := store.GetResponse("resp_a", "tenant-a", false); !ok {
		t.Fatal("tenant-a response should remain after failed cross-tenant delete")
	}

	// Empty callerOwnerID (non-master) MUST fail closed even for unowned records.
	if _, ok := store.GetResponse("resp_unowned", "", false); ok {
		t.Fatal("non-master empty owner must not read unowned response")
	}
	if store.DeleteResponse("resp_unowned", "", false) {
		t.Fatal("non-master empty owner must not delete unowned response")
	}
	if _, ok := store.GetGeneration("gen_unowned", "", false); ok {
		t.Fatal("non-master empty owner must not read unowned generation")
	}

	// Master can read and delete any tenant's or unowned records.
	if got, ok := store.GetResponse("resp_a", "", true); !ok || got.Response.OutputText != "secret-a" {
		t.Fatalf("master should read tenant-a response: %+v, %v", got, ok)
	}
	if got, ok := store.GetResponse("resp_unowned", "", true); !ok || got.Response.OutputText != "master-only" {
		t.Fatalf("master should read unowned response: %+v, %v", got, ok)
	}
	if got, ok := store.GetGeneration("gen_a", "", true); !ok || got.OwnerID != "tenant-a" {
		t.Fatalf("master should read tenant-a generation: %+v, %v", got, ok)
	}
	if got, ok := store.GetGeneration("gen_unowned", "", true); !ok || got.ID != "gen_unowned" {
		t.Fatalf("master should read unowned generation: %+v, %v", got, ok)
	}
	if !store.DeleteResponse("resp_a", "", true) {
		t.Fatal("master should delete tenant-a response")
	}
	if _, ok := store.GetResponse("resp_a", "tenant-a", false); ok {
		t.Fatal("deleted response still present")
	}
}

func TestResponseStoreCapacityEviction(t *testing.T) {
	store := NewResponseStore(3, time.Hour)

	for i := 1; i <= 5; i++ {
		store.SaveResponse(sampleStoredResponse(fmt.Sprintf("resp_%d", i), "tenant-a", fmt.Sprintf("val_%d", i)))
		store.SaveGeneration(sampleGenerationRecord(fmt.Sprintf("gen_%d", i), "tenant-a"))
	}

	var keptResp, keptGen []string
	for i := 1; i <= 5; i++ {
		rID := fmt.Sprintf("resp_%d", i)
		if _, ok := store.GetResponse(rID, "tenant-a", false); ok {
			keptResp = append(keptResp, rID)
		}
		gID := fmt.Sprintf("gen_%d", i)
		if _, ok := store.GetGeneration(gID, "tenant-a", false); ok {
			keptGen = append(keptGen, gID)
		}
	}

	wantResp := []string{"resp_3", "resp_4", "resp_5"}
	wantGen := []string{"gen_3", "gen_4", "gen_5"}
	if !reflect.DeepEqual(keptResp, wantResp) {
		t.Fatalf("retained responses = %v, want %v", keptResp, wantResp)
	}
	if !reflect.DeepEqual(keptGen, wantGen) {
		t.Fatalf("retained generations = %v, want %v", keptGen, wantGen)
	}
}

func TestResponseStoreTTLExpiry(t *testing.T) {
	current := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	store := NewResponseStore(10, 10*time.Minute)
	store.nowFn = func() time.Time { return current }

	store.SaveResponse(sampleStoredResponse("resp_ttl", "tenant-a", "ephemeral"))
	store.SaveGeneration(sampleGenerationRecord("gen_ttl", "tenant-a"))

	// Just before expiry: readable.
	current = current.Add(9*time.Minute + 59*time.Second)
	if _, ok := store.GetResponse("resp_ttl", "tenant-a", false); !ok {
		t.Fatal("response should still be valid before TTL")
	}
	if _, ok := store.GetGeneration("gen_ttl", "tenant-a", false); !ok {
		t.Fatal("generation should still be valid before TTL")
	}

	// At/past expiry: Get returns false and Delete returns false.
	current = current.Add(2 * time.Second)
	if _, ok := store.GetResponse("resp_ttl", "tenant-a", true); ok {
		t.Fatal("expired response must not be readable")
	}
	if _, ok := store.GetGeneration("gen_ttl", "tenant-a", true); ok {
		t.Fatal("expired generation must not be readable")
	}
	if store.DeleteResponse("resp_ttl", "tenant-a", true) {
		t.Fatal("DeleteResponse on expired response should return false")
	}

	// Subsequent save actively purges expired entries from FIFO queues.
	store.SaveResponse(sampleStoredResponse("resp_old", "tenant-a", "old"))
	store.SaveGeneration(sampleGenerationRecord("gen_old", "tenant-a"))
	current = current.Add(15 * time.Minute)
	store.SaveResponse(sampleStoredResponse("resp_fresh", "tenant-a", "fresh"))
	store.SaveGeneration(sampleGenerationRecord("gen_fresh", "tenant-a"))

	store.mu.RLock()
	respLen := len(store.responses)
	genLen := len(store.generations)
	store.mu.RUnlock()
	if respLen != 1 || genLen != 1 {
		t.Fatalf("expired entries were not evicted on save: respLen=%d genLen=%d", respLen, genLen)
	}
}

func TestResponseStoreConcurrentRaceSafety(t *testing.T) {
	store := NewResponseStore(64, time.Hour)

	const workers = 16
	const opsPerWorker = 100

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		workerID := w
		go func() {
			defer wg.Done()
			owner := fmt.Sprintf("tenant-%d", workerID%4)
			otherOwner := fmt.Sprintf("tenant-%d", (workerID+1)%4)
			for i := 0; i < opsPerWorker; i++ {
				respID := fmt.Sprintf("resp_%d_%d", workerID, i%20)
				genID := fmt.Sprintf("gen_%d_%d", workerID, i%20)

				store.SaveResponse(sampleStoredResponse(respID, owner, "ok"))
				store.SaveGeneration(sampleGenerationRecord(genID, owner))

				if got, ok := store.GetResponse(respID, owner, false); ok && got.Response != nil {
					got.Response.OutputText = "local-mutation"
				}
				if _, ok := store.GetResponse(respID, otherOwner, false); ok {
					t.Errorf("tenant isolation violation: %s read %s's %s", otherOwner, owner, respID)
				}
				_, _ = store.GetGeneration(genID, owner, false)
				if _, ok := store.GetGeneration(genID, otherOwner, false); ok {
					t.Errorf("generation isolation violation: %s read %s's %s", otherOwner, owner, genID)
				}
				if i%5 == 0 {
					store.DeleteResponse(respID, owner, false)
				}
			}
		}()
	}
	wg.Wait()
}

func TestResponseStoreDeltaHistoryCycleDepthAndTenantIsolation(t *testing.T) {
	store := NewResponseStoreWithConfig(ResponseStoreConfig{
		MaxEntries:      100,
		TTL:             time.Hour,
		MaxHistoryDepth: 4,
	})

	u1, a1 := "Turn 1 user", "Turn 1 assistant"
	u2, a2 := "Turn 2 user", "Turn 2 assistant"
	u3, a3 := "Turn 3 user", "Turn 3 assistant"

	store.SaveResponse(StoredResponse{
		OwnerID:  "tenant-a",
		Response: &ResponsesResponse{ID: "resp_t1", Status: "completed"},
		TurnMessages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &u1}},
			{Role: "assistant", Content: &openai.MessageContent{String: &a1}},
		},
	})
	store.SaveResponse(StoredResponse{
		OwnerID:          "tenant-a",
		ParentResponseID: "resp_t1",
		Response:         &ResponsesResponse{ID: "resp_t2", Status: "completed"},
		TurnMessages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &u2}},
			{Role: "assistant", Content: &openai.MessageContent{String: &a2}},
		},
	})
	store.SaveResponse(StoredResponse{
		OwnerID:          "tenant-a",
		ParentResponseID: "resp_t2",
		Response:         &ResponsesResponse{ID: "resp_t3", Status: "completed"},
		TurnMessages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &u3}},
			{Role: "assistant", Content: &openai.MessageContent{String: &a3}},
		},
	})

	hist, err := store.GetConversationHistory("resp_t3", "tenant-a", false)
	if err != nil {
		t.Fatalf("GetConversationHistory failed: %v", err)
	}
	if len(hist) != 6 {
		t.Fatalf("expected 6 messages, got %d", len(hist))
	}
	wantTexts := []string{u1, a1, u2, a2, u3, a3}
	for i, want := range wantTexts {
		if *hist[i].Content.String != want {
			t.Fatalf("hist[%d] = %q, want %q", i, *hist[i].Content.String, want)
		}
	}

	// Cross-tenant attempt fails closed with ErrResponseNotFound.
	if _, err := store.GetConversationHistory("resp_t3", "tenant-b", false); !errors.Is(err, ErrResponseNotFound) {
		t.Fatalf("cross-tenant GetConversationHistory err = %v, want ErrResponseNotFound", err)
	}

	// Cross-tenant parent pointer fails closed even if child belongs to tenant-b.
	store.SaveResponse(StoredResponse{
		OwnerID:          "tenant-b",
		ParentResponseID: "resp_t1",
		Response:         &ResponsesResponse{ID: "resp_b_hijack", Status: "completed"},
		TurnMessages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &u2}},
		},
	})
	if _, err := store.GetConversationHistory("resp_b_hijack", "tenant-b", false); !errors.Is(err, ErrResponseNotFound) {
		t.Fatalf("cross-tenant parent hijack err = %v, want ErrResponseNotFound", err)
	}

	// Cycle detection fails closed with ErrHistoryCycleDetected.
	store.SaveResponse(StoredResponse{
		OwnerID:          "tenant-a",
		ParentResponseID: "resp_cyc_b",
		Response:         &ResponsesResponse{ID: "resp_cyc_a", Status: "completed"},
		TurnMessages:     []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &u1}}},
	})
	store.SaveResponse(StoredResponse{
		OwnerID:          "tenant-a",
		ParentResponseID: "resp_cyc_a",
		Response:         &ResponsesResponse{ID: "resp_cyc_b", Status: "completed"},
		TurnMessages:     []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &u2}}},
	})
	if _, err := store.GetConversationHistory("resp_cyc_a", "tenant-a", false); !errors.Is(err, ErrHistoryCycleDetected) {
		t.Fatalf("cycle err = %v, want ErrHistoryCycleDetected", err)
	}

	// Depth limit enforcement (> 4 hops) fails closed with ErrHistoryDepthExceeded.
	store.SaveResponse(StoredResponse{
		OwnerID:          "tenant-a",
		ParentResponseID: "resp_t3",
		Response:         &ResponsesResponse{ID: "resp_t4", Status: "completed"},
		TurnMessages:     []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &u1}}},
	})
	store.SaveResponse(StoredResponse{
		OwnerID:          "tenant-a",
		ParentResponseID: "resp_t4",
		Response:         &ResponsesResponse{ID: "resp_t5", Status: "completed"},
		TurnMessages:     []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &u2}}},
	})
	if _, err := store.GetConversationHistory("resp_t5", "tenant-a", false); !errors.Is(err, ErrHistoryDepthExceeded) {
		t.Fatalf("depth limit err = %v, want ErrHistoryDepthExceeded", err)
	}
}

func TestResponseStoreByteLimitsPerOwnerAndGlobal(t *testing.T) {
	store := NewResponseStoreWithConfig(ResponseStoreConfig{
		MaxEntries:       100,
		TTL:              time.Hour,
		MaxBytesPerOwner: 3000,
		MaxTotalBytes:    4500,
	})

	big1 := strings.Repeat("a", 1200)
	big2 := strings.Repeat("b", 1200)
	big3 := strings.Repeat("c", 1200)

	// Per-owner cap (3000 bytes): tenant-a can hold ~2 entries (~1500 each), 3rd evicts 1st.
	store.SaveResponse(sampleStoredResponse("resp_a1", "tenant-a", big1))
	store.SaveResponse(sampleStoredResponse("resp_a2", "tenant-a", big2))
	store.SaveResponse(sampleStoredResponse("resp_a3", "tenant-a", big3))

	if _, ok := store.GetResponse("resp_a1", "tenant-a", false); ok {
		t.Fatal("expected resp_a1 to be evicted by per-owner byte cap")
	}
	if _, ok := store.GetResponse("resp_a3", "tenant-a", false); !ok {
		t.Fatal("expected resp_a3 to be retained")
	}

	// Global cap (4500 bytes): adding tenant-b entries keeps totalBytes <= MaxTotalBytes.
	store.SaveResponse(sampleStoredResponse("resp_b1", "tenant-b", big1))
	store.SaveResponse(sampleStoredResponse("resp_b2", "tenant-b", big2))

	store.mu.RLock()
	total := store.totalBytes
	ownerA := store.ownerBytes["tenant-a"]
	ownerB := store.ownerBytes["tenant-b"]
	store.mu.RUnlock()

	if total > 4500 {
		t.Fatalf("totalBytes=%d exceeded MaxTotalBytes=4500", total)
	}
	if ownerA > 3000 || ownerB > 3000 {
		t.Fatalf("ownerBytes exceeded MaxBytesPerOwner=3000: a=%d b=%d", ownerA, ownerB)
	}

	// Oversized single entry (> MaxBytesPerOwner) is rejected without wiping existing entries.
	store.SaveResponse(sampleStoredResponse("resp_huge", "tenant-b", strings.Repeat("z", 5000)))
	if _, ok := store.GetResponse("resp_huge", "tenant-b", false); ok {
		t.Fatal("oversized entry exceeding MaxBytesPerOwner must not be stored")
	}
	if _, ok := store.GetResponse("resp_b2", "tenant-b", false); !ok {
		t.Fatal("existing entry should survive rejected oversized save")
	}
}

func TestStateResponseStoreWithStateMemoryManager(t *testing.T) {
	// Compile-time checks verifying both state managers satisfy KVStore.
	var _ KVStore = (*state.MemoryManager)(nil)
	var _ KVStore = (*state.ValkeyManager)(nil)

	memMgr, stopCleanup := state.NewMemoryManager(4 << 20)
	defer stopCleanup()
	defer func() { _ = memMgr.Close() }()

	// Simulate two gateway replicas sharing the same KVStore.
	replicaA := NewStateResponseStore(memMgr, time.Hour)
	replicaB := NewStateResponseStore(memMgr, time.Hour)

	u1, a1 := "hello from replica A", "reply 1"
	u2 := "follow up on replica B"
	replicaA.SaveResponse(StoredResponse{
		OwnerID:  "tenant-x",
		Response: &ResponsesResponse{ID: "resp_shared_1", Status: "completed", OutputText: a1},
		TurnMessages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &u1}},
			{Role: "assistant", Content: &openai.MessageContent{String: &a1}},
		},
	})
	replicaB.SaveResponse(StoredResponse{
		OwnerID:          "tenant-x",
		ParentResponseID: "resp_shared_1",
		Response:         &ResponsesResponse{ID: "resp_shared_2", Status: "completed", OutputText: "reply 2"},
		TurnMessages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &u2}},
		},
	})

	// Replica B reads Replica A's response and reconstructs full history.
	got, ok := replicaB.GetResponse("resp_shared_1", "tenant-x", false)
	if !ok || got.Response.OutputText != a1 {
		t.Fatalf("replicaB GetResponse failed: %+v, %v", got, ok)
	}
	if _, ok := replicaB.GetResponse("resp_shared_1", "tenant-other", false); ok {
		t.Fatal("cross-tenant read on StateResponseStore must fail closed")
	}

	hist, err := replicaA.GetConversationHistory("resp_shared_2", "tenant-x", false)
	if err != nil {
		t.Fatalf("StateResponseStore GetConversationHistory failed: %v", err)
	}
	if len(hist) != 3 || *hist[0].Content.String != u1 || *hist[2].Content.String != u2 {
		t.Fatalf("unexpected history: %+v", hist)
	}

	// Delete on replicaA tombstones across replicaB; cross-tenant delete rejected.
	if replicaB.DeleteResponse("resp_shared_1", "tenant-other", false) {
		t.Fatal("cross-tenant DeleteResponse must return false")
	}
	if !replicaA.DeleteResponse("resp_shared_1", "tenant-x", false) {
		t.Fatal("owner DeleteResponse expected true")
	}
	if _, ok := replicaB.GetResponse("resp_shared_1", "tenant-x", true); ok {
		t.Fatal("tombstoned response must not be visible on replicaB")
	}
	if replicaB.DeleteResponse("resp_shared_1", "tenant-x", true) {
		t.Fatal("second DeleteResponse on tombstoned entry must return false")
	}

	// Generation attribution save/get with strict tenant isolation.
	gen := sampleGenerationRecord("gen_shared_1", "tenant-x")
	replicaA.SaveGeneration(gen)
	gotGen, ok := replicaB.GetGeneration("gen_shared_1", "tenant-x", false)
	if !ok || gotGen.Model != gen.Model {
		t.Fatalf("replicaB GetGeneration failed: %+v, %v", gotGen, ok)
	}
	if _, ok := replicaB.GetGeneration("gen_shared_1", "tenant-other", false); ok {
		t.Fatal("cross-tenant GetGeneration must fail closed")
	}
	if _, ok := replicaB.GetGeneration("gen_shared_1", "", true); !ok {
		t.Fatal("master GetGeneration must succeed")
	}

	// Nil receiver / nil KV safety.
	var nilState *StateResponseStore
	nilState.SaveResponse(sampleStoredResponse("r", "t", "x"))
	nilState.SaveGeneration(gen)
	if _, ok := nilState.GetResponse("r", "t", true); ok {
		t.Fatal("nil StateResponseStore GetResponse must fail")
	}
	if nilState.DeleteResponse("r", "t", true) {
		t.Fatal("nil StateResponseStore DeleteResponse must fail")
	}
	if _, err := nilState.GetConversationHistory("r", "t", true); !errors.Is(err, ErrResponseNotFound) {
		t.Fatalf("nil StateResponseStore GetConversationHistory err = %v", err)
	}
	if _, ok := nilState.GetGeneration("g", "t", true); ok {
		t.Fatal("nil StateResponseStore GetGeneration must fail")
	}
}

func TestToOpenRouterGeneration(t *testing.T) {
	created := time.Date(2026, 12, 8, 17, 30, 0, 0, time.UTC)
	rec := &GenerationRecord{
		ID:               "gen_abc123",
		OwnerID:          "secret-tenant-owner-id",
		Provider:         "anthropic",
		Region:           "us-east",
		Model:            "claude-sonnet-5-5",
		PromptTokens:     1000,
		CompletionTokens: 250,
		CachedTokens:     400,
		ReasoningTokens:  80,
		TotalCostUSD:     0.0125,
		LatencyMs:        640,
		Streamed:         true,
		CreatedAt:        created,
	}

	env := ToOpenRouterGeneration(rec)
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal OpenRouterGenerationEnvelope failed: %v", err)
	}
	jsonStr := string(raw)

	// Must NEVER expose owner_id or internal fields!
	if strings.Contains(jsonStr, "owner_id") || strings.Contains(jsonStr, "secret-tenant-owner-id") {
		t.Fatalf("OpenRouter generation payload leaked owner_id: %s", jsonStr)
	}

	var decoded map[string]map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	data := decoded["data"]
	if data["id"] != "gen_abc123" ||
		data["model"] != "claude-sonnet-5-5" ||
		data["provider_name"] != "anthropic" ||
		data["tokens_prompt"] != float64(1000) ||
		data["tokens_completion"] != float64(250) ||
		data["native_tokens_cached"] != float64(400) ||
		data["native_tokens_reasoning"] != float64(80) ||
		data["total_cost"] != 0.0125 ||
		data["latency"] != float64(640) ||
		data["generation_time"] != float64(640) ||
		data["streamed"] != true ||
		data["created_at"] != "2026-12-08T17:30:00Z" {
		t.Fatalf("unexpected OpenRouter generation payload: %+v", data)
	}

	// Nil record returns empty envelope safely.
	empty := ToOpenRouterGeneration(nil)
	if empty.Data.ID != "" {
		t.Fatalf("expected empty envelope for nil record, got %+v", empty)
	}
}

func TestResponseStoreWaveA2_RawInputItemsAndEnrichedGeneration(t *testing.T) {
	store := NewResponseStore(16, time.Hour)
	strPtr := func(s string) *string { return &s }
	i32Ptr := func(v int32) *int32 { return &v }
	f32Ptr := func(v float32) *float32 { return &v }
	boolPtr := func(b bool) *bool { return &b }

	rawItems := []json.RawMessage{
		json.RawMessage(`{"type":"message","role":"user","content":"Hello"}`),
		json.RawMessage(`{"type":"function_call_output","call_id":"c1","output":"ok"}`),
	}
	rec := StoredResponse{
		OwnerID:       "tenant-w2",
		RawInputItems: rawItems,
		Response: &ResponsesResponse{
			ID:                 "resp_w2_1",
			Status:             "completed",
			Error:              &ResponseError{Code: "none", Message: ""},
			ParallelToolCalls:  true,
			Tools:              []ResponseTool{{Type: "function", Name: "f1", Parameters: json.RawMessage(`{"type":"object"}`)}},
			ToolChoice:         &ResponseToolChoice{Mode: "auto"},
			Truncation:         "disabled",
			Instructions:       strPtr("Be helpful"),
			MaxOutputTokens:    i32Ptr(256),
			PreviousResponseID: strPtr("resp_w2_0"),
			Reasoning:          &ResponseReasoning{Effort: "low"},
			Temperature:        f32Ptr(0.7),
			TopP:               f32Ptr(0.9),
			Output: []ResponseOutputItem{{
				ID:   "msg_1",
				Type: "message",
				Content: []ResponseOutputContent{
					{Type: "output_text", Text: "hi", Annotations: []any{}},
					{Type: "refusal", Refusal: "nope"},
				},
			}},
		},
		TurnMessages: []openai.Message{{
			Role: "user",
			Content: &openai.MessageContent{
				Parts: []openai.Part{
					{Type: "input_audio", InputAudio: &openai.InputAudio{Data: "AA==", Format: "wav"}},
					{Type: "file", File: &openai.FilePart{FileID: "f_1", FileData: "ZGF0YQ==", Filename: "a.pdf"}},
					{Type: "refusal", Refusal: strPtr("refused")},
					{Type: "document", Document: &openai.DocumentPart{SourceType: "text", Text: "doc text", Title: "T", Context: "C", CitationsEnabled: boolPtr(true)}},
				},
			},
			ThinkingBlocks: []openai.ThinkingBlock{
				{Type: "thinking", Thinking: "step 1", Signature: "sig_1"},
				{Type: "redacted_thinking", Data: "enc_1"},
			},
		}},
	}
	store.SaveResponse(rec)

	// Mutate caller slice to verify deep copy isolation on save.
	rawItems[0][0] = 'X'

	got, ok := store.GetResponse("resp_w2_1", "tenant-w2", false)
	if !ok || got == nil {
		t.Fatal("expected stored response")
	}
	if len(got.RawInputItems) != 2 || string(got.RawInputItems[0]) != `{"type":"message","role":"user","content":"Hello"}` {
		t.Fatalf("unexpected RawInputItems: %+v", got.RawInputItems)
	}
	if got.Response.Error == nil || *got.Response.Instructions != "Be helpful" || *got.Response.MaxOutputTokens != 256 || *got.Response.PreviousResponseID != "resp_w2_0" || *got.Response.Temperature != 0.7 || *got.Response.TopP != 0.9 {
		t.Fatalf("missing cloned ResponsesResponse fields: %+v", got.Response)
	}

	// Mutate retrieved copy and confirm store copy is unaffected.
	got.RawInputItems[0][0] = 'Y'
	got.Response.Error.Code = "mutated"
	*got.Response.Instructions = "mutated"
	got.Response.Tools[0].Name = "mutated"
	got.Response.ToolChoice.Mode = "none"
	got.Response.Reasoning.Effort = "high"

	got2, ok := store.GetResponse("resp_w2_1", "tenant-w2", false)
	if !ok || string(got2.RawInputItems[0]) != `{"type":"message","role":"user","content":"Hello"}` {
		t.Fatalf("RawInputItems mutated through retrieved copy: %+v", got2.RawInputItems)
	}
	if got2.Response.Error.Code != "none" || *got2.Response.Instructions != "Be helpful" || got2.Response.Tools[0].Name != "f1" || got2.Response.ToolChoice.Mode != "auto" || got2.Response.Reasoning.Effort != "low" {
		t.Fatalf("ResponsesResponse mutated through retrieved copy: %+v", got2.Response)
	}

	// Enriched GenerationRecord & ToOpenRouterGeneration.
	gen := GenerationRecord{
		ID:                     "gen_w2_1",
		OwnerID:                "tenant-w2",
		Provider:               "openrouter",
		Region:                 "global",
		Model:                  "gpt-6.2-sol",
		PromptTokens:           100,
		CompletionTokens:       50,
		NativeTokensPrompt:     105,
		NativeTokensCompletion: 52,
		TotalCostUSD:           0.0042,
		Usage:                  0.0045,
		FinishReason:           "stop",
		HTTPReferer:            "https://app.example.com",
		AppTitle:               "MyApp",
		Cancelled:              true,
		IsBYOK:                 true,
		LatencyMs:              310,
		Streamed:               true,
		CreatedAt:              time.Now().UTC(),
	}
	store.SaveGeneration(gen)
	gotGen, ok := store.GetGeneration("gen_w2_1", "tenant-w2", false)
	if !ok || gotGen.NativeTokensPrompt != 105 || gotGen.FinishReason != "stop" || !gotGen.IsBYOK || !gotGen.Cancelled {
		t.Fatalf("unexpected enriched generation record: %+v", gotGen)
	}
	env := ToOpenRouterGeneration(gotGen)
	if env.Data.NativeTokensPrompt != 105 || env.Data.NativeTokensCompletion != 52 || env.Data.Usage != 0.0045 ||
		env.Data.FinishReason != "stop" || env.Data.HTTPReferer != "https://app.example.com" || env.Data.AppTitle != "MyApp" ||
		!env.Data.Cancelled || !env.Data.IsBYOK {
		t.Fatalf("unexpected OpenRouterGenerationData: %+v", env.Data)
	}

	// Fallback behavior when NativeTokens* and Usage are 0.
	fallbackEnv := ToOpenRouterGeneration(&GenerationRecord{
		ID:               "gen_w2_fb",
		PromptTokens:     80,
		CompletionTokens: 20,
		TotalCostUSD:     0.002,
	})
	if fallbackEnv.Data.NativeTokensPrompt != 80 || fallbackEnv.Data.NativeTokensCompletion != 20 || fallbackEnv.Data.Usage != 0.002 {
		t.Fatalf("expected fallback native tokens and usage, got %+v", fallbackEnv.Data)
	}
}
