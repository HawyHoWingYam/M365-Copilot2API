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
	mu            sync.Mutex
	identities    []continuityIdentity
	created       map[string]bool
	deleteCount   int
	repairCount   int
	noToolCount   int
	multiFileMode bool
	deleteSeen    chan string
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
			reply := f.reply(text)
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

func (f *continuityFake) reply(prompt string) string {
	if f.multiFileMode {
		if strings.Contains(prompt, "You are a tool selection assistant") {
			switch {
			case !strings.Contains(strings.ToLower(prompt), "read readme.md and glossary.md"):
				return "NO_TOOL_NEEDED"
			case !strings.Contains(prompt, "README_RESULT"):
				return `CALL_TOOL: read_file({"path":"README.md"})`
			case !strings.Contains(prompt, "GLOSSARY_RESULT"):
				return `CALL_TOOL: read_file({"path":"GLOSSARY.md"})`
			default:
				return "NO_TOOL_NEEDED"
			}
		}
		if strings.Contains(strings.ToLower(prompt), "the previous response was the internal routing marker") && strings.Contains(prompt, "README_RESULT") && strings.Contains(prompt, "GLOSSARY_RESULT") {
			if strings.Contains(prompt, "中文回答我") {
				return "抱歉，我會用中文回答：README.md介紹專案；GLOSSARY.md定義領域術語。"
			}
			return "README.md介紹專案；GLOSSARY.md定義領域術語。"
		}
		if strings.Contains(prompt, "中文回答我") {
			return "NO_TOOL_NEEDED"
		}
		if strings.Contains(strings.ToLower(prompt), "read readme.md and glossary.md") && strings.Contains(prompt, "README_RESULT") && strings.Contains(prompt, "GLOSSARY_RESULT") {
			return "NO_TOOL_NEEDED"
		}
		return "MISSING ORIGINAL REQUEST OR TOOL RESULT"
	}
	return continuityReply(prompt)
}

func continuityReply(prompt string) string {
	if strings.Contains(prompt, "temporary tool call regression") {
		return `CALL_TOOL: update_order({"order_id":"SO-17","memo":"temporary"})`
	}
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
			secondChatFollowup := append(append([]map[string]any{}, isolatedMessages...),
				map[string]any{"role": "assistant", "content": "first answer"},
				map[string]any{"role": "user", "content": "continue explicit chat"})
			resumedSecondChat, _ := chat("explicit-chat-b", secondChatFollowup, false, "", "")
			if resumedSecondChat != cacheCheck[1] {
				t.Errorf("second explicit chat did not retain its own binding: first=%+v followup=%+v", cacheCheck[1], resumedSecondChat)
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

			// Temporary sessions retain the pre-durability one-shot tool behavior:
			// they may return a tool call, but must not consult or change persistent state.
			const tempToolChat = "temp-owner-chat"
			const cacheSentinel = "temporary-tool-cache-sentinel"
			cacheMessages := []oaiMsg{{Role: "system", Content: "temporary cache system"}, {Role: "user", Content: "temporary tool call regression"}}
			s.convCache.Store("continuity-account", "gpt-6.1-sol", &cachedConversation{ConversationID: cacheSentinel, SessionID: "temporary-tool-cache-session", SystemPrompt: systemPromptHash(cacheMessages), MessageCount: 0})
			tempTenant := tenantFromRequest(tenantReq("continuity-key", "127.0.0.1", "temporary-tool-regression"))
			persistentBefore, ok := s.sessionResolver.GetSession(tempTenant, tempToolChat)
			if !ok {
				t.Fatal("persistent owner chat missing before temporary tool request")
			}
			beforeSessions := len(s.sessionResolver.ListSessions())
			s.userSessions.Put(tempTenant, "temporary-tool-user", "persistent-user-conversation", "persistent-user-session", "missing-account")
			s.sessions.upsert(conversation{ID: "temporary-tool-session-key", AccountID: "missing-account", ConversationID: "persistent-key-conversation", SessionID: "persistent-key-session"})
			for _, identityField := range []map[string]any{{"user": "temporary-tool-user"}, {"session_key": "temporary-tool-session-key"}} {
				body := map[string]any{
					"model": "gpt-6.1-sol", "messages": []map[string]any{{"role": "system", "content": "temporary cache system"}, {"role": "user", "content": "temporary tool call regression"}},
					"tools": tools, "tool_choice": "auto", "stream": stream,
					"metadata": map[string]any{"copilot_temp_session": true},
				}
				for key, value := range identityField {
					body[key] = value
				}
				tempToolPayload, _ := json.Marshal(body)
				fake.mu.Lock()
				beforeTempUpstream := len(fake.identities)
				fake.mu.Unlock()
				tempToolRequest := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(tempToolPayload)))
				tempToolRequest.Header.Set("Authorization", "Bearer continuity-key")
				tempToolRequest.Header.Set("User-Agent", "temporary-tool-regression")
				tempToolRequest.Header.Set(sessionHeaderName, tempToolChat)
				tempToolResponse := httptest.NewRecorder()
				s.openaiChat(tempToolResponse, tempToolRequest)
				if tempToolResponse.Code != http.StatusOK {
					t.Fatalf("temporary tool call %v status=%d, want 200; body=%s", identityField, tempToolResponse.Code, tempToolResponse.Body.String())
				}
				tempAssistant, _ := continuityClientResult(t, tempToolResponse, stream)
				if len(tempAssistant.ToolCalls) != 1 {
					t.Fatalf("temporary tool call was suppressed: assistant=%+v body=%s", tempAssistant, tempToolResponse.Body.String())
				}
				fake.mu.Lock()
				var tempIdentity continuityIdentity
				if len(fake.identities) > beforeTempUpstream {
					tempIdentity = fake.identities[beforeTempUpstream]
				}
				fake.mu.Unlock()
				if tempIdentity == (continuityIdentity{conversationID: persistentBefore.ConversationID, sessionID: persistentBefore.SessionID}) || tempIdentity.conversationID == cacheSentinel {
					t.Errorf("temporary tool planning reused persistent conversation/cache identity: temp=%+v persistent=%+v", tempIdentity, persistentBefore)
				}
			}
			persistentAfter, ok := s.sessionResolver.GetSession(tempTenant, tempToolChat)
			if !ok || persistentAfter.ConversationID != persistentBefore.ConversationID || persistentAfter.SessionID != persistentBefore.SessionID {
				t.Errorf("temporary tool call changed persistent chat binding: before=%+v after=%+v ok=%t", persistentBefore, persistentAfter, ok)
			}
			if got := len(s.sessionResolver.ListSessions()); got != beforeSessions {
				t.Errorf("temporary tool call changed persistent bindings: before=%d after=%d", beforeSessions, got)
			}
			if got := s.convCache.Lookup("continuity-account", "gpt-6.1-sol"); got == nil || got.ConversationID != cacheSentinel {
				t.Errorf("temporary tool call changed persistent conversation cache: got=%+v", got)
			}
		})
	}
}

func TestRouterPreservesOriginalRequestAcrossLocalToolResults(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "non_stream", true: "stream"}[stream], func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("M365_MASTER_KEY", "multi-file-continuity-test-key")
			t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
			t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
			t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(dir, "users.json"))
			t.Setenv("M365_USAGE_LOG", filepath.Join(dir, "usage.jsonl"))
			fake := newContinuityFake()
			fake.multiFileMode = true
			wsServer := httptest.NewTLSServer(http.HandlerFunc(fake.websocketHandler))
			defer wsServer.Close()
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
			if _, err := store.Upsert(auth.TokenSet{
				AccessToken: "synthetic-token", RefreshToken: "synthetic-refresh",
				ExpiresAt: time.Now().Add(time.Hour), HomeOID: "multi-file-account", TenantID: "multi-file-tenant",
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
			healthPingSeen["multi-file-account"] = time.Now()
			healthPingMu.Unlock()
			t.Cleanup(func() {
				healthPingMu.Lock()
				delete(healthPingSeen, "multi-file-account")
				healthPingMu.Unlock()
			})

			tools := []map[string]any{{"type": "function", "function": map[string]any{
				"name": "read_file", "parameters": map[string]any{
					"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}},
					"required": []string{"path"}, "additionalProperties": false,
				},
			}}}
			messages := []map[string]any{{"role": "user", "content": "Read README.md and GLOSSARY.md, then explain both in Traditional Chinese."}}
			var finalAnswer string
			var chatBindings []continuityIdentity
			var readPaths []string
			for round := 0; round < 3; round++ {
				payload, _ := json.Marshal(map[string]any{"model": "gpt-5.5", "messages": messages, "tools": tools, "tool_choice": "auto", "stream": stream})
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(payload)))
				r.Header.Set("Authorization", "Bearer multi-file-key")
				r.Header.Set("User-Agent", "multi-file-continuity-test")
				r.Header.Set(sessionHeaderName, "multi-file-chat")
				fake.mu.Lock()
				beforeRequests := len(fake.identities)
				fake.mu.Unlock()
				w := httptest.NewRecorder()
				s.openaiChat(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("round %d status=%d body=%s", round, w.Code, w.Body.String())
				}
				fake.mu.Lock()
				requestBindings := append([]continuityIdentity(nil), fake.identities[beforeRequests:]...)
				fake.mu.Unlock()
				chatBindings = append(chatBindings, requestBindings...)
				assistant, answer := continuityClientResult(t, w, stream)
				if len(assistant.ToolCalls) == 0 {
					finalAnswer = answer
					break
				}
				if len(assistant.ToolCalls) != 1 {
					t.Fatalf("round %d returned %d tool calls, want one: %+v", round, len(assistant.ToolCalls), assistant.ToolCalls)
				}
				messages = append(messages, map[string]any{"role": "assistant", "content": nil, "tool_calls": assistant.ToolCalls})
				call := assistant.ToolCalls[0]
				id, _ := call["id"].(string)
				fn, _ := call["function"].(map[string]any)
				args, _ := fn["arguments"].(string)
				var input struct {
					Path string `json:"path"`
				}
				if err := json.Unmarshal([]byte(args), &input); err != nil {
					t.Fatal(err)
				}
				readPaths = append(readPaths, input.Path)
				result := map[string]string{"README.md": "README_RESULT: project overview", "GLOSSARY.md": "GLOSSARY_RESULT: domain terminology"}[input.Path]
				if result == "" {
					t.Fatalf("unexpected local read target %q", input.Path)
				}
				messages = append(messages, map[string]any{"role": "tool", "tool_call_id": id, "content": result})
			}
			uniqueBindings := map[continuityIdentity]bool{}
			for _, binding := range chatBindings {
				uniqueBindings[binding] = true
			}
			if len(chatBindings) < 3 || len(uniqueBindings) != 1 {
				t.Fatalf("multi-file turns used %d upstream requests across %d bindings; final=%q tool_reads=%v", len(chatBindings), len(uniqueBindings), finalAnswer, readPaths)
			}
			if strings.Join(readPaths, ",") != "README.md,GLOSSARY.md" {
				t.Fatalf("local tool reads=%v, want README.md and GLOSSARY.md", readPaths)
			}
			if !strings.Contains(finalAnswer, "README.md") || !strings.Contains(finalAnswer, "GLOSSARY.md") || !strings.Contains(finalAnswer, "介紹") || strings.Contains(finalAnswer, "MISSING") || isNoToolNeededResponse(finalAnswer) {
				t.Fatalf("final answer did not use the original request and both local tool results: %q", finalAnswer)
			}

			messages = append(messages,
				map[string]any{"role": "assistant", "content": finalAnswer},
				map[string]any{"role": "user", "content": "啥，中文回答我把"},
			)
			payload, _ := json.Marshal(map[string]any{"model": "gpt-5.5", "messages": messages, "tools": tools, "tool_choice": "auto", "stream": stream})
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(payload)))
			r.Header.Set("Authorization", "Bearer multi-file-key")
			r.Header.Set("User-Agent", "multi-file-continuity-test")
			r.Header.Set(sessionHeaderName, "multi-file-chat")
			w := httptest.NewRecorder()
			s.openaiChat(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("language follow-up status=%d body=%s", w.Code, w.Body.String())
			}
			assistant, answer := continuityClientResult(t, w, stream)
			if len(assistant.ToolCalls) != 0 || !strings.Contains(answer, "中文回答") || isNoToolNeededResponse(answer) {
				t.Fatalf("language follow-up leaked router control or missed the user request: %q", answer)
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
