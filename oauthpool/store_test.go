package oauthpool

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfigOptInSafety(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Enabled {
		t.Fatal("DefaultConfig().Enabled must be false (strictly opt-in)")
	}
	if cfg.SelectionStrategy != StrategyFillFirst {
		t.Fatalf("expected default strategy %q, got %q", StrategyFillFirst, cfg.SelectionStrategy)
	}
	if cfg.RefreshAhead != DefaultRefreshAhead {
		t.Fatalf("expected default RefreshAhead %v, got %v", DefaultRefreshAhead, cfg.RefreshAhead)
	}
	if cfg.CooldownDefault != DefaultCooldownDuration {
		t.Fatalf("expected default CooldownDefault %v, got %v", DefaultCooldownDuration, cfg.CooldownDefault)
	}
	for _, p := range AllProviders() {
		pcfg, err := cfg.ProviderConfig(p)
		if err != nil {
			t.Fatalf("ProviderConfig(%s) failed: %v", p, err)
		}
		if pcfg.TokenURL == "" || pcfg.APIBaseURL == "" {
			t.Fatalf("provider %s missing default URLs: %+v", p, pcfg)
		}
	}

	// Merging partial override keeps defaults for unset fields.
	custom := Config{
		Enabled: false,
		Providers: map[ProviderType]ProviderOAuthConfig{
			ProviderClaude: {APIBaseURL: "http://127.0.0.1:9999"},
		},
	}
	merged, err := custom.ProviderConfig(ProviderClaude)
	if err != nil {
		t.Fatalf("ProviderConfig override failed: %v", err)
	}
	if merged.APIBaseURL != "http://127.0.0.1:9999" {
		t.Fatalf("expected overridden APIBaseURL, got %q", merged.APIBaseURL)
	}
	if merged.AuthorizeURL == "" || merged.TokenURL == "" {
		t.Fatalf("expected default OAuth URLs preserved, got %+v", merged)
	}
}

func TestAccountJSONNeverSerializesSecrets(t *testing.T) {
	// #nosec G101 -- synthetic test secrets verifying encryption and zero leakage
	acct := &Account{
		ID:           "acct-sec-1",
		Provider:     ProviderCopilot,
		Email:        "dev@example.com",
		Label:        "work",
		AccessToken:  "ACCESS_SECRET_DO_NOT_LEAK",
		RefreshToken: "REFRESH_SECRET_DO_NOT_LEAK",
		IDToken:      "ID_TOKEN_DO_NOT_LEAK",
		CopilotToken: "COPILOT_JWT_DO_NOT_LEAK",
		ProxyURL:     "http://proxyuser:proxypass@127.0.0.1:8080",
		Enabled:      true,
		Status:       StatusActive,
	}

	rawAcct, err := json.Marshal(acct)
	if err != nil {
		t.Fatalf("marshal Account: %v", err)
	}
	for _, forbidden := range []string{
		"ACCESS_SECRET_DO_NOT_LEAK",
		"REFRESH_SECRET_DO_NOT_LEAK",
		"ID_TOKEN_DO_NOT_LEAK",
		"COPILOT_JWT_DO_NOT_LEAK",
	} {
		if strings.Contains(string(rawAcct), forbidden) {
			t.Fatalf("Account JSON leaked secret %q: %s", forbidden, string(rawAcct))
		}
	}

	pub := acct.ToPublic(nil)
	rawPub, err := json.Marshal(pub)
	if err != nil {
		t.Fatalf("marshal PublicAccount: %v", err)
	}
	for _, forbidden := range []string{
		"ACCESS_SECRET_DO_NOT_LEAK",
		"REFRESH_SECRET_DO_NOT_LEAK",
		"ID_TOKEN_DO_NOT_LEAK",
		"COPILOT_JWT_DO_NOT_LEAK",
		"proxypass",
	} {
		if strings.Contains(string(rawPub), forbidden) {
			t.Fatalf("PublicAccount JSON leaked sensitive value %q: %s", forbidden, string(rawPub))
		}
	}
	if !strings.Contains(pub.ProxyURL, "redacted@127.0.0.1:8080") {
		t.Fatalf("expected redacted proxy URL, got %q", pub.ProxyURL)
	}
}

func TestStoreEncryptDecryptAndTamperDetection(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, "test-master-encryption-key-material")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	plaintext := []byte(`{"secret":"highly-confidential-oauth-token"}`)
	enc1, err := store.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("Encrypt #1 failed: %v", err)
	}
	enc2, err := store.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("Encrypt #2 failed: %v", err)
	}
	if bytes.Equal(enc1, enc2) {
		t.Fatal("two encryptions of identical plaintext must use random salt/nonce and produce distinct ciphertexts")
	}
	if bytes.Contains(enc1, []byte("highly-confidential-oauth-token")) {
		t.Fatal("encrypted ciphertext must not contain plaintext")
	}

	dec, err := store.Decrypt(enc1)
	if err != nil {
		t.Fatalf("Decrypt failed: %v", err)
	}
	if !bytes.Equal(dec, plaintext) {
		t.Fatalf("decrypted mismatch: got %q want %q", dec, plaintext)
	}

	// Flip a byte in the ciphertext/tag -> must fail authentication.
	tampered := append([]byte(nil), enc1...)
	tampered[len(tampered)-1] ^= 0xFF
	if _, err := store.Decrypt(tampered); err == nil {
		t.Fatal("expected tampered ciphertext to fail GCM authentication")
	}

	// Flip a byte in the AAD salt header -> must fail authentication.
	tamperedHeader := append([]byte(nil), enc1...)
	tamperedHeader[len(envelopeMagic)+2] ^= 0x01
	if _, err := store.Decrypt(tamperedHeader); err == nil {
		t.Fatal("expected tampered header/salt to fail GCM authentication")
	}

	// Wrong key -> must fail decryption.
	wrongKeyStore, err := NewStore(dir, "different-encryption-key-material")
	if err != nil {
		t.Fatalf("NewStore(wrong key) failed: %v", err)
	}
	if _, err := wrongKeyStore.Decrypt(enc1); err == nil {
		t.Fatal("expected wrong encryption key to fail decryption")
	}
}

func TestStoreAtomicReloadAndAutoKeyPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "oauthpool-store")

	// Empty encryptionKey triggers machine-local 0600 .key auto-generation.
	store1, err := NewStore(dir, "")
	if err != nil {
		t.Fatalf("NewStore auto-key failed: %v", err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat store dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != storeDirPerm {
		t.Fatalf("expected dir mode %o, got %o", storeDirPerm, got)
	}

	keyPath := filepath.Join(dir, keyFileName)
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat .key: %v", err)
	}
	if got := keyInfo.Mode().Perm(); got != storeFilePerm {
		t.Fatalf("expected .key mode %o, got %o", storeFilePerm, got)
	}

	now := time.Now().UTC().Truncate(time.Second)
	// #nosec G101 -- synthetic test secrets verifying encrypted persistence
	acct := &Account{
		ID:              "claude-acct-1",
		Provider:        ProviderClaude,
		Email:           "alice@example.com",
		Label:           "personal",
		AccessToken:     "claude_access_val_123",
		RefreshToken:    "claude_refresh_val_456",
		IDToken:         "claude_id_val_789",
		ExpiresAt:       now.Add(time.Hour),
		Scopes:          []string{"user:inference"},
		Priority:        1,
		Weight:          2,
		Enabled:         true,
		Status:          StatusActive,
		LastRefreshedAt: now,
		CreatedAt:       now,
		UpdatedAt:       now,
		Metadata:        map[string]string{"plan": "max"},
	}

	if err := store1.Upsert(acct); err != nil {
		t.Fatalf("Upsert failed: %v", err)
	}

	encPath := filepath.Join(dir, accountsFileName)
	encInfo, err := os.Stat(encPath)
	if err != nil {
		t.Fatalf("stat accounts.enc: %v", err)
	}
	if got := encInfo.Mode().Perm(); got != storeFilePerm {
		t.Fatalf("expected accounts.enc mode %o, got %o", storeFilePerm, got)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root: %v", err)
	}
	defer func() { _ = root.Close() }()
	rawDisk, err := root.ReadFile(accountsFileName)
	if err != nil {
		t.Fatalf("read accounts.enc: %v", err)
	}
	if bytes.Contains(rawDisk, []byte("claude_access_val_123")) || bytes.Contains(rawDisk, []byte("claude_refresh_val_456")) {
		t.Fatal("accounts.enc on disk leaked plaintext token")
	}

	// Open a fresh Store instance using the auto-generated .key and reload.
	store2, err := NewStore(dir, "")
	if err != nil {
		t.Fatalf("NewStore reload failed: %v", err)
	}
	loaded, err := store2.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll failed: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("expected 1 loaded account, got %d", len(loaded))
	}
	got := loaded[0]
	if got.ID != acct.ID || got.AccessToken != acct.AccessToken || got.RefreshToken != acct.RefreshToken || got.Metadata["plan"] != "max" {
		t.Fatalf("reloaded account mismatch: got %+v want %+v", got, acct)
	}

	if err := store2.Delete(acct.ID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if err := store2.Delete(acct.ID); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound on second delete, got %v", err)
	}
	loadedAfterDelete, err := store2.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll after delete failed: %v", err)
	}
	if len(loadedAfterDelete) != 0 {
		t.Fatalf("expected 0 accounts after delete, got %d", len(loadedAfterDelete))
	}
}

func TestStoreCrashSafeRefreshJournalRecovery(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, "journal-test-key")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	// #nosec G101 -- synthetic test tokens for journal recovery test
	acctA := &Account{
		ID:           "codex-interrupted",
		Provider:     ProviderCodex,
		Email:        "a@example.com",
		AccessToken:  "old-access-a",
		RefreshToken: "single-use-refresh-a-v1",
		ExpiresAt:    now.Add(time.Hour),
		Enabled:      true,
		Status:       StatusActive,
	}
	// #nosec G101 -- synthetic test tokens for journal recovery test
	acctB := &Account{
		ID:           "claude-committed",
		Provider:     ProviderClaude,
		Email:        "b@example.com",
		AccessToken:  "old-access-b",
		RefreshToken: "single-use-refresh-b-v1",
		ExpiresAt:    now.Add(time.Hour),
		Enabled:      true,
		Status:       StatusActive,
	}
	if err := store.SaveAll([]*Account{acctA, acctB}); err != nil {
		t.Fatalf("SaveAll failed: %v", err)
	}

	// Simulate crash Scenario A: BeginRefresh written, process dies before commit.
	if err := store.BeginRefresh(acctA.ID, acctA.Provider, acctA.RefreshToken); err != nil {
		t.Fatalf("BeginRefresh(A) failed: %v", err)
	}

	// Verify journal.json NEVER contains raw refresh token material.
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root: %v", err)
	}
	defer func() { _ = root.Close() }()
	journalRaw, err := root.ReadFile(journalFileName)
	if err != nil {
		t.Fatalf("read journal.json: %v", err)
	}
	if bytes.Contains(journalRaw, []byte("single-use-refresh-a-v1")) {
		t.Fatal("journal.json must never store raw refresh tokens")
	}

	// Simulate crash Scenario B: BeginRefresh written, accounts.enc updated with rotated token,
	// process dies right before clearing journal.json.
	if err := store.BeginRefresh(acctB.ID, acctB.Provider, acctB.RefreshToken); err != nil {
		t.Fatalf("BeginRefresh(B) failed: %v", err)
	}
	rotatedB := acctB.Clone()
	rotatedB.AccessToken = "new-access-b-v2"
	rotatedB.RefreshToken = "single-use-refresh-b-v2"
	if err := store.Upsert(rotatedB); err != nil {
		t.Fatalf("Upsert rotated B failed: %v", err)
	}

	// Simulate crash Scenario C: orphaned journal entry for a non-existent account.
	if err := store.BeginRefresh("ghost-acct", ProviderGemini, "ghost-refresh"); err != nil {
		t.Fatalf("BeginRefresh(ghost) failed: %v", err)
	}

	// Re-open store and run startup recovery.
	recoveredStore, err := NewStore(dir, "journal-test-key")
	if err != nil {
		t.Fatalf("NewStore reopen failed: %v", err)
	}
	events, err := recoveredStore.RecoverJournal()
	if err != nil {
		t.Fatalf("RecoverJournal failed: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 recovery events, got %d: %+v", len(events), events)
	}

	actionByID := make(map[string]JournalRecoveryAction, len(events))
	for _, ev := range events {
		actionByID[ev.AccountID] = ev.Action
	}
	if actionByID[acctA.ID] != RecoveryInterruptedPreserved {
		t.Fatalf("expected %s for acctA, got %s", RecoveryInterruptedPreserved, actionByID[acctA.ID])
	}
	if actionByID[acctB.ID] != RecoveryAlreadyCommitted {
		t.Fatalf("expected %s for acctB, got %s", RecoveryAlreadyCommitted, actionByID[acctB.ID])
	}
	if actionByID["ghost-acct"] != RecoveryOrphanedCleared {
		t.Fatalf("expected %s for ghost-acct, got %s", RecoveryOrphanedCleared, actionByID["ghost-acct"])
	}

	// Journal file must be cleanly removed after recovery.
	if _, err := os.Stat(filepath.Join(dir, journalFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected journal.json removed after recovery, stat err=%v", err)
	}

	// Verify tokens after recovery: A kept last known good token + annotated LastError; B kept rotated v2 cleanly.
	loaded, err := recoveredStore.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll after recovery failed: %v", err)
	}
	byID := make(map[string]*Account, len(loaded))
	for _, a := range loaded {
		byID[a.ID] = a
	}
	if byID[acctA.ID].RefreshToken != "single-use-refresh-a-v1" || byID[acctA.ID].AccessToken != "old-access-a" {
		t.Fatalf("expected acctA last known good token preserved, got %+v", byID[acctA.ID])
	}
	if byID[acctA.ID].LastError == "" {
		t.Fatal("expected acctA LastError to note interrupted refresh")
	}
	if byID[acctB.ID].RefreshToken != "single-use-refresh-b-v2" || byID[acctB.ID].AccessToken != "new-access-b-v2" {
		t.Fatalf("expected acctB rotated v2 token intact, got %+v", byID[acctB.ID])
	}
	if byID[acctB.ID].LastError != "" {
		t.Fatalf("expected acctB LastError empty after already-committed recovery, got %q", byID[acctB.ID].LastError)
	}

	// Verify normal BeginRefresh -> CommitRefresh flow clears journal cleanly.
	if err := recoveredStore.BeginRefresh(acctA.ID, acctA.Provider, acctA.RefreshToken); err != nil {
		t.Fatalf("BeginRefresh normal failed: %v", err)
	}
	committedA := byID[acctA.ID].Clone()
	committedA.AccessToken = "fresh-access-a-v2"
	committedA.RefreshToken = "single-use-refresh-a-v2"
	committedA.LastError = ""
	if err := recoveredStore.CommitRefresh(committedA); err != nil {
		t.Fatalf("CommitRefresh failed: %v", err)
	}
	journalAfterCommit, err := recoveredStore.ReadJournal()
	if err != nil {
		t.Fatalf("ReadJournal failed: %v", err)
	}
	if len(journalAfterCommit.Entries) != 0 {
		t.Fatalf("expected empty journal after CommitRefresh, got %+v", journalAfterCommit.Entries)
	}
}
