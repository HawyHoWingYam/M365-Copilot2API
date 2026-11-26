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
	"sync"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"

	"github.com/gorilla/websocket"
)

type responsesRouterIdentity struct {
	conversationID string
	sessionID      string
}

type responsesRouterFake struct {
	mu          sync.Mutex
	identities  []responsesRouterIdentity
	created     map[string]bool
	routerCalls int
}

func (f *responsesRouterFake) websocketHandler(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	identity := responsesRouterIdentity{
		conversationID: r.URL.Query().Get("ConversationId"),
		sessionID:      r.URL.Query().Get("X-SessionId"),
	}
	f.mu.Lock()
	f.identities = append(f.identities, identity)
	f.created[identity.conversationID] = true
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
			reply := "Final answer: all three tool results were continued."
			if strings.Contains(text, "You are a tool selection assistant") {
				f.mu.Lock()
				f.routerCalls++
				round := f.routerCalls
				f.mu.Unlock()
				switch round {
				case 1:
					reply = `CALL_TOOL: read_alpha({"path":"alpha"})`
				case 2:
					reply = `CALL_TOOL: read_beta({"path":"beta"})`
				case 3:
					reply = `CALL_TOOL: read_gamma({"path":"gamma"})`
				default:
					reply = "NO_TOOL_NEEDED"
				}
			}
			completion := map[string]any{"type": 2, "item": map[string]any{"result": map[string]any{"value": "Success", "message": reply}}}
			encoded, _ := json.Marshal(completion)
			if err := conn.WriteMessage(websocket.TextMessage, append(append(encoded, 0x1e), []byte(`{"type":3}`+"\x1e")...)); err != nil {
				return
			}
			return
		}
	}
}

func TestToolCallEqualNormalizesOnlyValidJSONArguments(t *testing.T) {
	call := func(arguments string) map[string]any {
		return map[string]any{"function": map[string]any{"name": "read_file", "arguments": arguments}}
	}
	if !toolCallEqual(call(`{"path":"README.md","limit":10}`), call(`{ "limit" : 10, "path" : "README.md" }`)) {
		t.Fatal("equivalent JSON arguments should match despite formatting and key order")
	}
	if toolCallEqual(call("not-json"), call(" not-json ")) {
		t.Fatal("non-JSON arguments must remain byte-exact")
	}
	if toolCallEqual(call(`{"number":9007199254740992}`), call(`{"number":9007199254740993}`)) {
		t.Fatal("distinct large JSON numbers must not collapse during canonicalization")
	}
	if !toolCallEqual(call(`{"number":1e2}`), call(`{"number":100}`)) {
		t.Fatal("equivalent numeric spellings should match")
	}
	if !toolCallEqual(call(`{"nested":{"values":[1e2]}}`), call(`{ "nested" : { "values" : [100] } }`)) {
		t.Fatal("equivalent nested numeric spellings should match")
	}
	hugeExponent := "1" + strings.Repeat("0", 1000)
	oneLessHugeExponent := strings.Repeat("9", 1000)
	if !toolCallEqual(call(`{"number":1e`+hugeExponent+`}`), call(`{"number":10e`+oneLessHugeExponent+`}`)) {
		t.Fatal("large exponents should compare without expanding powers of ten")
	}
	if toolCallEqual(call(`{"value":1,"value":2}`), call(`{"value":2}`)) {
		t.Fatal("duplicate object keys must not be canonicalized as equivalent")
	}
	if toolCallEqual(call(`{"text":"\ud800","value":1}`), call(`{ "value" : 1, "text" : "\ud801" }`)) {
		t.Fatal("unpaired escaped surrogates must not be normalized")
	}
	largePayload := strings.Repeat("x", 64<<10)
	largeArguments := `{"payload":"` + largePayload + `"}`
	if toolCallEqual(call(largeArguments), call(`{ "payload" : "`+largePayload+`" }`)) {
		t.Fatal("oversized reformatted arguments must not be normalized")
	}
	if !toolCallEqual(call(largeArguments), call(largeArguments)) {
		t.Fatal("oversized exact arguments should retain the byte-exact fast path")
	}
}

func TestCanonicalToolArgumentsUsesExactJSONNumbers(t *testing.T) {
	ledger := agentLedger{Completed: []toolEvidence{{
		Name:      "read_file",
		Arguments: `{"nested":{"number":1e2}}`,
	}}}
	if !ledger.hasCompleted("read_file", `{ "nested" : { "number" : 100 } }`) {
		t.Fatal("completed-call filtering should treat equivalent numeric spellings as equal")
	}
	if ledger.hasCompleted("read_file", `{"nested":{"number":9007199254740993}}`) {
		t.Fatal("completed-call filtering must not collapse distinct large integers")
	}
}

func TestResponsesToolReplayKeepsRouterConversationWithoutPreviousResponseID(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("M365_MASTER_KEY", "responses-continuity-test-key")
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
	t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(dir, "users.json"))
	t.Setenv("M365_USAGE_LOG", filepath.Join(dir, "usage.jsonl"))
	fake := &responsesRouterFake{created: map[string]bool{}}
	wsServer := httptest.NewTLSServer(http.HandlerFunc(fake.websocketHandler))
	defer wsServer.Close()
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
	if _, err := store.Upsert(auth.TokenSet{
		AccessToken: "synthetic-token", RefreshToken: "synthetic-refresh",
		ExpiresAt: time.Now().Add(time.Hour), HomeOID: "responses-account", TenantID: "responses-tenant",
	}); err != nil {
		t.Fatal(err)
	}
	settings := defaultRuntimeSettings()
	settings.ToolPlanningMode = "router"
	s := &Server{
		tokens: store, accountPool: newAccountHealth(), accountConcurrency: newAccountConcurrency(),
		chat:     &chathub.Client{HTTPHeader: make(http.Header), Dialer: dialer},
		sessions: openSessionStore(), userSessions: openUserSessionStore(30 * time.Minute),
		sessionResolver: openSessionResolver(), conversationManager: openConversationManager(),
		settings: &settingsStore{v: settings}, convCache: newConversationCache(), contextAffinity: newContextAffinity(),
		usage: &usageLog{Path: filepath.Join(dir, "usage.jsonl"), persist: &persistStore{flush: func() error { return nil }}},
	}
	healthPingMu.Lock()
	healthPingSeen["responses-account"] = time.Now()
	healthPingMu.Unlock()
	t.Cleanup(func() {
		healthPingMu.Lock()
		delete(healthPingSeen, "responses-account")
		healthPingMu.Unlock()
	})

	tools := []any{
		map[string]any{"type": "function", "name": "read_alpha", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
		map[string]any{"type": "function", "name": "read_beta", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
		map[string]any{"type": "function", "name": "read_gamma", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
	}
	input := []any{map[string]any{"type": "message", "role": "user", "content": "Read alpha, beta, and gamma, then summarize the results."}}
	var final string
	for round := 1; round <= 4; round++ {
		body := map[string]any{
			"model": "gpt-5.5", "instructions": "Responses continuity fixture", "input": input,
			"tools": tools, "tool_choice": "auto", "stream": true,
		}
		encoded, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(encoded)))
		r.Header.Set("Authorization", "Bearer responses-continuity-key")
		r.Header.Set("User-Agent", "Pi-Responses-test")
		r.RemoteAddr = "203.0.113.44:12345"
		w := httptest.NewRecorder()
		s.responses(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("round %d status=%d body=%s", round, w.Code, w.Body.String())
		}
		response, _ := responseTestResult(t, w, true)
		if response["status"] != "completed" {
			t.Fatalf("round %d did not complete: %s", round, w.Body.String())
		}
		output, _ := response["output"].([]any)
		if len(output) == 0 {
			t.Fatalf("round %d returned no output: %s", round, w.Body.String())
		}
		item, _ := output[0].(map[string]any)
		if item["type"] == "function_call" {
			input = append(input, item)
			callID, _ := item["call_id"].(string)
			toolName, _ := item["name"].(string)
			toolResult := map[string]string{
				"read_alpha": "RESULT_ALPHA", "read_beta": "RESULT_BETA", "read_gamma": "RESULT_GAMMA",
			}[toolName]
			input = append(input, map[string]any{"type": "function_call_output", "call_id": callID, "output": toolResult})
			if round == 3 {
				// Pi-style history reserialization may preserve JSON meaning while changing
				// insignificant whitespace. The result is already confirmed in this chat.
				for _, raw := range input {
					historical, _ := raw.(map[string]any)
					if historical["type"] == "function_call" {
						historical["arguments"] = `{ "path" : "alpha" }`
						break
					}
				}
			}
		} else {
			content, _ := item["content"].([]any)
			if len(content) > 0 {
				text, _ := content[0].(map[string]any)
				final, _ = text["text"].(string)
			}
		}
	}
	if !strings.Contains(final, "all three tool results were continued") {
		t.Fatalf("final answer missing after tool replay: %q", final)
	}
	fake.mu.Lock()
	identities := append([]responsesRouterIdentity(nil), fake.identities...)
	created := len(fake.created)
	routerCalls := fake.routerCalls
	fake.mu.Unlock()
	unique := map[responsesRouterIdentity]bool{}
	for _, identity := range identities {
		unique[identity] = true
	}
	if len(identities) == 0 || len(unique) != 1 || created != 1 {
		t.Fatalf("Responses tool rounds split upstream conversations: requests=%d unique_bindings=%d created=%d identities=%v", len(identities), len(unique), created, identities)
	}
	if routerCalls != 4 {
		t.Fatalf("router calls=%d, want 4 (three tools and final continuation)", routerCalls)
	}
	bindings := s.sessionResolver.ListSessions()
	if len(bindings) != 1 || len(bindings[0].PendingToolCalls) != 0 || bindings[0].ConversationID != identities[0].conversationID {
		t.Fatalf("continuation did not resolve completed pending tools on the original chat: %+v", bindings)
	}
}
