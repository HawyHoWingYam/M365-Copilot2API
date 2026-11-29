package auth

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpsertAndList(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(TokenSet{
		AccessToken:  "a",
		RefreshToken: "r",
		Email:        "a@example.com",
		DisplayName:  "A",
		HomeOID:      "oid-1",
		ExpiresAt:    time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if acc.Email != "a@example.com" {
		t.Fatalf("unexpected email: %s", acc.Email)
	}
	list := store.List()
	if len(list) != 1 {
		t.Fatalf("expected 1 account, got %d", len(list))
	}
}

func TestWorkIQAccessTokenEncryptedAtRest(t *testing.T) {
	t.Setenv("M365_MASTER_KEY", "cache-test-encryption-key")
	path := filepath.Join(t.TempDir(), "tokens.json")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	token := TokenSet{AccessToken: "a", RefreshToken: "r", Email: "a@example.com", HomeOID: "oid-1", TenantID: "tenant-1", ExpiresAt: time.Now().Add(time.Hour)}
	acc, err := store.Upsert(token)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetWorkIQToken(acc.ID, "workiq-secret-access", "workiq-secret-refresh", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("workiq-secret-access")) || bytes.Contains(raw, []byte("workiq-secret-refresh")) {
		t.Fatal("Work IQ tokens were persisted in plaintext")
	}
	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reopened.Get(acc.ID)
	if !ok || got.WorkIQAccessToken != "workiq-secret-access" || got.WorkIQRefreshToken != "workiq-secret-refresh" {
		t.Fatalf("Work IQ tokens not restored: found=%t", ok)
	}
	if got.RefreshToken != "r" {
		t.Fatal("Work IQ credential overwrote the ChatHub refresh token")
	}
	if _, err := reopened.Upsert(token); err != nil {
		t.Fatal(err)
	}
	if got, _ := reopened.Get(acc.ID); got.WorkIQAccessToken != "workiq-secret-access" || got.WorkIQRefreshToken != "workiq-secret-refresh" {
		t.Fatal("ChatHub re-login discarded the linked Work IQ credential")
	}
}

func TestWorkIQCredentialsRequireConfiguredEncryptionKey(t *testing.T) {
	t.Setenv("M365_MASTER_KEY", "")
	t.Setenv("M365_TOKEN_ENCRYPTION_KEY", "")
	store, err := OpenStore(filepath.Join(t.TempDir(), "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(TokenSet{AccessToken: "a", ExpiresAt: time.Now().Add(time.Hour), HomeOID: "oid-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetWorkIQToken(acc.ID, "workiq-access", "workiq-refresh", time.Now().Add(time.Hour)); err == nil {
		t.Fatal("Work IQ credentials were accepted without an encryption key")
	}
}

func TestSetWorkIQTokenSaveFailureRollsBack(t *testing.T) {
	t.Setenv("M365_MASTER_KEY", "cache-test-encryption-key")
	dir := t.TempDir()
	path := filepath.Join(dir, "tokens.json")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(TokenSet{AccessToken: "a", HomeOID: "oid-1", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetWorkIQToken(acc.ID, "old-access", "old-refresh", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dir, "blocked")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "sentinel"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.path = blocked
	if err := store.SetWorkIQToken(acc.ID, "new-access", "new-refresh", time.Now().Add(2*time.Hour)); err == nil {
		t.Fatal("expected persistence failure")
	}
	got, _ := store.Get(acc.ID)
	if got.WorkIQAccessToken != "old-access" || got.WorkIQRefreshToken != "old-refresh" {
		t.Fatalf("failed token rotation changed in-memory credentials: %+v", got)
	}
}

func TestUpsertOnlyPreservesWorkIQCredentialsForSameIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		oid  string
		tid  string
		want bool
	}{
		{name: "same identity", oid: "oid-1", tid: "tenant-1", want: true},
		{name: "changed object id", oid: "oid-2", tid: "tenant-1"},
		{name: "changed tenant id", oid: "oid-1", tid: "tenant-2"},
		{name: "missing tenant id", oid: "oid-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("M365_MASTER_KEY", "cache-test-encryption-key")
			store, err := OpenStore(filepath.Join(t.TempDir(), "tokens.json"))
			if err != nil {
				t.Fatal(err)
			}
			old := TokenSet{AccessToken: "old-chat", RefreshToken: "old-refresh", Email: "a@example.com", HomeOID: "oid-1", TenantID: "tenant-1", ExpiresAt: time.Now().Add(time.Hour)}
			acc, err := store.Upsert(old)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetWorkIQToken(acc.ID, "workiq-access", "workiq-refresh", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			updated := TokenSet{AccessToken: "new-chat", Email: old.Email, HomeOID: tc.oid, TenantID: tc.tid, ExpiresAt: time.Now().Add(time.Hour)}
			updatedAccount, err := store.Upsert(updated)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := store.Get(updatedAccount.ID)
			if (got.WorkIQAccessToken != "") != tc.want {
				t.Fatalf("Work IQ credential preserved=%t, want %t", got.WorkIQAccessToken != "", tc.want)
			}
		})
	}
}

func TestScheduleEnabledPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	token := TokenSet{AccessToken: "a", RefreshToken: "r", Email: "a@example.com", HomeOID: "oid-1", ExpiresAt: time.Now().Add(time.Hour)}
	if _, err := store.Upsert(token); err != nil {
		t.Fatal(err)
	}
	if !store.ScheduleEnabled("oid-1") {
		t.Fatal("new account scheduling disabled")
	}
	if err := store.SetScheduleEnabled("oid-1", false); err != nil {
		t.Fatal(err)
	}
	if store.ScheduleEnabled("oid-1") {
		t.Fatal("account scheduling still enabled")
	}
	if _, err := store.Upsert(token); err != nil {
		t.Fatal(err)
	}
	if store.ScheduleEnabled("oid-1") {
		t.Fatal("upsert reset scheduling state")
	}
	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.ScheduleEnabled("oid-1") {
		t.Fatal("scheduling state was not persisted")
	}
}

func TestEnsureAutoMasterKeyGeneratesPersistsAndSupportsWorkIQ(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dir)
	t.Setenv("M365_MASTER_KEY", "")
	t.Setenv("M365_TOKEN_ENCRYPTION_KEY", "")
	t.Setenv("M365_MASTER_KEY_FILE", "")
	t.Setenv("M365_AUTO_MASTER_KEY", "1")

	if err := EnsureAutoMasterKey(); err != nil {
		t.Fatalf("EnsureAutoMasterKey first run: %v", err)
	}
	if !EncryptionKeyConfigured() {
		t.Fatal("expected EncryptionKeyConfigured() == true after EnsureAutoMasterKey")
	}
	firstKey := os.Getenv("M365_MASTER_KEY")
	if len(firstKey) != 64 {
		t.Fatalf("expected 64-char hex master key, got len=%d", len(firstKey))
	}

	keyPath := filepath.Join(dir, ".master-key")
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read .master-key: %v", err)
	}
	if strings.TrimSpace(string(raw)) != firstKey {
		t.Fatal("persisted .master-key does not match in-process M365_MASTER_KEY")
	}

	storePath := filepath.Join(dir, "accounts.json")
	store, err := OpenStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(TokenSet{AccessToken: "a", RefreshToken: "r", Email: "u@example.com", HomeOID: "oid-1", TenantID: "tid-1", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetWorkIQToken(acc.ID, "wiq-access", "wiq-refresh", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("SetWorkIQToken failed with auto master key: %v", err)
	}

	// Simulate container restart: clear in-process env and reload from .master-key.
	t.Setenv("M365_MASTER_KEY", "")
	if err := EnsureAutoMasterKey(); err != nil {
		t.Fatalf("EnsureAutoMasterKey restart: %v", err)
	}
	if got := os.Getenv("M365_MASTER_KEY"); got != firstKey {
		t.Fatal("EnsureAutoMasterKey regenerated key instead of reusing persisted .master-key")
	}
	reopened, err := OpenStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reopened.Get(acc.ID)
	if !ok || got.WorkIQAccessToken != "wiq-access" || got.WorkIQRefreshToken != "wiq-refresh" {
		t.Fatalf("failed to decrypt Work IQ tokens after restart: ok=%t", ok)
	}
}

func TestEnsureAutoMasterKeyMigratesFallbackEncryptedAccounts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dir)
	t.Setenv("M365_MASTER_KEY", "")
	t.Setenv("M365_TOKEN_ENCRYPTION_KEY", "")
	t.Setenv("M365_AUTO_MASTER_KEY", "")

	storePath := filepath.Join(dir, "accounts.json")
	store, err := OpenStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(TokenSet{AccessToken: "a", RefreshToken: "legacy-refresh-token", Email: "legacy@example.com", HomeOID: "oid-legacy", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("M365_AUTO_MASTER_KEY", "1")
	if err := EnsureAutoMasterKey(); err != nil {
		t.Fatalf("EnsureAutoMasterKey: %v", err)
	}
	reopened, err := OpenStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reopened.Get(acc.ID)
	if !ok || got.RefreshToken != "legacy-refresh-token" {
		t.Fatalf("expected transparent fallback decryption, ok=%t got=%q", ok, got.RefreshToken)
	}
}

func TestEnsureAutoMasterKeyExplicitEnvTakesPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dir)
	t.Setenv("M365_AUTO_MASTER_KEY", "1")
	t.Setenv("M365_MASTER_KEY", "operator-provided-secret")
	t.Setenv("M365_TOKEN_ENCRYPTION_KEY", "")

	if err := EnsureAutoMasterKey(); err != nil {
		t.Fatalf("EnsureAutoMasterKey: %v", err)
	}
	if got := os.Getenv("M365_MASTER_KEY"); got != "operator-provided-secret" {
		t.Fatalf("explicit M365_MASTER_KEY was altered: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".master-key")); !os.IsNotExist(err) {
		t.Fatalf("expected .master-key NOT to be created when explicit key is set, stat err=%v", err)
	}
}

func TestEnsureAutoMasterKeyNoOpWhenDisabled(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dir)
	t.Setenv("M365_AUTO_MASTER_KEY", "")
	t.Setenv("M365_MASTER_KEY", "")
	t.Setenv("M365_TOKEN_ENCRYPTION_KEY", "")

	if err := EnsureAutoMasterKey(); err != nil {
		t.Fatalf("EnsureAutoMasterKey: %v", err)
	}
	if EncryptionKeyConfigured() {
		t.Fatal("expected EncryptionKeyConfigured() == false when auto bootstrap disabled")
	}
	if _, err := os.Stat(filepath.Join(dir, ".master-key")); !os.IsNotExist(err) {
		t.Fatalf("expected .master-key NOT to be created when disabled, stat err=%v", err)
	}
}
