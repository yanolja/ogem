package oauthpool

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	accountsFileName = "accounts.enc"
	journalFileName  = "journal.json"
	keyFileName      = ".key"

	storeDirPerm  os.FileMode = 0o700
	storeFilePerm os.FileMode = 0o600

	envelopeMagic    = "OGEMOA01"
	envelopeSaltSize = 16
	envelopeKeySize  = 32
	hkdfInfoAccounts = "ogem-oauthpool-accounts-aes256gcm-v1"

	storePayloadVersion = 1
	journalVersion      = 1
)

// JournalRecoveryAction classifies how an interrupted refresh journal entry
// was resolved during startup recovery.
type JournalRecoveryAction string

const (
	// RecoveryAlreadyCommitted means accounts.enc already holds a rotated token
	// committed right before a crash prevented clearing journal.json.
	RecoveryAlreadyCommitted JournalRecoveryAction = "already_committed"
	// RecoveryInterruptedPreserved means the refresh never committed; the last
	// known good token in accounts.enc was preserved intact.
	RecoveryInterruptedPreserved JournalRecoveryAction = "interrupted_preserved"
	// RecoveryOrphanedCleared means the account no longer exists in accounts.enc.
	RecoveryOrphanedCleared JournalRecoveryAction = "orphaned_cleared"
)

// JournalRecoveryEvent describes a single entry processed during startup recovery.
type JournalRecoveryEvent struct {
	AccountID   string                `json:"account_id"`
	Provider    ProviderType          `json:"provider"`
	StartedAt   time.Time             `json:"started_at"`
	Action      JournalRecoveryAction `json:"action"`
	Detail      string                `json:"detail"`
	RecoveredAt time.Time             `json:"recovered_at"`
}

// RefreshJournalEntry tracks an in-flight refresh of a potentially single-use
// rotating refresh token. It stores only a truncated SHA-256 fingerprint and
// never writes raw secrets to journal.json.
type RefreshJournalEntry struct {
	AccountID        string       `json:"account_id"`
	Provider         ProviderType `json:"provider"`
	Status           string       `json:"status"`
	StartedAt        time.Time    `json:"started_at"`
	TokenFingerprint string       `json:"token_fingerprint,omitempty"`
}

// RefreshJournal is the on-disk schema of journal.json.
type RefreshJournal struct {
	Version int                            `json:"version"`
	Entries map[string]RefreshJournalEntry `json:"entries"`
}

// storedAccount is the internal JSON DTO encrypted inside accounts.enc.
// Unlike Account (which uses json:"-" on secrets for defense-in-depth), this
// unexported struct serializes tokens exclusively inside AES-256-GCM ciphertext.
type storedAccount struct {
	ID               string            `json:"id"`
	Provider         ProviderType      `json:"provider"`
	Email            string            `json:"email,omitempty"`
	Label            string            `json:"label,omitempty"`
	AccessToken      string            `json:"access_token,omitempty"`
	RefreshToken     string            `json:"refresh_token,omitempty"`
	IDToken          string            `json:"id_token,omitempty"`
	CopilotToken     string            `json:"copilot_token,omitempty"`
	CopilotExpiresAt time.Time         `json:"copilot_expires_at,omitzero"`
	ExpiresAt        time.Time         `json:"expires_at,omitzero"`
	Scopes           []string          `json:"scopes,omitempty"`
	ProxyURL         string            `json:"proxy_url,omitempty"`
	Priority         int               `json:"priority"`
	Weight           int               `json:"weight"`
	Enabled          bool              `json:"enabled"`
	Status           AccountStatus     `json:"status"`
	LastError        string            `json:"last_error,omitempty"`
	LastRefreshedAt  time.Time         `json:"last_refreshed_at,omitzero"`
	CreatedAt        time.Time         `json:"created_at,omitzero"`
	UpdatedAt        time.Time         `json:"updated_at,omitzero"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

type encryptedStorePayload struct {
	Version   int             `json:"version"`
	UpdatedAt time.Time       `json:"updated_at"`
	Accounts  []storedAccount `json:"accounts"`
}

func toStoredAccount(a *Account) storedAccount {
	return storedAccount{
		ID:               a.ID,
		Provider:         a.Provider,
		Email:            a.Email,
		Label:            a.Label,
		AccessToken:      a.AccessToken,
		RefreshToken:     a.RefreshToken,
		IDToken:          a.IDToken,
		CopilotToken:     a.CopilotToken,
		CopilotExpiresAt: a.CopilotExpiresAt,
		ExpiresAt:        a.ExpiresAt,
		Scopes:           slices.Clone(a.Scopes),
		ProxyURL:         a.ProxyURL,
		Priority:         a.Priority,
		Weight:           a.Weight,
		Enabled:          a.Enabled,
		Status:           a.Status,
		LastError:        a.LastError,
		LastRefreshedAt:  a.LastRefreshedAt,
		CreatedAt:        a.CreatedAt,
		UpdatedAt:        a.UpdatedAt,
		Metadata:         maps.Clone(a.Metadata),
	}
}

func fromStoredAccount(s storedAccount) *Account {
	return &Account{
		ID:               s.ID,
		Provider:         s.Provider,
		Email:            s.Email,
		Label:            s.Label,
		AccessToken:      s.AccessToken,
		RefreshToken:     s.RefreshToken,
		IDToken:          s.IDToken,
		CopilotToken:     s.CopilotToken,
		CopilotExpiresAt: s.CopilotExpiresAt,
		ExpiresAt:        s.ExpiresAt,
		Scopes:           slices.Clone(s.Scopes),
		ProxyURL:         s.ProxyURL,
		Priority:         s.Priority,
		Weight:           s.Weight,
		Enabled:          s.Enabled,
		Status:           s.Status,
		LastError:        s.LastError,
		LastRefreshedAt:  s.LastRefreshedAt,
		CreatedAt:        s.CreatedAt,
		UpdatedAt:        s.UpdatedAt,
		Metadata:         maps.Clone(s.Metadata),
	}
}

// Store persists OAuth pool accounts in an AES-256-GCM encrypted file
// (<StoreDir>/accounts.enc) with atomic rename semantics and maintains a
// crash-safe refresh journal (<StoreDir>/journal.json).
type Store struct {
	mu        sync.Mutex
	dir       string
	masterKey []byte
}

// NewStore opens or initializes an encrypted token store rooted at storeDir.
// If encryptionKey is empty, Store loads or atomically creates a machine-local
// 0600 random key file at <storeDir>/.key.
func NewStore(storeDir string, encryptionKey string) (*Store, error) {
	dir := strings.TrimSpace(storeDir)
	if dir == "" {
		return nil, fmt.Errorf("oauthpool: store directory is required")
	}
	cleanDir := filepath.Clean(dir)
	if err := ensureSecureDir(cleanDir); err != nil {
		return nil, err
	}

	masterKey, err := resolveOrCreateMasterKey(cleanDir, encryptionKey)
	if err != nil {
		return nil, err
	}

	return &Store{
		dir:       cleanDir,
		masterKey: masterKey,
	}, nil
}

// Dir returns the cleaned directory path backing this store.
func (s *Store) Dir() string {
	return s.dir
}

// Encrypt encrypts plaintext with AES-256-GCM using a fresh random 16-byte HKDF
// salt and 12-byte GCM nonce, binding the versioned header as AAD.
func (s *Store) Encrypt(plaintext []byte) ([]byte, error) {
	if len(s.masterKey) == 0 {
		return nil, fmt.Errorf("oauthpool: encryption key is empty")
	}

	salt := make([]byte, envelopeSaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("oauthpool: generate encryption salt: %w", err)
	}

	derivedKey, err := hkdf.Key(sha256.New, s.masterKey, salt, hkdfInfoAccounts, envelopeKeySize)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: derive encryption key: %w", err)
	}

	block, err := aes.NewCipher(derivedKey)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: init AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: init AES-GCM: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("oauthpool: generate GCM nonce: %w", err)
	}

	header := make([]byte, 0, len(envelopeMagic)+len(salt))
	header = append(header, envelopeMagic...)
	header = append(header, salt...)

	ciphertext := gcm.Seal(nil, nonce, plaintext, header)

	out := make([]byte, 0, len(header)+len(nonce)+len(ciphertext))
	out = append(out, header...)
	out = append(out, nonce...)
	out = append(out, ciphertext...)
	return out, nil
}

// Decrypt authenticates and decrypts an envelope produced by Encrypt.
func (s *Store) Decrypt(data []byte) ([]byte, error) {
	if len(s.masterKey) == 0 {
		return nil, fmt.Errorf("oauthpool: encryption key is empty")
	}

	headerLen := len(envelopeMagic) + envelopeSaltSize
	if len(data) < headerLen {
		return nil, fmt.Errorf("oauthpool: encrypted store file truncated")
	}
	if !bytes.Equal(data[:len(envelopeMagic)], []byte(envelopeMagic)) {
		return nil, fmt.Errorf("oauthpool: unrecognized encrypted store header")
	}

	header := data[:headerLen]
	salt := data[len(envelopeMagic):headerLen]

	derivedKey, err := hkdf.Key(sha256.New, s.masterKey, salt, hkdfInfoAccounts, envelopeKeySize)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: derive decryption key: %w", err)
	}

	block, err := aes.NewCipher(derivedKey)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: init AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: init AES-GCM: %w", err)
	}

	nonceSize := gcm.NonceSize()
	if len(data) < headerLen+nonceSize+gcm.Overhead() {
		return nil, fmt.Errorf("oauthpool: encrypted store payload too short")
	}
	nonce := data[headerLen : headerLen+nonceSize]
	ciphertext := data[headerLen+nonceSize:]

	plaintext, err := gcm.Open(nil, nonce, ciphertext, header)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: decrypt store (wrong key or tampered file): %w", err)
	}
	return plaintext, nil
}

// LoadAll reads and decrypts all accounts from accounts.enc.
// If accounts.enc does not exist yet, it returns an empty slice and nil error.
func (s *Store) LoadAll() ([]*Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadAllLocked()
}

func (s *Store) loadAllLocked() ([]*Account, error) {
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: open store directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	encrypted, err := root.ReadFile(accountsFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []*Account{}, nil
		}
		return nil, fmt.Errorf("oauthpool: read %s: %w", accountsFileName, err)
	}
	if len(encrypted) == 0 {
		return []*Account{}, nil
	}

	plaintext, err := s.Decrypt(encrypted)
	if err != nil {
		return nil, err
	}

	var payload encryptedStorePayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return nil, fmt.Errorf("oauthpool: decode decrypted store JSON: %w", err)
	}

	accounts := make([]*Account, 0, len(payload.Accounts))
	for _, sa := range payload.Accounts {
		accounts = append(accounts, fromStoredAccount(sa))
	}
	return accounts, nil
}

// SaveAll encrypts and atomically writes all accounts to accounts.enc with 0600 permissions.
func (s *Store) SaveAll(accounts []*Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveAllLocked(accounts)
}

func (s *Store) saveAllLocked(accounts []*Account) error {
	stored := make([]storedAccount, 0, len(accounts))
	for _, a := range accounts {
		if a == nil {
			continue
		}
		stored = append(stored, toStoredAccount(a))
	}
	sort.Slice(stored, func(i, j int) bool {
		if stored[i].Provider != stored[j].Provider {
			return stored[i].Provider < stored[j].Provider
		}
		if stored[i].Priority != stored[j].Priority {
			return stored[i].Priority < stored[j].Priority
		}
		return stored[i].ID < stored[j].ID
	})

	payload := encryptedStorePayload{
		Version:   storePayloadVersion,
		UpdatedAt: time.Now().UTC(),
		Accounts:  stored,
	}
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("oauthpool: encode store payload: %w", err)
	}
	encrypted, err := s.Encrypt(plaintext)
	if err != nil {
		return err
	}
	return atomicWriteInDir(s.dir, accountsFileName, encrypted, storeFilePerm)
}

// Upsert atomically inserts or replaces a single account in accounts.enc.
func (s *Store) Upsert(account *Account) error {
	if account == nil || strings.TrimSpace(account.ID) == "" {
		return fmt.Errorf("oauthpool: account with non-empty ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upsertLocked(account)
}

func (s *Store) upsertLocked(account *Account) error {
	accounts, err := s.loadAllLocked()
	if err != nil {
		return err
	}
	replaced := false
	for i, existing := range accounts {
		if existing.ID == account.ID {
			accounts[i] = account.Clone()
			replaced = true
			break
		}
	}
	if !replaced {
		accounts = append(accounts, account.Clone())
	}
	return s.saveAllLocked(accounts)
}

// Delete removes accountID from accounts.enc atomically.
func (s *Store) Delete(accountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	accounts, err := s.loadAllLocked()
	if err != nil {
		return err
	}
	filtered := make([]*Account, 0, len(accounts))
	found := false
	for _, a := range accounts {
		if a.ID == accountID {
			found = true
			continue
		}
		filtered = append(filtered, a)
	}
	if !found {
		return ErrAccountNotFound
	}
	return s.saveAllLocked(filtered)
}

// BeginRefresh records a pending refresh intent in journal.json before calling
// an upstream OAuth token endpoint with a potentially single-use refresh token.
func (s *Store) BeginRefresh(accountID string, provider ProviderType, currentRefreshToken string) error {
	if strings.TrimSpace(accountID) == "" {
		return fmt.Errorf("oauthpool: accountID is required for refresh journal")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	journal, err := s.loadJournalLocked()
	if err != nil {
		return err
	}
	journal.Entries[accountID] = RefreshJournalEntry{
		AccountID:        accountID,
		Provider:         provider,
		Status:           "pending",
		StartedAt:        time.Now().UTC(),
		TokenFingerprint: tokenFingerprint(currentRefreshToken),
	}
	return s.saveJournalLocked(journal)
}

// CommitRefresh atomically writes the refreshed account to accounts.enc and
// then clears its pending record from journal.json.
func (s *Store) CommitRefresh(account *Account) error {
	if account == nil || strings.TrimSpace(account.ID) == "" {
		return fmt.Errorf("oauthpool: account with non-empty ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.upsertLocked(account); err != nil {
		return err
	}
	return s.clearJournalEntryLocked(account.ID)
}

// AbortRefresh clears a pending refresh journal entry after a known failed
// refresh attempt without modifying the last known good token in accounts.enc.
func (s *Store) AbortRefresh(accountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clearJournalEntryLocked(accountID)
}

// ReadJournal returns a copy of the current refresh journal (for diagnostics/testing).
func (s *Store) ReadJournal() (*RefreshJournal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadJournalLocked()
}

// RecoverJournal inspects journal.json on startup for refreshes interrupted by
// a process crash. It distinguishes already-committed token rotations from
// interrupted pre-commit refreshes, always preserving the last known good token
// in accounts.enc, and clears recovered journal entries.
func (s *Store) RecoverJournal() ([]JournalRecoveryEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	journal, err := s.loadJournalLocked()
	if err != nil {
		return nil, err
	}
	if len(journal.Entries) == 0 {
		return nil, nil
	}

	accounts, err := s.loadAllLocked()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*Account, len(accounts))
	for _, a := range accounts {
		byID[a.ID] = a
	}

	now := time.Now().UTC()
	var (
		events   []JournalRecoveryEvent
		modified bool
	)

	ids := make([]string, 0, len(journal.Entries))
	for id := range journal.Entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		entry := journal.Entries[id]
		acct, exists := byID[id]
		if !exists {
			events = append(events, JournalRecoveryEvent{
				AccountID:   entry.AccountID,
				Provider:    entry.Provider,
				StartedAt:   entry.StartedAt,
				Action:      RecoveryOrphanedCleared,
				Detail:      "account no longer present in encrypted store; cleared stale journal entry",
				RecoveredAt: now,
			})
			continue
		}

		currentFP := tokenFingerprint(acct.RefreshToken)
		if entry.TokenFingerprint != "" && currentFP != "" && currentFP != entry.TokenFingerprint {
			events = append(events, JournalRecoveryEvent{
				AccountID:   entry.AccountID,
				Provider:    entry.Provider,
				StartedAt:   entry.StartedAt,
				Action:      RecoveryAlreadyCommitted,
				Detail:      "rotated refresh token already committed in accounts.enc; cleared pending journal entry",
				RecoveredAt: now,
			})
			continue
		}

		acct.LastError = "previous token refresh interrupted before completion; preserved last known good token"
		acct.UpdatedAt = now
		modified = true
		events = append(events, JournalRecoveryEvent{
			AccountID:   entry.AccountID,
			Provider:    entry.Provider,
			StartedAt:   entry.StartedAt,
			Action:      RecoveryInterruptedPreserved,
			Detail:      "refresh interrupted prior to commit; last known good token preserved intact",
			RecoveredAt: now,
		})
	}

	if modified {
		if err := s.saveAllLocked(accounts); err != nil {
			return nil, fmt.Errorf("oauthpool: persist journal recovery state: %w", err)
		}
	}

	journal.Entries = make(map[string]RefreshJournalEntry)
	if err := s.saveJournalLocked(journal); err != nil {
		return nil, fmt.Errorf("oauthpool: clear recovered journal: %w", err)
	}

	return events, nil
}

func (s *Store) loadJournalLocked() (*RefreshJournal, error) {
	journal := &RefreshJournal{
		Version: journalVersion,
		Entries: make(map[string]RefreshJournalEntry),
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: open store directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	raw, err := root.ReadFile(journalFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return journal, nil
		}
		return nil, fmt.Errorf("oauthpool: read %s: %w", journalFileName, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return journal, nil
	}
	if err := json.Unmarshal(raw, journal); err != nil {
		return nil, fmt.Errorf("oauthpool: decode %s: %w", journalFileName, err)
	}
	if journal.Entries == nil {
		journal.Entries = make(map[string]RefreshJournalEntry)
	}
	return journal, nil
}

func (s *Store) saveJournalLocked(journal *RefreshJournal) error {
	if journal == nil || len(journal.Entries) == 0 {
		root, err := os.OpenRoot(s.dir)
		if err != nil {
			return fmt.Errorf("oauthpool: open store directory: %w", err)
		}
		defer func() { _ = root.Close() }()
		if err := root.Remove(journalFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("oauthpool: remove empty %s: %w", journalFileName, err)
		}
		return nil
	}
	journal.Version = journalVersion
	raw, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return fmt.Errorf("oauthpool: encode %s: %w", journalFileName, err)
	}
	return atomicWriteInDir(s.dir, journalFileName, raw, storeFilePerm)
}

func (s *Store) clearJournalEntryLocked(accountID string) error {
	journal, err := s.loadJournalLocked()
	if err != nil {
		return err
	}
	if _, exists := journal.Entries[accountID]; !exists {
		return nil
	}
	delete(journal.Entries, accountID)
	return s.saveJournalLocked(journal)
}

func tokenFingerprint(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

func ensureSecureDir(dir string) error {
	if err := os.MkdirAll(dir, storeDirPerm); err != nil {
		return fmt.Errorf("oauthpool: create store directory: %w", err)
	}
	// #nosec G302 -- directories require owner execute bit (0700) to traverse
	if err := os.Chmod(dir, storeDirPerm); err != nil {
		return fmt.Errorf("oauthpool: chmod store directory: %w", err)
	}
	return nil
}

func resolveOrCreateMasterKey(dir string, configuredKey string) ([]byte, error) {
	if configuredKey != "" {
		return []byte(configuredKey), nil
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: open store directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	if existing, err := root.ReadFile(keyFileName); err == nil {
		trimmed := strings.TrimSpace(string(existing))
		if trimmed == "" {
			return nil, fmt.Errorf("oauthpool: existing %s file is empty", keyFileName)
		}
		_ = root.Chmod(keyFileName, storeFilePerm)
		return []byte(trimmed), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("oauthpool: read %s: %w", keyFileName, err)
	}

	randomBytes := make([]byte, envelopeKeySize)
	if _, err := io.ReadFull(rand.Reader, randomBytes); err != nil {
		return nil, fmt.Errorf("oauthpool: generate machine key: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(randomBytes)

	// Use O_CREATE|O_EXCL so two concurrent startups never overwrite each other's key.
	f, err := root.OpenFile(keyFileName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, storeFilePerm)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			existing, readErr := root.ReadFile(keyFileName)
			if readErr != nil {
				return nil, fmt.Errorf("oauthpool: read concurrently created %s: %w", keyFileName, readErr)
			}
			trimmed := strings.TrimSpace(string(existing))
			if trimmed == "" {
				return nil, fmt.Errorf("oauthpool: concurrently created %s is empty", keyFileName)
			}
			return []byte(trimmed), nil
		}
		return nil, fmt.Errorf("oauthpool: create %s: %w", keyFileName, err)
	}

	if err := f.Chmod(storeFilePerm); err != nil {
		_ = f.Close()
		_ = root.Remove(keyFileName)
		return nil, fmt.Errorf("oauthpool: chmod %s: %w", keyFileName, err)
	}
	if _, err := f.Write([]byte(encoded + "\n")); err != nil {
		_ = f.Close()
		_ = root.Remove(keyFileName)
		return nil, fmt.Errorf("oauthpool: write %s: %w", keyFileName, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = root.Remove(keyFileName)
		return nil, fmt.Errorf("oauthpool: sync %s: %w", keyFileName, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("oauthpool: close %s: %w", keyFileName, err)
	}
	syncRootDir(root)
	return []byte(encoded), nil
}

func atomicWriteInDir(dir string, filename string, data []byte, perm os.FileMode) error {
	if err := ensureSecureDir(dir); err != nil {
		return err
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("oauthpool: open store directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	suffixBytes := make([]byte, 8)
	if _, err := io.ReadFull(rand.Reader, suffixBytes); err != nil {
		return fmt.Errorf("oauthpool: generate temp filename: %w", err)
	}
	tmpName := fmt.Sprintf(".%s.tmp.%s", filename, hex.EncodeToString(suffixBytes))

	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("oauthpool: create temp file: %w", err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpName)
		}
	}()

	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return fmt.Errorf("oauthpool: chmod temp file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("oauthpool: write temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("oauthpool: sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("oauthpool: close temp file: %w", err)
	}
	if err := root.Rename(tmpName, filename); err != nil {
		return fmt.Errorf("oauthpool: atomic rename %s: %w", filename, err)
	}
	cleanup = false
	syncRootDir(root)
	return nil
}

func syncRootDir(root *os.Root) {
	if d, err := root.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
