package web

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"

	"github.com/gorilla/websocket"
)

type continuityIdentity struct {
	conversationID string
	sessionID      string
}

type continuityFake struct {
	mu          sync.Mutex
	identities  []continuityIdentity
	created     map[string]bool
	deleteCount int
	repairCount int
	noToolCount int
	deleteSeen  chan string
}

func newContinuityFake() *continuityFake {
	return &continuityFake{created: map[string]bool{}, deleteSeen: make(chan string, 32)}
}

func (f *continuityFake) websocketHandler(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	identity := continuityIdentity{
		conversationID: r.URL.Query().Get("ConversationId"),
		sessionID:      r.URL.Query().Get("X-SessionId"),
	}
	f.mu.Lock()
	f.identities = append(f.identities, identity)
	if !f.created[identity.conversationID] {
		f.created[identity.conversationID] = true
	}
	f.mu.Unlock()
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
			text := request.Arguments[0].Message.Text
			if strings.Contains(text, "Repair this tool routing output") {
				f.mu.Lock()
				f.repairCount++
				f.mu.Unlock()
			}
			reply := continuityReply(text)
			if reply == "NO_TOOL_NEEDED" {
				f.mu.Lock()
				f.noToolCount++
				f.mu.Unlock()
			}
			completion := map[string]any{
				"type": 2,
				"item": map[string]any{"result": map[string]any{"value": "Success", "message": reply}},
			}
			encoded, _ := json.Marshal(completion)
			if err := conn.WriteMessage(websocket.TextMessage, append(append(encoded, 0x1e), []byte(`{"type":3}`+"\x1e")...)); err != nil {
				return
			}
			return
		}
	}
}

func continuityReply(prompt string) string {
	if strings.Contains(prompt, "Repair this tool routing output") {
		return `{"calls":[{"name":"get_order","arguments":{"order_id":"SO-17"}}]}`
	}
	if strings.Contains(prompt, "You are a tool selection assistant") {
		switch {
		case strings.Contains(prompt, "Force initial router repair"):
			return "This tool decision needs repair."
		case strings.Contains(prompt, "Which field changed"):
			return "NO_TOOL_NEEDED"
		case strings.Contains(prompt, "Summarize the verified change"):
			return "NO_TOOL_NEEDED"
		case strings.Contains(prompt, "Verify the memo value"):
			return `CALL_TOOL: get_order({"order_id":"SO-17"})`
		case strings.Contains(prompt, "Update the memo to urgent"):
			return `CALL_TOOL: update_order({"order_id":"SO-17","memo":"urgent"})`
		default:
			return `CALL_TOOL: get_order({"order_id":"SO-17"})`
		}
	}
	if strings.Contains(prompt, "memo") && strings.Contains(prompt, "urgent") {
		return "The memo field was changed to urgent."
	}
	return "I cannot identify the changed field from the available results."
}

func (f *continuityFake) deleteHandler(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	var request struct {
		Action         string `json:"action"`
		ConversationID string `json:"conversationId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	if request.Action == "DeleteConversation" {
		f.mu.Lock()
		f.deleteCount++
		f.mu.Unlock()
		f.deleteSeen <- request.ConversationID
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{}`)
}

type continuityRoundTripper struct {
	endpoint *url.URL
}

func (rt continuityRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	local := request.Clone(request.Context())
	local.URL = &url.URL{Scheme: rt.endpoint.Scheme, Host: rt.endpoint.Host, Path: request.URL.Path, RawQuery: request.URL.RawQuery}
	local.Host = rt.endpoint.Host
	return http.DefaultTransport.RoundTrip(local)
}

func TestRouterConversationContinuityHandler(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "non_stream", true: "stream"}[stream], func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("M365_MASTER_KEY", "continuity-regression-test-key")
			t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
			t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
			t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(dir, "users.json"))
			t.Setenv("M365_USAGE_LOG", filepath.Join(dir, "usage.jsonl"))
			fake := newContinuityFake()
			wsServer := httptest.NewTLSServer(http.HandlerFunc(fake.websocketHandler))
			defer wsServer.Close()
			dialer := &websocket.Dialer{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
				NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, wsServer.Listener.Addr().String())
				},
			}
			client := &chathub.Client{HTTPHeader: make(http.Header), Dialer: dialer}

			deleteServer := httptest.NewServer(http.HandlerFunc(fake.deleteHandler))
			defer deleteServer.Close()
			deleteEndpoint, _ := url.Parse(deleteServer.URL)
			oldCloudClient := m365CloudClient
			cloud := NewM365CloudClient("synthetic-client", "synthetic-tenant", "synthetic-refresh")
			cloud.accessToken = "synthetic-access"
			cloud.expiresAt = time.Now().Add(time.Hour)
			cloud.httpClient = &http.Client{Transport: continuityRoundTripper{endpoint: deleteEndpoint}}
			m365CloudClient = cloud
			t.Cleanup(func() { m365CloudClient = oldCloudClient })

			store, err := auth.OpenStore(filepath.Join(dir, "accounts.json"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Upsert(auth.TokenSet{
				AccessToken: "synthetic-token", RefreshToken: "synthetic-refresh",
				ExpiresAt: time.Now().Add(time.Hour), HomeOID: "continuity-account", TenantID: "continuity-tenant",
			}); err != nil {
				t.Fatal(err)
			}
			settings := defaultRuntimeSettings()
			settings.ToolPlanningMode = "router"
			s := &Server{
				tokens: store, accountPool: newAccountHealth(), accountConcurrency: newAccountConcurrency(), chat: client,
				sessions: openSessionStore(), userSessions: openUserSessionStore(30 * time.Minute),
				sessionResolver: openSessionResolver(), conversationManager: openConversationManager(),
				settings: &settingsStore{v: settings}, convCache: newConversationCache(), contextAffinity: newContextAffinity(),
				usage: &usageLog{Path: filepath.Join(dir, "usage.jsonl"), persist: &persistStore{flush: func() error { return nil }}},
			}
			healthPingMu.Lock()
			healthPingSeen["continuity-account"] = time.Now()
			healthPingMu.Unlock()
			t.Cleanup(func() {
				healthPingMu.Lock()
				delete(healthPingSeen, "continuity-account")
				healthPingMu.Unlock()
			})

			tools := []any{
				map[string]any{"type": "function", "function": map[string]any{"name": "get_order", "parameters": map[string]any{"type": "object", "properties": map[string]any{"order_id": map[string]any{"type": "string"}}, "required": []string{"order_id"}, "additionalProperties": false}}},
				map[string]any{"type": "function", "function": map[string]any{"name": "update_order", "parameters": map[string]any{"type": "object", "properties": map[string]any{"order_id": map[string]any{"type": "string"}, "memo": map[string]any{"type": "string"}}, "required": []string{"order_id", "memo"}, "additionalProperties": false}}},
			}
			messages := []map[string]any{{"role": "user", "content": "Find order SO-17 details. Force initial router repair."}}
			finalAnswer := ""
			for _, userTurn := range []string{"", "Update the memo to urgent", "Verify the memo value", "Summarize the verified change", "Which field changed?"} {
				if userTurn != "" {
					messages = append(messages, map[string]any{"role": "user", "content": userTurn})
				}
				payload, _ := json.Marshal(map[string]any{"model": "gpt-5.5", "messages": messages, "tools": tools, "tool_choice": "auto", "stream": stream})
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(payload)))
				r.Header.Set("Authorization", "Bearer continuity-key")
				r.Header.Set("User-Agent", "continuity-test-client")
				w := httptest.NewRecorder()
				s.openaiChat(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("turn %q status=%d body=%s", userTurn, w.Code, w.Body.String())
				}
				assistant, answer := continuityClientResult(t, w, stream)
				if len(assistant.ToolCalls) > 0 {
					messages = append(messages, map[string]any{"role": "assistant", "content": nil, "tool_calls": assistant.ToolCalls})
					call := assistant.ToolCalls[0]
					id, _ := call["id"].(string)
					fn, _ := call["function"].(map[string]any)
					name, _ := fn["name"].(string)
					result := map[string]string{
						"get_order":    "Order SO-17: memo=old, status=pending",
						"update_order": "Success: memo updated to urgent",
					}[name]
					if userTurn == "Verify the memo value" {
						result = "Verified order SO-17: memo=urgent"
					}
					messages = append(messages, map[string]any{"role": "tool", "tool_call_id": id, "content": result})
				} else {
					finalAnswer = answer
					if finalAnswer == "" {
						var response map[string]any
						_ = json.Unmarshal(w.Body.Bytes(), &response)
						_ = response
					}
					messages = append(messages, map[string]any{"role": "assistant", "content": answer})
				}
			}
			if !strings.Contains(finalAnswer, "memo") || !strings.Contains(finalAnswer, "urgent") {
				t.Errorf("follow-up did not use the structured verified result: %q", finalAnswer)
			}
			waitForContinuityDeletes(t, fake)
			fake.mu.Lock()
			identities := append([]continuityIdentity(nil), fake.identities...)
			created := len(fake.created)
			deletes := fake.deleteCount
			repairs := fake.repairCount
			noTools := fake.noToolCount
			fake.mu.Unlock()
			unique := map[continuityIdentity]bool{}
			for _, identity := range identities {
				unique[identity] = true
			}
			if len(identities) == 0 || len(unique) != 1 {
				t.Errorf("upstream conversation/session split: requests=%d unique_bindings=%d identities=%v", len(identities), len(unique), identities)
			}
			if created != 1 {
				t.Errorf("upstream creations=%d, want exactly one", created)
			}
			if deletes != 0 {
				t.Errorf("upstream deletions=%d, want zero for the bound conversation", deletes)
			}
			if repairs != 1 || noTools != 2 {
				t.Errorf("repair calls=%d no-tool decisions=%d, want 1 and 2", repairs, noTools)
			}

			chat := func(explicitID string, messages []map[string]any, temp bool, user, sessionKey string) (continuityIdentity, string) {
				fake.mu.Lock()
				before := len(fake.identities)
				fake.mu.Unlock()
				body := map[string]any{"model": "gpt-5.5", "messages": messages, "stream": stream}
				if temp {
					body["metadata"] = map[string]any{"copilot_temp_session": true}
				}
				if user != "" {
					body["user"] = user
				}
				if sessionKey != "" {
					body["session_key"] = sessionKey
				}
				payload, _ := json.Marshal(body)
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(payload)))
				r.Header.Set("Authorization", "Bearer continuity-key")
				r.Header.Set("User-Agent", "continuity-isolation-test")
				r.Header.Set(sessionHeaderName, explicitID)
				w := httptest.NewRecorder()
				s.openaiChat(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("explicit chat %q temp=%v status=%d body=%s", explicitID, temp, w.Code, w.Body.String())
				}
				identity, ok := func() (continuityIdentity, bool) {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					if len(fake.identities) <= before {
						return continuityIdentity{}, false
					}
					return fake.identities[before], true
				}()
				if !ok {
					t.Fatalf("explicit chat %q did not reach fake upstream", explicitID)
				}
				_, answer := continuityClientResult(t, w, stream)
				return identity, answer
			}

			isolatedMessages := []map[string]any{{"role": "system", "content": "same cache test system"}, {"role": "user", "content": "same cache test prompt"}}
			isolatedHistory := []oaiMsg{{Role: "system", Content: "same cache test system"}, {Role: "user", Content: "same cache test prompt"}}
			for _, chatID := range []string{"explicit-chat-a", "explicit-chat-b"} {
				const cachedID = "cache-sentinel"
				s.convCache.Store("continuity-account", "gpt-5.5", &cachedConversation{ConversationID: cachedID, SessionID: "cache-session", MessageCount: 0, SystemPrompt: systemPromptHash(isolatedHistory)})
				identity, _ := chat(chatID, isolatedMessages, false, "", "")
				if identity.conversationID == cachedID {
					t.Errorf("explicit chat %q reused the implicit cache conversation", chatID)
				}
			}
			fake.mu.Lock()
			cacheCheck := append([]continuityIdentity(nil), fake.identities[len(fake.identities)-2:]...)
			fake.mu.Unlock()
			if cacheCheck[0].conversationID == cacheCheck[1].conversationID {
				t.Errorf("distinct explicit chat IDs reused one upstream conversation: %v", cacheCheck)
			}

			ownerMessages := []map[string]any{{"role": "system", "content": "persistent chat system"}, {"role": "user", "content": "persistent chat prompt"}}
			owner, ownerAnswer := chat("temp-owner-chat", ownerMessages, false, "", "")
			cacheBeforeTemp := s.convCache.Lookup("continuity-account", "gpt-5.5").ConversationID
			temp, _ := chat("temp-owner-chat", ownerMessages, true, "temp-only-user", "temp-only-session")
			if temp.conversationID == owner.conversationID {
				t.Errorf("temporary request reused persistent upstream conversation %q", owner.conversationID)
			}
			if got := s.convCache.Lookup("continuity-account", "gpt-5.5").ConversationID; got != cacheBeforeTemp {
				t.Errorf("temporary request replaced conversation cache %q with %q", cacheBeforeTemp, got)
			}
			tenant := tenantFromRequest(tenantReq("continuity-key", "127.0.0.1", "continuity-isolation-test"))
			if _, ok := s.sessionResolver.GetSession(tenant, "temp-owner-chat"); !ok {
				t.Fatal("persistent explicit session binding missing before temporary request")
			} else if bound, _ := s.sessionResolver.GetSession(tenant, "temp-owner-chat"); bound.ConversationID != owner.conversationID {
				t.Errorf("temporary request overwrote explicit binding with %q", bound.ConversationID)
			}
			if _, ok := s.userSessions.Get(tenant, "temp-only-user"); ok {
				t.Error("temporary request persisted a user-session binding")
			}
			if _, ok := s.sessions.get("temp-only-session"); ok {
				t.Error("temporary request persisted a session-key binding")
			}
			followup := append(append([]map[string]any{}, ownerMessages...), map[string]any{"role": "assistant", "content": ownerAnswer}, map[string]any{"role": "user", "content": "continue persistent chat"})
			resumed, _ := chat("temp-owner-chat", followup, false, "", "")
			if resumed != owner {
				t.Errorf("persistent chat did not resume its original binding after temp turn: owner=%+v resumed=%+v", owner, resumed)
			}
		})
	}
}

func continuityClientResult(t *testing.T, w *httptest.ResponseRecorder, stream bool) (oaiMsg, string) {
	t.Helper()
	if !stream {
		var response struct {
			Choices []struct {
				Message oaiMsg `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Choices) == 0 {
			t.Fatalf("invalid chat response: err=%v body=%s", err, w.Body.String())
		}
		return response.Choices[0].Message, contentToString(response.Choices[0].Message.Content)
	}
	var assistant oaiMsg
	var content strings.Builder
	scanner := bufio.NewScanner(strings.NewReader(w.Body.String()))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta map[string]any `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) != nil || len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta
		if text, ok := delta["content"].(string); ok {
			content.WriteString(text)
		}
		calls, _ := delta["tool_calls"].([]any)
		for _, raw := range calls {
			item, _ := raw.(map[string]any)
			index, _ := item["index"].(float64)
			for len(assistant.ToolCalls) <= int(index) {
				assistant.ToolCalls = append(assistant.ToolCalls, map[string]any{"function": map[string]any{}})
			}
			target := assistant.ToolCalls[int(index)]
			for _, key := range []string{"id", "type"} {
				if value, ok := item[key]; ok {
					target[key] = value
				}
			}
			fn, _ := item["function"].(map[string]any)
			targetFn, _ := target["function"].(map[string]any)
			if value, ok := fn["name"].(string); ok {
				targetFn["name"] = value
			}
			if value, ok := fn["arguments"].(string); ok {
				args, _ := targetFn["arguments"].(string)
				targetFn["arguments"] = args + value
			}
			target["function"] = targetFn
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return assistant, content.String()
}

func waitForContinuityDeletes(t *testing.T, fake *continuityFake) {
	t.Helper()
	quietUntil := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(quietUntil) {
		select {
		case <-fake.deleteSeen:
			quietUntil = time.Now().Add(50 * time.Millisecond)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

var _ = bufio.NewReader
