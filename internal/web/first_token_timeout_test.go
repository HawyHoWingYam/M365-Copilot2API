package web

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

func TestFirstTokenTimeoutReturns504WithoutSingleAccountLockout(t *testing.T) {
	if got := upstreamStatus(chathub.ErrFirstTokenTimeout); got != http.StatusGatewayTimeout {
		t.Fatalf("upstreamStatus(ErrFirstTokenTimeout) = %d, want %d", got, http.StatusGatewayTimeout)
	}
	if got := ClassifyError(chathub.ErrFirstTokenTimeout); got != CategoryFirstTokenTimeout {
		t.Fatalf("ClassifyError(ErrFirstTokenTimeout) = %q, want %q", got, CategoryFirstTokenTimeout)
	}

	h := newAccountHealth()
	h.MarkFailure("solo-acc", chathub.ErrFirstTokenTimeout, 30*time.Second)
	if !h.Available("solo-acc") {
		t.Fatal("single account must remain available immediately after ErrFirstTokenTimeout")
	}

	// End-to-end single-account server check: turn 1 stays silent until
	// FirstTokenTimeout fires -> HTTP 504 upstream_timeout; turn 2 immediately
	// succeeds with HTTP 200 (never 429 rate_limit_exhausted).
	var turn atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	wsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		n := turn.Add(1)
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e"))
		// Consume frames until chat_request arrives.
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if strings.Contains(string(raw), `"chat_request"`) {
				break
			}
		}
		if n == 1 {
			// Stall longer than 1s FirstTokenTimeout.
			time.Sleep(1500 * time.Millisecond)
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"a-1","author":"bot","messageType":"Chat","text":"recovered ok"}]}}}`+"\x1e"))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"request_end","outcome":{"category":"Success"}}}`+"\x1e"))
	}))
	defer wsServer.Close()

	dir := t.TempDir()
	dialer := &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, wsServer.Listener.Addr().String())
		},
	}
	store, err := auth.OpenStore(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(auth.TokenSet{
		AccessToken:  "tok",
		RefreshToken: "ref",
		ExpiresAt:    time.Now().Add(time.Hour),
		HomeOID:      "solo-oid",
		TenantID:     "solo-tid",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultRuntimeSettings()
	cfg.LicenseType = "Premium"
	cfg.EnableWorkIQ = true
	cfg.FirstTokenTimeoutSeconds = 1
	cfg.ChatTimeoutSeconds = 10

	s := &Server{
		tokens:              store,
		accountPool:         newAccountHealth(),
		accountConcurrency:  newAccountConcurrency(),
		chat:                &chathub.Client{HTTPHeader: make(http.Header), Dialer: dialer},
		sessions:            openSessionStore(),
		userSessions:        openUserSessionStore(30 * time.Minute),
		sessionResolver:     openSessionResolver(),
		conversationManager: openConversationManager(),
		settings:            &settingsStore{path: filepath.Join(dir, "settings.json"), v: cfg},
		convCache:           newConversationCache(),
		contextAffinity:     newContextAffinity(),
		responseMessages:    map[string]map[string]*RespNode{},
		usage:               &usageLog{Path: filepath.Join(dir, "usage.jsonl"), persist: &persistStore{flush: func() error { return nil }}},
	}
	healthPingMu.Lock()
	healthPingSeen[acc.ID] = time.Now()
	healthPingMu.Unlock()
	t.Cleanup(func() {
		healthPingMu.Lock()
		delete(healthPingSeen, acc.ID)
		healthPingMu.Unlock()
	})

	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":false,"metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"slow turn"}]}`))
	w1 := httptest.NewRecorder()
	s.openaiChat(w1, req1)
	if w1.Code != http.StatusGatewayTimeout {
		t.Fatalf("first turn status = %d body=%s, want 504", w1.Code, w1.Body.String())
	}
	var errResp map[string]any
	if json.Unmarshal(w1.Body.Bytes(), &errResp) == nil {
		errObj, _ := errResp["error"].(map[string]any)
		if errObj["type"] != "upstream_timeout" {
			t.Fatalf("first turn error.type = %v, want upstream_timeout", errObj["type"])
		}
	}

	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":false,"metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"next turn"}]}`))
	w2 := httptest.NewRecorder()
	s.openaiChat(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("second turn status = %d body=%s, want 200 (must not be 429 locked out)", w2.Code, w2.Body.String())
	}
	if !strings.Contains(w2.Body.String(), "recovered ok") {
		t.Fatalf("second turn body = %s, want recovered ok", w2.Body.String())
	}
}
