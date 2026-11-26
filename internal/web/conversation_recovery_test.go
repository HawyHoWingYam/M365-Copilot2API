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
	mu             sync.Mutex
	attempts       []recoveryAttempt
	failures       map[int]string
	toolMode       bool
	planCalls      int
	planStarted    chan struct{}
	planRelease    chan struct{}
	blockFirstPlan bool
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
			toolReply := "recovered answer"
			if f.toolMode && strings.Contains(request.Arguments[0].Message.Text, "You are a tool selection assistant") {
				text := request.Arguments[0].Message.Text
				f.mu.Lock()
				f.planCalls++
				blockPlan := f.blockFirstPlan && f.planCalls == 1
				started, release := f.planStarted, f.planRelease
				if strings.Contains(text, "Success: memo updated") {
					toolReply = "NO_TOOL_NEEDED"
				} else {
					toolReply = `CALL_TOOL: update_order({"order_id":"SO-17","memo":"urgent"})`
				}
				f.mu.Unlock()
				if started != nil {
					select {
					case started <- struct{}{}:
					default:
					}
				}
				if blockPlan && release != nil {
					<-release
				}
			}
			sendUpdate := func(messages ...map[string]any) {
				update, _ := json.Marshal(map[string]any{"type": 1, "target": "update", "arguments": []any{map[string]any{"messages": messages}}})
				_ = conn.WriteMessage(websocket.TextMessage, append(update, 0x1e))
			}
			switch failure {
			case "timeout":
				return
			case "timeout_stream":
				sendUpdate(map[string]any{"author": "bot", "text": strings.Repeat("partial ", 180)})
				return
			case "unknown", "unknown_stream":
				if failure == "unknown_stream" {
					sendUpdate(map[string]any{"author": "bot", "text": strings.Repeat("partial ", 180)})
				}
				encoded, _ := json.Marshal(map[string]any{"type": 3, "error": map[string]any{"message": "unclassified continuation failure"}})
				_ = conn.WriteMessage(websocket.TextMessage, append(encoded, 0x1e))
				return
			}
			completion := map[string]any{
				"type": 2,
				"item": map[string]any{"result": map[string]any{"value": "Success", "message": toolReply}},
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

func (f *recoveryFake) snapshotPlanCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.planCalls
}

func newConversationRecoveryServer(t *testing.T, fake *recoveryFake) *Server {
	t.Helper()
	t.Setenv("M365_STRICT_MODEL", "")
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
	return recoveryChatMode(t, s, messages, ctx, false)
}

func recoveryChatMode(t *testing.T, s *Server, messages []map[string]any, ctx context.Context, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"model": "gpt-5.5", "messages": messages, "stream": stream})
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

type recoveryError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func recoveryErrorMessage(t *testing.T, w *httptest.ResponseRecorder) recoveryError {
	t.Helper()
	var envelope struct {
		Error recoveryError `json:"error"`
	}
	if json.Unmarshal(w.Body.Bytes(), &envelope) == nil && envelope.Error.Message != "" {
		return envelope.Error
	}
	for _, line := range strings.Split(w.Body.String(), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data: "))
		if line == "" || line == "[DONE]" {
			continue
		}
		var frame struct {
			Error recoveryError `json:"error"`
		}
		if json.Unmarshal([]byte(line), &frame) == nil && frame.Error.Message != "" {
			return frame.Error
		}
	}
	t.Fatalf("response has no error envelope: status=%d body=%s", w.Code, w.Body.String())
	return recoveryError{}
}

func TestBoundConversationContinuationErrorsKeepBinding(t *testing.T) {
	for _, failure := range []string{"rate_limit", "timeout", "unknown"} {
		for _, stream := range []bool{false, true} {
			name := failure + "/non_stream"
			upstreamFailure := failure
			if stream {
				name = failure + "/stream"
				if failure != "rate_limit" {
					name = failure + "/committed_stream"
					upstreamFailure += "_stream"
				}
			}
			t.Run(name, func(t *testing.T) {
				fake := &recoveryFake{failures: map[int]string{2: upstreamFailure, 3: upstreamFailure}}
				s := newConversationRecoveryServer(t, fake)
				messages := []map[string]any{{"role": "user", "content": "initial prompt"}}
				first := recoveryChatMode(t, s, messages, context.Background(), stream)
				if first.Code != http.StatusOK {
					t.Fatalf("initial turn status=%d body=%s", first.Code, first.Body.String())
				}
				if stream && first.Header().Get("Content-Type") != "text/event-stream" {
					t.Fatalf("stream request did not produce SSE: headers=%v body=%s", first.Header(), first.Body.String())
				}
				_, answer := continuityClientResult(t, first, stream)
				messages = append(messages, map[string]any{"role": "assistant", "content": answer}, map[string]any{"role": "user", "content": "retry this same turn"})

				committedStream := stream && failure != "rate_limit"
				for attempt := 0; attempt < 2; attempt++ {
					failed := recoveryChatMode(t, s, messages, context.Background(), stream)
					wantStatus, wantCategory, wantType, wantStreamCode := http.StatusBadGateway, CategoryUnknown, "upstream_error", "upstream_error"
					switch failure {
					case "rate_limit":
						wantStatus, wantCategory, wantType, wantStreamCode = http.StatusTooManyRequests, CategoryQuota429, "rate_limit_error", "rate_limit_exceeded"
					case "timeout":
						wantCategory, wantStreamCode = CategoryWSReadTimeout, "upstream_timeout"
					}
					if committedStream {
						if failed.Code != http.StatusOK || failed.Header().Get("Content-Type") != "text/event-stream" {
							t.Fatalf("committed stream status/content-type=%d/%q, body=%s", failed.Code, failed.Header().Get("Content-Type"), failed.Body.String())
						}
					} else if failed.Code != wantStatus {
						t.Fatalf("failure status=%d want %d body=%s", failed.Code, wantStatus, failed.Body.String())
					}
					responseError := recoveryErrorMessage(t, failed)
					if responseError.Type == "" || !strings.Contains(responseError.Message, conversationBindingRetainedNotice) || !strings.Contains(responseError.Message, "Retry this same turn") {
						t.Fatalf("error response lacks actionable retained-binding guidance: error=%+v body=%s", responseError, failed.Body.String())
					}
					if strings.Contains(failed.Body.String(), "tool_calls") {
						t.Fatalf("failed continuation emitted a successful tool_calls payload: %s", failed.Body.String())
					}
					if committedStream {
						if responseError.Type != "upstream_error" || responseError.Code != wantStreamCode || !strings.Contains(failed.Body.String(), `"finish_reason":"error"`) || !strings.Contains(failed.Body.String(), "data: [DONE]") {
							t.Fatalf("committed SSE error type/code/finish mismatch: error=%+v body=%s", responseError, failed.Body.String())
						}
					} else {
						wantResponseType := wantType
						if stream {
							wantResponseType = wantStreamCode
						}
						if responseError.Type != wantResponseType || ErrorCategory(failed.Header().Get("X-M365-Proxy-Error")) != wantCategory {
							t.Fatalf("error type/category=%s/%s, want %s/%s headers=%v body=%s", responseError.Type, failed.Header().Get("X-M365-Proxy-Error"), wantResponseType, wantCategory, failed.Header(), failed.Body.String())
						}
						if failed.Header().Get("X-M365-Account-Id") != "recovery-primary" || failed.Header().Get("X-M365-Conversation-Binding") != "retained" {
							t.Fatalf("failed response omitted bound account metadata: headers=%v", failed.Header())
						}
					}
				}
				if failure == "unknown" {
					if got := ClassifyError(io.ErrUnexpectedEOF); got != CategoryUnknown {
						t.Fatalf("unclassified transport evidence category=%s, want UNKNOWN", got)
					}
				}

				recovered := recoveryChatMode(t, s, messages, context.Background(), stream)
				if recovered.Code != http.StatusOK {
					t.Fatalf("caller retry status=%d body=%s", recovered.Code, recovered.Body.String())
				}
				attempts := fake.snapshotAttempts()
				if len(attempts) != 4 {
					t.Fatalf("upstream attempts=%d, want initial + two caller retries + recovery (no replacement): %+v", len(attempts), attempts)
				}
				if attempts[0].conversationID == "" || attempts[0].sessionID == "" {
					t.Fatalf("initial turn did not establish both IDs: %+v", attempts[0])
				}
				for i, got := range attempts[1:] {
					if got != attempts[0] {
						t.Errorf("attempt %d changed bound account/IDs: initial=%+v got=%+v", i+2, attempts[0], got)
					}
				}
			})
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
	if attempts[0].conversationID == "" || attempts[0].sessionID == "" {
		t.Fatalf("initial turn did not establish both IDs: %+v", attempts[0])
	}
	if attempts[1] != attempts[0] {
		t.Fatalf("cancellation changed binding: initial=%+v retry=%+v", attempts[0], attempts[1])
	}
}
