package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

type capturedContinuityCall struct {
	IsStreamHub     bool
	Path            string
	Agent           string
	ConversationID  string
	SawSubscribe    bool
	SubscribeAction string
	PromptText      string
	DisableMemory   bool
}

func newWorkIQContinuityHarness(t *testing.T, routerResponder func(prompt string) string, streamHubResponder func(prompt string) (text string, designerImageURL string)) (*Server, func() []capturedContinuityCall) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
	t.Setenv("M365_DATA_DIR", dir)

	var mu sync.Mutex
	var calls []capturedContinuityCall
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	const rs = "\x1e"

	wsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs)); err != nil {
			return
		}
		isSH := strings.Contains(r.URL.Path, "/StreamHub/")
		sawSub := false
		subAction := ""
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			for _, part := range strings.Split(string(frame), rs) {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				var msg struct {
					Type      int              `json:"type"`
					Target    string           `json:"target"`
					Arguments []map[string]any `json:"arguments"`
					Item      map[string]any   `json:"item"`
				}
				if json.Unmarshal([]byte(part), &msg) != nil {
					continue
				}
				if !isSH && msg.Target == "chat" && len(msg.Arguments) > 0 {
					arg := msg.Arguments[0]
					promptText := ""
					if mObj, ok := arg["message"].(map[string]any); ok {
						promptText, _ = mObj["text"].(string)
					}
					convID, _ := arg["conversationId"].(string)
					if convID == "" {
						convID = r.URL.Query().Get("ConversationId")
					}
					disableMem := false
					if opts, ok := arg["optionsSets"].([]any); ok {
						for _, o := range opts {
							if s, ok := o.(string); ok && strings.Contains(strings.ToLower(s), "nomemory") {
								disableMem = true
							}
						}
					}
					mu.Lock()
					calls = append(calls, capturedContinuityCall{
						IsStreamHub:    false,
						Path:           r.URL.Path,
						Agent:          r.URL.Query().Get("agent"),
						ConversationID: convID,
						PromptText:     promptText,
						DisableMemory:  disableMem,
					})
					mu.Unlock()

					replyText := routerResponder(promptText)
					updateObj := map[string]any{
						"type":   1,
						"target": "update",
						"arguments": []any{map[string]any{
							"messages": []any{map[string]any{"author": "bot", "text": replyText}},
						}},
					}
					compObj := map[string]any{
						"type": 2,
						"item": map[string]any{"result": map[string]any{"value": "Success", "message": replyText}},
					}
					uBytes, _ := json.Marshal(updateObj)
					cBytes, _ := json.Marshal(compObj)
					_ = conn.WriteMessage(websocket.TextMessage, []byte(string(uBytes)+rs+string(cBytes)+rs+`{"type":3}`+rs))
					return
				}
				if isSH && msg.Type == 2 && msg.Item != nil {
					if msg.Item["type"] == "subscribe" {
						sawSub = true
						subAction, _ = msg.Item["action"].(string)
					}
					if msg.Item["type"] == "chat_request" {
						csr, _ := msg.Item["chatStreamRequest"].(map[string]any)
						promptText := ""
						if mObj, ok := csr["message"].(map[string]any); ok {
							promptText, _ = mObj["text"].(string)
						}
						convID, _ := csr["conversationId"].(string)
						if convID == "" {
							convID = r.URL.Query().Get("ConversationId")
						}
						disableMem := false
						if opts, ok := csr["optionsSets"].([]any); ok {
							for _, o := range opts {
								if s, ok := o.(string); ok && strings.Contains(strings.ToLower(s), "nomemory") {
									disableMem = true
								}
							}
						}
						mu.Lock()
						calls = append(calls, capturedContinuityCall{
							IsStreamHub:     true,
							Path:            r.URL.Path,
							Agent:           r.URL.Query().Get("agent"),
							ConversationID:  convID,
							SawSubscribe:    sawSub,
							SubscribeAction: subAction,
							PromptText:      promptText,
							DisableMemory:   disableMem,
						})
						mu.Unlock()

						replyText, imgURL := streamHubResponder(promptText)
						var frames []string
						if imgURL != "" {
							frames = append(frames, fmt.Sprintf(`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"img-1","author":"bot","messageType":"GenerateGraphicArt","contentOrigin":"ImageGeneration","text":%q,"adaptiveCards":[{"type":"AdaptiveCard","body":[{"type":"Image","url":%q}]}]}]}}}`, replyText, imgURL))
						} else {
							frames = append(frames, fmt.Sprintf(`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"m1","author":"bot","messageType":"Chat","text":%q}]}}}`, replyText))
							frames = append(frames, fmt.Sprintf(`{"type":2,"invocationId":"1","item":{"type":"chat_response","chatResponse":{"result":{"value":"Success"},"messages":[{"messageId":"m1","author":"bot","messageType":"Chat","text":%q}]}}}`, replyText))
						}
						frames = append(frames, `{"type":2,"invocationId":"1","item":{"type":"request_end","outcome":{"category":"Success"}}}`)
						_ = conn.WriteMessage(websocket.TextMessage, []byte(strings.Join(frames, rs)+rs))
						return
					}
				}
			}
		}
	}))
	t.Cleanup(wsServer.Close)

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
		AccessToken:  "workiq-tok",
		RefreshToken: "workiq-ref",
		ExpiresAt:    time.Now().Add(time.Hour),
		HomeOID:      "workiq-cont-oid",
		TenantID:     "workiq-cont-tid",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultRuntimeSettings()
	cfg.LicenseType = "Premium"
	cfg.Scenario = "OfficeWebIncludedCopilot"
	cfg.EnableWorkIQ = true
	cfg.ToolPlanningMode = "router"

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
	return s, func() []capturedContinuityCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedContinuityCall(nil), calls...)
	}
}

func parseStreamChatEvents(t *testing.T, body string) (text string, toolCalls []map[string]any, m365 map[string]any) {
	t.Helper()
	var sb strings.Builder
	byIndex := map[int]map[string]any{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if m, ok := chunk["m365"].(map[string]any); ok {
			m365 = m
		}
		choices, _ := chunk["choices"].([]any)
		for _, rawC := range choices {
			cm, _ := rawC.(map[string]any)
			delta, _ := cm["delta"].(map[string]any)
			if s, ok := delta["content"].(string); ok {
				sb.WriteString(s)
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for _, rawTC := range tcs {
					tcm, _ := rawTC.(map[string]any)
					idx := int(0)
					if f, ok := tcm["index"].(float64); ok {
						idx = int(f)
					}
					cur := byIndex[idx]
					if cur == nil {
						cur = map[string]any{"type": "function", "function": map[string]any{"name": "", "arguments": ""}}
						byIndex[idx] = cur
					}
					if id, ok := tcm["id"].(string); ok && id != "" {
						cur["id"] = id
					}
					if fn, ok := tcm["function"].(map[string]any); ok {
						curFn := cur["function"].(map[string]any)
						if n, ok := fn["name"].(string); ok {
							curFn["name"] = curFn["name"].(string) + n
						}
						if a, ok := fn["arguments"].(string); ok {
							curFn["arguments"] = curFn["arguments"].(string) + a
						}
					}
				}
			}
		}
	}
	for i := 0; i < len(byIndex); i++ {
		if tc, ok := byIndex[i]; ok {
			toolCalls = append(toolCalls, tc)
		}
	}
	return sb.String(), toolCalls, m365
}

func makeChatReq(t *testing.T, messages []oaiMsg, stream bool) *http.Request {
	t.Helper()
	payload := map[string]any{
		"model":    "copilot-365/auto",
		"stream":   stream,
		"messages": messages,
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "read_file",
				"description": "Read a local file",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"path": map[string]any{"type": "string"}},
					"required":   []string{"path"},
				},
			},
		}},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/chat/completions", bytes.NewReader(b))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("User-Agent", "pi-e2e-agent")
	req.Header.Set("Authorization", "Bearer test-tenant-key")
	return req
}

func TestWorkIQSessionContinuityEstablishedConversationAcrossTools(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	s, getCalls := newWorkIQContinuityHarness(t,
		func(prompt string) string {
			if strings.Contains(prompt, "Read local README.md") && !strings.Contains(prompt, "README_CONTENT_OK") {
				return `{"calls":[{"name":"read_file","arguments":{"path":"README.md"}}]}`
			}
			return `{"calls":[]}`
		},
		func(prompt string) (string, string) {
			if strings.Contains(prompt, "Follow up on Outlook") {
				return "Follow-up Outlook summary in same conversation", ""
			}
			if strings.Contains(prompt, "README_CONTENT_OK") {
				return "Combined Teams + README summary", ""
			}
			return "Teams standup summary", ""
		},
	)

	// Turn 1: StreamHub Work IQ answer (no tool call) -> creates C_work
	msgs := []oaiMsg{
		{Role: "system", Content: "You are a helpful coding assistant."},
		{Role: "user", Content: "Check my Teams standup"},
	}
	w1 := httptest.NewRecorder()
	s.openaiChat(w1, makeChatReq(t, msgs, true))
	if w1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", w1.Code, w1.Body.String())
	}
	txt1, _, m1 := parseStreamChatEvents(t, w1.Body.String())
	if txt1 != "Teams standup summary" {
		t.Fatalf("turn 1 text=%q", txt1)
	}
	workConvID, _ := m1["conversationId"].(string)
	if workConvID == "" {
		t.Fatalf("turn 1 missing conversationId: %+v", m1)
	}

	// Turn 2: Local tool call via ephemeral agent=web router -> MUST preserve workConvID
	msgs = append(msgs,
		oaiMsg{Role: "assistant", Content: txt1},
		oaiMsg{Role: "user", Content: "Read local README.md and combine with Teams"},
	)
	w2 := httptest.NewRecorder()
	s.openaiChat(w2, makeChatReq(t, msgs, true))
	if w2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", w2.Code, w2.Body.String())
	}
	_, tcs2, m2 := parseStreamChatEvents(t, w2.Body.String())
	if len(tcs2) != 1 {
		t.Fatalf("turn 2 expected 1 tool call, got %+v body=%s", tcs2, w2.Body.String())
	}
	if got := m2["conversationId"]; got != workConvID {
		t.Fatalf("turn 2 tool response leaked ephemeral router conversationId=%v, want preserved %q", got, workConvID)
	}

	// Turn 3: Tool output -> StreamHub answer MUST reuse workConvID with action="subscribe"
	callID, _ := tcs2[0]["id"].(string)
	msgs = append(msgs,
		oaiMsg{Role: "assistant", ToolCalls: tcs2},
		oaiMsg{Role: "tool", ToolCallID: callID, Name: "read_file", Content: "README_CONTENT_OK"},
	)
	w3 := httptest.NewRecorder()
	s.openaiChat(w3, makeChatReq(t, msgs, true))
	if w3.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d body=%s", w3.Code, w3.Body.String())
	}
	txt3, _, m3 := parseStreamChatEvents(t, w3.Body.String())
	if txt3 != "Combined Teams + README summary" {
		t.Fatalf("turn 3 text=%q", txt3)
	}
	if got := m3["conversationId"]; got != workConvID {
		t.Fatalf("turn 3 conversationId=%v, want %q", got, workConvID)
	}

	// Turn 4: Follow-up Work IQ turn after tool history -> MUST STILL reuse workConvID!
	msgs = append(msgs,
		oaiMsg{Role: "assistant", Content: txt3},
		oaiMsg{Role: "user", Content: "Follow up on Outlook emails"},
	)
	w4 := httptest.NewRecorder()
	s.openaiChat(w4, makeChatReq(t, msgs, true))
	if w4.Code != http.StatusOK {
		t.Fatalf("turn 4 status=%d body=%s", w4.Code, w4.Body.String())
	}
	txt4, _, m4 := parseStreamChatEvents(t, w4.Body.String())
	if txt4 != "Follow-up Outlook summary in same conversation" {
		t.Fatalf("turn 4 text=%q", txt4)
	}
	if got := m4["conversationId"]; got != workConvID {
		t.Fatalf("turn 4 conversationId=%v, want %q", got, workConvID)
	}

	// Verify exact upstream call sequence: 3 StreamHub calls all share workConvID (create -> subscribe -> subscribe)
	// and all router calls stay isolated on Chathub agent=web with a different conversationId.
	var shCalls, routerCalls []capturedContinuityCall
	for _, c := range getCalls() {
		if c.IsStreamHub {
			shCalls = append(shCalls, c)
		} else {
			routerCalls = append(routerCalls, c)
		}
	}
	if len(shCalls) != 3 {
		t.Fatalf("expected 3 StreamHub calls, got %d: %+v", len(shCalls), shCalls)
	}
	if !shCalls[0].SawSubscribe || shCalls[0].SubscribeAction != "create" || shCalls[0].ConversationID != workConvID {
		t.Fatalf("StreamHub call 0 = %+v, want subscribe action=create conv=%s", shCalls[0], workConvID)
	}
	for i := 1; i < len(shCalls); i++ {
		if !shCalls[i].SawSubscribe || shCalls[i].SubscribeAction != "" || shCalls[i].ConversationID != workConvID {
			t.Fatalf("StreamHub call %d = %+v, want existing-conv subscribe (action=\"\") conv=%s", i, shCalls[i], workConvID)
		}
	}
	for i, rc := range routerCalls {
		if rc.Agent != "web" || rc.ConversationID == workConvID {
			t.Fatalf("router call %d polluted Work IQ conversation: %+v", i, rc)
		}
	}
}

func TestWorkIQSessionContinuityTurn1ToolCallUpgradesInPlace(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	s, getCalls := newWorkIQContinuityHarness(t,
		func(prompt string) string {
			if strings.Contains(prompt, "Read package.json first") && !strings.Contains(prompt, "PKG_JSON_OK") {
				return `{"calls":[{"name":"read_file","arguments":{"path":"package.json"}}]}`
			}
			if strings.Contains(prompt, "Now read go.mod") && !strings.Contains(prompt, "GO_MOD_OK") {
				return `{"calls":[{"name":"read_file","arguments":{"path":"go.mod"}}]}`
			}
			return `{"calls":[]}`
		},
		func(prompt string) (string, string) {
			if strings.Contains(prompt, "GO_MOD_OK") {
				return "Analyzed go.mod in same Work IQ session", ""
			}
			return "Analyzed package.json", ""
		},
	)

	// Turn 1: Local tool call BEFORE any StreamHub Work IQ conversation exists
	msgs := []oaiMsg{
		{Role: "system", Content: "You are a helpful coding assistant."},
		{Role: "user", Content: "Read package.json first"},
	}
	w1 := httptest.NewRecorder()
	s.openaiChat(w1, makeChatReq(t, msgs, true))
	if w1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", w1.Code, w1.Body.String())
	}
	_, tcs1, _ := parseStreamChatEvents(t, w1.Body.String())
	if len(tcs1) != 1 {
		t.Fatalf("turn 1 expected 1 tool call, got %+v", tcs1)
	}
	if sessions := s.sessionResolver.ListSessions(); len(sessions) != 1 || !sessions[0].PendingWorkIQCreate {
		t.Fatalf("expected 1 pendingWorkIQCreate session after Turn 1, got %+v", sessions)
	}

	// Turn 2: Tool output -> first StreamHub answer creates C_work and upgrades binding in place
	callID1, _ := tcs1[0]["id"].(string)
	msgs = append(msgs,
		oaiMsg{Role: "assistant", ToolCalls: tcs1},
		oaiMsg{Role: "tool", ToolCallID: callID1, Name: "read_file", Content: "PKG_JSON_OK"},
	)
	w2 := httptest.NewRecorder()
	s.openaiChat(w2, makeChatReq(t, msgs, true))
	if w2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", w2.Code, w2.Body.String())
	}
	txt2, _, m2 := parseStreamChatEvents(t, w2.Body.String())
	workConvID, _ := m2["conversationId"].(string)
	if txt2 != "Analyzed package.json" || workConvID == "" {
		t.Fatalf("turn 2 text=%q m365=%+v", txt2, m2)
	}
	if sessions := s.sessionResolver.ListSessions(); len(sessions) != 1 || sessions[0].PendingWorkIQCreate || sessions[0].ConversationID != workConvID {
		t.Fatalf("expected 1 upgraded session with PendingWorkIQCreate=false conv=%s, got %+v", workConvID, sessions)
	}

	// Turn 3: Another local tool call -> keeps workConvID
	msgs = append(msgs,
		oaiMsg{Role: "assistant", Content: txt2},
		oaiMsg{Role: "user", Content: "Now read go.mod"},
	)
	w3 := httptest.NewRecorder()
	s.openaiChat(w3, makeChatReq(t, msgs, true))
	if w3.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d body=%s", w3.Code, w3.Body.String())
	}
	_, tcs3, m3 := parseStreamChatEvents(t, w3.Body.String())
	if len(tcs3) != 1 || m3["conversationId"] != workConvID {
		t.Fatalf("turn 3 toolCalls=%+v m365=%+v want conv=%s", tcs3, m3, workConvID)
	}

	// Turn 4: Tool output -> StreamHub subscribes to workConvID!
	callID3, _ := tcs3[0]["id"].(string)
	msgs = append(msgs,
		oaiMsg{Role: "assistant", ToolCalls: tcs3},
		oaiMsg{Role: "tool", ToolCallID: callID3, Name: "read_file", Content: "GO_MOD_OK"},
	)
	w4 := httptest.NewRecorder()
	s.openaiChat(w4, makeChatReq(t, msgs, true))
	if w4.Code != http.StatusOK {
		t.Fatalf("turn 4 status=%d body=%s", w4.Code, w4.Body.String())
	}
	txt4, _, m4 := parseStreamChatEvents(t, w4.Body.String())
	if txt4 != "Analyzed go.mod in same Work IQ session" || m4["conversationId"] != workConvID {
		t.Fatalf("turn 4 text=%q m365=%+v want conv=%s", txt4, m4, workConvID)
	}

	var shCalls []capturedContinuityCall
	for _, c := range getCalls() {
		if c.IsStreamHub {
			shCalls = append(shCalls, c)
		}
	}
	if len(shCalls) != 2 {
		t.Fatalf("expected 2 StreamHub calls (Turn 2 create + Turn 4 subscribe), got %d: %+v", len(shCalls), shCalls)
	}
	if !shCalls[0].SawSubscribe || shCalls[0].SubscribeAction != "create" || shCalls[0].ConversationID != workConvID {
		t.Fatalf("shCalls[0]=%+v, want create %s", shCalls[0], workConvID)
	}
	if !shCalls[1].SawSubscribe || shCalls[1].SubscribeAction != "" || shCalls[1].ConversationID != workConvID {
		t.Fatalf("shCalls[1]=%+v, want existing-conv subscribe (action=\"\") %s", shCalls[1], workConvID)
	}
}

func TestWorkIQSessionContinuityResponsesStreamPath(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	s, getCalls := newWorkIQContinuityHarness(t,
		func(prompt string) string {
			if strings.Contains(prompt, "Read local file") && !strings.Contains(prompt, "LOCAL_DATA_99") {
				return `{"calls":[{"name":"read_file","arguments":{"path":"notes.txt"}}]}`
			}
			return `{"calls":[]}`
		},
		func(prompt string) (string, string) {
			if strings.Contains(prompt, "LOCAL_DATA_99") {
				return "Combined Work IQ and notes.txt", ""
			}
			return "Initial Work IQ answer", ""
		},
	)

	sendResp := func(payload map[string]any) (respID string, callID string, convID string) {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/responses", bytes.NewReader(b))
		req.RemoteAddr = "127.0.0.1:54322"
		req.Header.Set("User-Agent", "pi-responses-agent")
		req.Header.Set("Authorization", "Bearer resp-tenant-key")
		rr := httptest.NewRecorder()
		s.responses(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("responses status=%d body=%s", rr.Code, rr.Body.String())
		}
		for _, line := range strings.Split(rr.Body.String(), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev map[string]any
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
				continue
			}
			if ev["type"] == "response.completed" {
				respObj, _ := ev["response"].(map[string]any)
				respID, _ = respObj["id"].(string)
				if m365, ok := respObj["m365"].(map[string]any); ok {
					convID, _ = m365["conversationId"].(string)
				}
				if out, ok := respObj["output"].([]any); ok {
					for _, rawItem := range out {
						item, _ := rawItem.(map[string]any)
						if item["type"] == "function_call" {
							callID, _ = item["call_id"].(string)
						}
					}
				}
			}
		}
		return respID, callID, convID
	}

	tools := []any{map[string]any{
		"type":        "function",
		"name":        "read_file",
		"description": "Read a local file",
		"parameters":  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
	}}

	// Turn 1: Work IQ answer via /v1/responses
	r1, _, _ := sendResp(map[string]any{
		"model":        "copilot-365/auto",
		"instructions": "Coding assistant",
		"input":        "Check Teams messages",
		"stream":       true,
		"tools":        tools,
	})
	if r1 == "" {
		t.Fatal("turn 1 responses missing id")
	}

	// Turn 2: Tool call via previous_response_id
	r2, callID, _ := sendResp(map[string]any{
		"model":                "copilot-365/auto",
		"previous_response_id": r1,
		"input":                "Read local file notes.txt",
		"stream":               true,
		"tools":                tools,
	})
	if r2 == "" || callID == "" {
		t.Fatalf("turn 2 responses missing id/callID: r2=%q callID=%q", r2, callID)
	}

	// Turn 3: function_call_output -> StreamHub answer MUST reuse the Turn-1 StreamHub conversation
	r3, _, _ := sendResp(map[string]any{
		"model":                "copilot-365/auto",
		"previous_response_id": r2,
		"input":                []any{map[string]any{"type": "function_call_output", "call_id": callID, "output": "LOCAL_DATA_99"}},
		"stream":               true,
		"tools":                tools,
	})
	if r3 == "" {
		t.Fatal("turn 3 responses missing id")
	}

	var shCalls []capturedContinuityCall
	for _, c := range getCalls() {
		if c.IsStreamHub {
			shCalls = append(shCalls, c)
		}
	}
	if len(shCalls) != 2 {
		t.Fatalf("expected 2 StreamHub calls, got %d: %+v", len(shCalls), shCalls)
	}
	if !shCalls[0].SawSubscribe || shCalls[0].SubscribeAction != "create" || !shCalls[1].SawSubscribe || shCalls[1].SubscribeAction != "" || shCalls[0].ConversationID != shCalls[1].ConversationID {
		t.Fatalf("Responses StreamHub calls broke single-session continuity: %+v", shCalls)
	}
}

func TestWorkIQSessionContinuityUnconfirmedToolOutcomeAndImageIsolation(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	designerURL := "https://designerapp.officeapps.live.com/designerapp/document.ashx?path=/test/isolated.png"
	s, getCalls := newWorkIQContinuityHarness(t,
		func(prompt string) string {
			if strings.Contains(prompt, "Trigger tool") {
				return `{"calls":[{"name":"read_file","arguments":{"path":"secret.txt"}}]}`
			}
			return `{"calls":[]}`
		},
		func(prompt string) (string, string) {
			if strings.Contains(prompt, "Generate an image.") {
				return "", designerURL
			}
			return "Work IQ reply", ""
		},
	)

	origClient := imageDownloadHTTPClient
	origToken := designerAccessTokenOverride
	t.Cleanup(func() {
		imageDownloadHTTPClient = origClient
		designerAccessTokenOverride = origToken
	})
	designerAccessTokenOverride = func(acc auth.AccountToken) (string, error) { return "designer-tok", nil }
	imageDownloadHTTPClient = func() *http.Client {
		return &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/png"}},
					Body:       io.NopCloser(bytes.NewReader(testMinimalPNG)),
				}, nil
			}),
		}
	}

	// Part 1: Interleaved /v1/images/generations does NOT overwrite active Work IQ chat conversation
	msgs := []oaiMsg{
		{Role: "system", Content: "Assistant"},
		{Role: "user", Content: "Start Work IQ session"},
	}
	w1 := httptest.NewRecorder()
	s.openaiChat(w1, makeChatReq(t, msgs, true))
	if w1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", w1.Code, w1.Body.String())
	}
	txt1, _, m1 := parseStreamChatEvents(t, w1.Body.String())
	workConvID, _ := m1["conversationId"].(string)

	// Call standalone /v1/images/generations
	imgReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/images/generations", strings.NewReader(`{"model":"flux-4","prompt":"blue icon","size":"1024x1024","response_format":"b64_json"}`))
	imgReq.Header.Set("Authorization", "Bearer test-tenant-key")
	wImg := httptest.NewRecorder()
	s.imageGenerations(wImg, imgReq)
	if wImg.Code != http.StatusOK {
		t.Fatalf("imageGenerations status=%d body=%s", wImg.Code, wImg.Body.String())
	}

	// Next chat turn MUST still subscribe to workConvID
	msgs = append(msgs,
		oaiMsg{Role: "assistant", Content: txt1},
		oaiMsg{Role: "user", Content: "Continue after image generation"},
	)
	w2 := httptest.NewRecorder()
	s.openaiChat(w2, makeChatReq(t, msgs, true))
	if w2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", w2.Code, w2.Body.String())
	}
	txt2, _, m2 := parseStreamChatEvents(t, w2.Body.String())
	if m2["conversationId"] != workConvID {
		t.Fatalf("after /v1/images/generations chat conversationId=%v, want %q", m2["conversationId"], workConvID)
	}

	// Part 2: Trigger a pending tool call, then send a turn missing the tool output -> MUST reject
	msgs = append(msgs,
		oaiMsg{Role: "assistant", Content: txt2},
		oaiMsg{Role: "user", Content: "Trigger tool now"},
	)
	w3 := httptest.NewRecorder()
	s.openaiChat(w3, makeChatReq(t, msgs, true))
	if w3.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d body=%s", w3.Code, w3.Body.String())
	}
	_, tcs3, _ := parseStreamChatEvents(t, w3.Body.String())
	if len(tcs3) != 1 {
		t.Fatalf("expected 1 pending tool call, got %+v", tcs3)
	}

	callsBeforeBad := len(getCalls())
	badMsgs := append(cloneMessages(msgs),
		oaiMsg{Role: "assistant", ToolCalls: tcs3},
		oaiMsg{Role: "user", Content: "Skip the tool output and answer anyway"},
	)
	wBad := httptest.NewRecorder()
	s.openaiChat(wBad, makeChatReq(t, badMsgs, true))
	if wBad.Code != http.StatusConflict {
		t.Fatalf("missing tool output status=%d body=%s, want 409", wBad.Code, wBad.Body.String())
	}
	if len(getCalls()) != callsBeforeBad {
		t.Fatalf("unconfirmed tool outcome must fail before calling upstream; calls grew from %d to %d", callsBeforeBad, len(getCalls()))
	}
}
