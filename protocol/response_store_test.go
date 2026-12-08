package protocol

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/yanolja/ogem/openai"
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
