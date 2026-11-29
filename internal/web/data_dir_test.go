package web

import (
	"encoding/json"
	"m365-copilot2api/internal/config"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func clearDataDirTestEnvs(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"M365_DATA_DIR",
		"M365_CONFIG",
		"M365_API_KEYS",
		"M365_SESSION_CACHE",
		"M365_LEGACY_SESSION_CACHE",
		"M365_USER_SESSION_CACHE",
		"M365_CONVERSATION_CACHE",
		"M365_STATS_FILE",
	} {
		t.Setenv(key, "")
	}
	resetCacheStatsForTest()
	t.Cleanup(resetCacheStatsForTest)
}

func TestDataDirResolvesAllStoresUnderSingleDir(t *testing.T) {
	clearDataDirTestEnvs(t)
	dir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dir)

	if got, want := config.Path(), filepath.Join(dir, "accounts.json"); got != want {
		t.Fatalf("config.Path() = %q, want %q", got, want)
	}
	if got, want := openAPIKeys().Path, filepath.Join(dir, "api-keys.json"); got != want {
		t.Fatalf("openAPIKeys().Path = %q, want %q", got, want)
	}
	if got, want := openSessionResolver().path, filepath.Join(dir, "sessions.json"); got != want {
		t.Fatalf("openSessionResolver().path = %q, want %q", got, want)
	}
	if got, want := openSessionStore().path, filepath.Join(dir, "legacy-sessions.json"); got != want {
		t.Fatalf("openSessionStore().path = %q, want %q", got, want)
	}
	if got, want := openUserSessionStore(time.Hour).path, filepath.Join(dir, "user-sessions.json"); got != want {
		t.Fatalf("openUserSessionStore().path = %q, want %q", got, want)
	}
	if got, want := openConversationManager().path, filepath.Join(dir, "conversations.json"); got != want {
		t.Fatalf("openConversationManager().path = %q, want %q", got, want)
	}
	if got, want := getCacheStats().path, filepath.Join(dir, "stats.json"); got != want {
		t.Fatalf("getCacheStats().path = %q, want %q", got, want)
	}
}

func TestDataDirExplicitEnvOverridesTakePrecedence(t *testing.T) {
	clearDataDirTestEnvs(t)
	dataDir := t.TempDir()
	overrideDir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dataDir)
	t.Setenv("M365_CONFIG", filepath.Join(overrideDir, "custom-accounts.json"))
	t.Setenv("M365_API_KEYS", filepath.Join(overrideDir, "custom-keys.json"))
	t.Setenv("M365_SESSION_CACHE", filepath.Join(overrideDir, "custom-sessions.json"))
	t.Setenv("M365_LEGACY_SESSION_CACHE", filepath.Join(overrideDir, "custom-legacy.json"))
	t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(overrideDir, "custom-users.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(overrideDir, "custom-conversations.json"))
	t.Setenv("M365_STATS_FILE", filepath.Join(overrideDir, "custom-stats.json"))

	if got, want := config.Path(), filepath.Join(overrideDir, "custom-accounts.json"); got != want {
		t.Fatalf("config.Path() = %q, want %q", got, want)
	}
	if got, want := openAPIKeys().Path, filepath.Join(overrideDir, "custom-keys.json"); got != want {
		t.Fatalf("openAPIKeys().Path = %q, want %q", got, want)
	}
	if got, want := openSessionResolver().path, filepath.Join(overrideDir, "custom-sessions.json"); got != want {
		t.Fatalf("openSessionResolver().path = %q, want %q", got, want)
	}
	if got, want := openSessionStore().path, filepath.Join(overrideDir, "custom-legacy.json"); got != want {
		t.Fatalf("openSessionStore().path = %q, want %q", got, want)
	}
	if got, want := openUserSessionStore(time.Hour).path, filepath.Join(overrideDir, "custom-users.json"); got != want {
		t.Fatalf("openUserSessionStore().path = %q, want %q", got, want)
	}
	if got, want := openConversationManager().path, filepath.Join(overrideDir, "custom-conversations.json"); got != want {
		t.Fatalf("openConversationManager().path = %q, want %q", got, want)
	}
	if got, want := getCacheStats().path, filepath.Join(overrideDir, "custom-stats.json"); got != want {
		t.Fatalf("getCacheStats().path = %q, want %q", got, want)
	}
}

func TestDataDirFallbackCompatibilityWhenUnset(t *testing.T) {
	clearDataDirTestEnvs(t)
	home, _ := os.UserHomeDir()
	wantHome := func(name string) string {
		return filepath.Join(home, ".config", "m365-copilot2api", name)
	}

	if got, want := config.Path(), wantHome("accounts.json"); got != want {
		t.Fatalf("config.Path() = %q, want %q", got, want)
	}
	if got, want := openAPIKeys().Path, wantHome("api-keys.json"); got != want {
		t.Fatalf("openAPIKeys().Path = %q, want %q", got, want)
	}
	if got, want := openSessionResolver().path, "sessions.json"; got != want {
		t.Fatalf("openSessionResolver().path = %q, want %q", got, want)
	}
	if got, want := openSessionStore().path, filepath.Join(os.TempDir(), "m365-copilot2api-sessions.json"); got != want {
		t.Fatalf("openSessionStore().path = %q, want %q", got, want)
	}
	if got, want := openUserSessionStore(time.Hour).path, filepath.Join(os.TempDir(), "m365-copilot2api-user-sessions.json"); got != want {
		t.Fatalf("openUserSessionStore().path = %q, want %q", got, want)
	}
	if got, want := openConversationManager().path, "conversations.json"; got != want {
		t.Fatalf("openConversationManager().path = %q, want %q", got, want)
	}
	if got, want := statsPath(), wantHome("stats.json"); got != want {
		t.Fatalf("statsPath() = %q, want %q", got, want)
	}
}

func TestSessionStoresDoNotCollideUnderDataDir(t *testing.T) {
	clearDataDirTestEnvs(t)
	dir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dir)
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))

	sr := openSessionResolver()
	ss := openSessionStore()
	if sr.path == ss.path {
		t.Fatalf("sessionResolver and sessionStore share the same path %q", sr.path)
	}

	sr.Bind("explicit-1", "conv-resolver", "acc-1",
		&oaiReq{Messages: []oaiMsg{{Role: "user", Content: "hi"}}},
		"sess-resolver",
		resolverTestRequest("127.0.0.1", "test-ua", "alice"))
	if err := sr.flush(); err != nil {
		t.Fatalf("sessionResolver.flush: %v", err)
	}

	ss.upsert(conversation{
		ID:             "legacy-1",
		AccountID:      "acc-1",
		ConversationID: "conv-legacy",
		SessionID:      "sess-legacy",
		Title:          "legacy chat",
	})
	if err := ss.flush(); err != nil {
		t.Fatalf("sessionStore.flush: %v", err)
	}

	rawResolver, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatalf("read sessions.json: %v", err)
	}
	var resolverList []sessionBinding
	if err := json.Unmarshal(rawResolver, &resolverList); err != nil || len(resolverList) != 1 {
		t.Fatalf("sessions.json should contain 1 sessionBinding array item, err=%v len=%d", err, len(resolverList))
	}

	rawLegacy, err := os.ReadFile(filepath.Join(dir, "legacy-sessions.json"))
	if err != nil {
		t.Fatalf("read legacy-sessions.json: %v", err)
	}
	var legacyMap map[string]conversation
	if err := json.Unmarshal(rawLegacy, &legacyMap); err != nil || len(legacyMap) != 1 {
		t.Fatalf("legacy-sessions.json should contain 1 conversation map entry, err=%v len=%d", err, len(legacyMap))
	}

	reloadedSR := openSessionResolver()
	if got := reloadedSR.ListSessions(); len(got) != 1 || got[0].ConversationID != "conv-resolver" {
		t.Fatalf("reloaded sessionResolver lost binding: %+v", got)
	}
	reloadedSS := openSessionStore()
	if got, ok := reloadedSS.get("legacy-1"); !ok || got.ConversationID != "conv-legacy" {
		t.Fatalf("reloaded sessionStore lost conversation: ok=%t got=%+v", ok, got)
	}
}

func TestCacheStatsLazyDataDirPersistence(t *testing.T) {
	clearDataDirTestEnvs(t)
	dir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dir)

	cs := getCacheStats()
	cs.RecordRequest("sk-test", true, 100, 250, 2)
	if err := cs.flush(); err != nil {
		t.Fatalf("cacheStats.flush: %v", err)
	}

	statsFile := filepath.Join(dir, "stats.json")
	if _, err := os.Stat(statsFile); err != nil {
		t.Fatalf("expected stats.json in M365_DATA_DIR, got err: %v", err)
	}

	resetCacheStatsForTest()
	reloaded := getCacheStats()
	snap := reloaded.GetStats()
	if snap.TotalRequests != 1 || snap.CacheHits != 1 || snap.TokensSaved != 250 {
		t.Fatalf("reloaded stats mismatch: %+v", snap)
	}

	reloaded.Reset()
	if err := reloaded.flush(); err != nil {
		t.Fatalf("cacheStats.flush after reset: %v", err)
	}
	resetCacheStatsForTest()
	if snap2 := getCacheStats().GetStats(); snap2.TotalRequests != 0 || snap2.TokensSaved != 0 {
		t.Fatalf("expected reset stats persisted in M365_DATA_DIR, got %+v", snap2)
	}
}

func TestAPIKeysUnmarshalIgnoresPersistedHostPath(t *testing.T) {
	clearDataDirTestEnvs(t)
	dir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dir)

	wantPath := filepath.Join(dir, "api-keys.json")
	legacyJSON := `{"Path":"C:\\Users\\migrated\\.config\\m365-copilot2api\\api-keys.json","keys":[{"id":"k1","name":"test","prefix":"sk-test","hash":"abc"}]}`
	if err := os.WriteFile(wantPath, []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	ks := openAPIKeys()
	if ks.Path != wantPath {
		t.Fatalf("openAPIKeys().Path overwritten by JSON: got %q, want %q", ks.Path, wantPath)
	}
	if err := ks.flush(); err != nil {
		t.Fatalf("apiKeyStore.flush: %v", err)
	}
	raw, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if _, hasPath := obj["Path"]; hasPath {
		t.Fatalf("flushed api-keys.json must not serialize Path field: %s", string(raw))
	}
}
