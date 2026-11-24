package web

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"

	"github.com/gorilla/websocket"
)

type recoveryAttempt struct {
	conversationID string
	sessionID      string
	accountToken   string
}

type recoveryFake struct {
	mu       sync.Mutex
	attempts []recoveryAttempt
	failures map[int]string
}

func (f *recoveryFake) websocketHandler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	attempt := len(f.attempts) + 1
	f.attempts = append(f.attempts, recoveryAttempt{
		conversationID: r.URL.Query().Get("ConversationId"),
		sessionID:      r.URL.Query().Get("X-SessionId"),
		accountToken:   r.URL.Query().Get("access_token"),
	})
	failure := f.failures[attempt]
	f.mu.Unlock()
	if failure == "rate_limit" {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	if _, _, err := conn.ReadMessage(); err != nil {
		return
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e")); err != nil {
		return
	}
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			return
		}
		for _, part := range strings.Split(string(frame), "\x1e") {
			var request struct {
				Type      int `json:"type"`
				Arguments []struct {
					Message struct {
						Text string `json:"text"`
					} `json:"message"`
				} `json:"arguments"`
			}
			if json.Unmarshal([]byte(part), &request) != nil || request.Type != 4 || len(request.Arguments) == 0 {
				continue
			}
			switch failure {
			case "timeout":
				return
			case "unknown":
				encoded, _ := json.Marshal(map[string]any{"type": 3, "error": map[string]any{"message": "unclassified continuation failure"}})
				_ = conn.WriteMessage(websocket.TextMessage, append(encoded, 0x1e))
				return
			}
			completion := map[string]any{
				"type": 2,
				"item": map[string]any{"result": map[string]any{"value": "Success", "message": "recovered answer"}},
			}
			encoded, _ := json.Marshal(completion)
			_ = conn.WriteMessage(websocket.TextMessage, append(append(encoded, 0x1e), []byte(`{"type":3}`+"\x1e")...))
			return
		}
	}
}

func (f *recoveryFake) snapshotAttempts() []recoveryAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recoveryAttempt(nil), f.attempts...)
}

func newConversationRecoveryServer(t *testing.T, fake *recoveryFake) *Server {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("M365_MASTER_KEY", "conversation-recovery-test-key")
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
	t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(dir, "users.json"))
	t.Setenv("M365_USAGE_LOG", filepath.Join(dir, "usage.jsonl"))

	wsServer := httptest.NewTLSServer(http.HandlerFunc(fake.websocketHandler))
	t.Cleanup(wsServer.Close)
	dialer := &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, wsServer.Listener.Addr().String())
		},
	}
	client := &chathub.Client{HTTPHeader: make(http.Header), Dialer: dialer}
	store, err := auth.OpenStore(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ id, token string }{{"recovery-primary", "primary-token"}, {"recovery-secondary", "secondary-token"}} {
		if _, err := store.Upsert(auth.TokenSet{
			AccessToken: item.token, RefreshToken: "refresh-" + item.id,
			ExpiresAt: time.Now().Add(time.Hour), HomeOID: item.id, TenantID: "recovery-tenant",
		}); err != nil {
			t.Fatal(err)
		}
	}
	settings := defaultRuntimeSettings()
	s := &Server{
		tokens:              store,
		accountPool:         newAccountHealth(),
		accountConcurrency:  newAccountConcurrency(),
		chat:                client,
		sessions:            openSessionStore(),
		userSessions:        openUserSessionStore(30 * time.Minute),
		sessionResolver:     openSessionResolver(),
		conversationManager: openConversationManager(),
		contextAffinity:     newContextAffinity(),
		convCache:           newConversationCache(),
		settings:            &settingsStore{v: settings},
		usage:               &usageLog{Path: filepath.Join(dir, "usage.jsonl"), persist: &persistStore{flush: func() error { return nil }}},
	}
	s.mu.Lock()
	s.lastHealthyAccount = "recovery-primary"
	s.mu.Unlock()
	healthPingMu.Lock()
	healthPingSeen["recovery-primary"] = time.Now()
	healthPingSeen["recovery-secondary"] = time.Now()
	healthPingMu.Unlock()
	t.Cleanup(func() {
		healthPingMu.Lock()
		delete(healthPingSeen, "recovery-primary")
		delete(healthPingSeen, "recovery-secondary")
		healthPingMu.Unlock()
	})
	return s
}

func recoveryChat(t *testing.T, s *Server, messages []map[string]any, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"model": "gpt-5.5", "messages": messages})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	r = r.WithContext(ctx)
	r.Header.Set("Authorization", "Bearer recovery-test-key")
	r.Header.Set("User-Agent", "conversation-recovery-test")
	r.Header.Set(sessionHeaderName, "recovery-chat")
	w := httptest.NewRecorder()
	s.openaiChat(w, r)
	return w
}

func TestBoundConversationRateLimitAndTimeoutKeepBinding(t *testing.T) {
	for _, failure := range []string{"rate_limit", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			fake := &recoveryFake{failures: map[int]string{2: failure, 3: "rate_limit"}}
			s := newConversationRecoveryServer(t, fake)
			messages := []map[string]any{{"role": "user", "content": "initial prompt"}}
			first := recoveryChat(t, s, messages, context.Background())
			if first.Code != http.StatusOK {
				t.Fatalf("initial turn status=%d body=%s", first.Code, first.Body.String())
			}
			_, answer := continuityClientResult(t, first, false)
			messages = append(messages, map[string]any{"role": "assistant", "content": answer}, map[string]any{"role": "user", "content": "retry this turn"})

			for i := 0; i < 2; i++ {
				w := recoveryChat(t, s, messages, context.Background())
				if w.Code < 400 {
					t.Fatalf("failed attempt %d unexpectedly succeeded: %s", i+1, w.Body.String())
				}
				want := CategoryQuota429
				if i == 0 && failure == "timeout" {
					want = CategoryWSReadTimeout
				}
				if got := ErrorCategory(w.Header().Get("X-M365-Proxy-Error")); got != want {
					t.Fatalf("failed attempt %d category=%s want %s body=%s", i+1, got, want, w.Body.String())
				}
			}
			recovered := recoveryChat(t, s, messages, context.Background())
			if recovered.Code != http.StatusOK {
				t.Fatalf("caller retry status=%d body=%s", recovered.Code, recovered.Body.String())
			}
			attempts := fake.snapshotAttempts()
			if len(attempts) != 4 {
				t.Fatalf("upstream attempts=%d, want initial + two caller retries + recovery: %+v", len(attempts), attempts)
			}
			for i, got := range attempts[1:] {
				if got.conversationID != attempts[0].conversationID || got.sessionID != attempts[0].sessionID || got.accountToken != "primary-token" {
					t.Errorf("attempt %d changed bound account/IDs: initial=%+v got=%+v", i+2, attempts[0], got)
				}
			}
		})
	}
}

func TestBoundConversationUnknownErrorRetainsBinding(t *testing.T) {
	fake := &recoveryFake{failures: map[int]string{2: "unknown"}}
	s := newConversationRecoveryServer(t, fake)
	messages := []map[string]any{{"role": "user", "content": "initial prompt"}}
	first := recoveryChat(t, s, messages, context.Background())
	if first.Code != http.StatusOK {
		t.Fatalf("initial turn status=%d body=%s", first.Code, first.Body.String())
	}
	_, answer := continuityClientResult(t, first, false)
	messages = append(messages, map[string]any{"role": "assistant", "content": answer}, map[string]any{"role": "user", "content": "retry after unknown failure"})

	failed := recoveryChat(t, s, messages, context.Background())
	if failed.Code < 400 {
		t.Fatalf("unknown upstream failure status=%d body=%s", failed.Code, failed.Body.String())
	}
	if got := ErrorCategory(failed.Header().Get("X-M365-Proxy-Error")); got != CategoryUnknown {
		t.Fatalf("unclassified completion category=%s, want UNKNOWN", got)
	}
	if got := ClassifyError(io.ErrUnexpectedEOF); got != CategoryUnknown {
		t.Fatalf("unclassified transport evidence category=%s, want UNKNOWN", got)
	}
	recovered := recoveryChat(t, s, messages, context.Background())
	if recovered.Code != http.StatusOK {
		t.Fatalf("caller retry status=%d body=%s", recovered.Code, recovered.Body.String())
	}
	attempts := fake.snapshotAttempts()
	if len(attempts) != 3 {
		t.Fatalf("upstream attempts=%d, want three calls without internal replay: %+v", len(attempts), attempts)
	}
	for i, got := range attempts[1:] {
		if got != attempts[0] {
			t.Errorf("attempt %d changed binding: initial=%+v got=%+v", i+2, attempts[0], got)
		}
	}
}

func TestBoundConversationCancellationDoesNotCreateReplacement(t *testing.T) {
	fake := &recoveryFake{failures: map[int]string{}}
	s := newConversationRecoveryServer(t, fake)
	messages := []map[string]any{{"role": "user", "content": "initial prompt"}}
	first := recoveryChat(t, s, messages, context.Background())
	if first.Code != http.StatusOK {
		t.Fatalf("initial turn status=%d body=%s", first.Code, first.Body.String())
	}
	_, answer := continuityClientResult(t, first, false)
	messages = append(messages, map[string]any{"role": "assistant", "content": answer}, map[string]any{"role": "user", "content": "cancel then retry"})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := recoveryChat(t, s, messages, ctx)
	if canceled.Code < 400 {
		t.Fatalf("canceled turn status=%d body=%s", canceled.Code, canceled.Body.String())
	}
	if got := ErrorCategory(canceled.Header().Get("X-M365-Proxy-Error")); got != CategoryClientCanceled {
		t.Fatalf("canceled request category=%s, want CLIENT_CANCELED", got)
	}
	recovered := recoveryChat(t, s, messages, context.Background())
	if recovered.Code != http.StatusOK {
		t.Fatalf("retry after cancellation status=%d body=%s", recovered.Code, recovered.Body.String())
	}
	attempts := fake.snapshotAttempts()
	if len(attempts) != 2 {
		t.Fatalf("upstream attempts=%d, want no upstream attempt for canceled call: %+v", len(attempts), attempts)
	}
	if attempts[1] != attempts[0] {
		t.Fatalf("cancellation changed binding: initial=%+v retry=%+v", attempts[0], attempts[1])
	}
}
