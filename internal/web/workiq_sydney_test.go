package web

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"

	"github.com/gorilla/websocket"
)

type capturedSydneyCall struct {
	Path              string
	ConversationID    string
	SubscribeAction   string
	Agent             string
	LicenseType       string
	Scenario          string
	Tone              string
	ProductThreadType string
	OptionsSets       []string
}

func newSydneyWorkIQTestHarness(t *testing.T, enableWorkIQ bool) (*Server, func() []capturedSydneyCall) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))

	var mu sync.Mutex
	var calls []capturedSydneyCall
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
		subAction := ""
		recordArg := func(arg map[string]any) {
			q := r.URL.Query()
			optsRaw, _ := arg["optionsSets"].([]any)
			opts := make([]string, 0, len(optsRaw))
			for _, v := range optsRaw {
				if s, ok := v.(string); ok {
					opts = append(opts, s)
				}
			}
			tone, _ := arg["tone"].(string)
			ptt, _ := arg["productThreadType"].(string)
			mu.Lock()
			calls = append(calls, capturedSydneyCall{
				Path:              r.URL.Path,
				ConversationID:    q.Get("ConversationId"),
				SubscribeAction:   subAction,
				Agent:             q.Get("agent"),
				LicenseType:       q.Get("licenseType"),
				Scenario:          q.Get("scenario"),
				Tone:              tone,
				ProductThreadType: ptt,
				OptionsSets:       opts,
			})
			mu.Unlock()
		}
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
					recordArg(msg.Arguments[0])
					replyText := "Grounded Work IQ reply"
					if mObj, ok := msg.Arguments[0]["message"].(map[string]any); ok {
						if txt, _ := mObj["text"].(string); strings.Contains(txt, "NO_TOOL_NEEDED") {
							replyText = "NO_TOOL_NEEDED"
						}
					}
					updateFrame := `{"type":1,"target":"update","arguments":[{"references":{"ref1":{"targetLink":"https://teams.microsoft.com/l/message/1","title":"Teams standup","snippet":"Latest standup update","providerDisplayName":"Teams"}},"messages":[{"author":"bot","text":"` + replyText + `"}]}]}` + rs
					completionFrame := `{"type":2,"item":{"result":{"value":"Success","message":"` + replyText + `"}}}` + rs + `{"type":3}` + rs
					_ = conn.WriteMessage(websocket.TextMessage, []byte(updateFrame+completionFrame))
					return
				}
				if isSH && msg.Type == 2 && msg.Item != nil {
					if msg.Item["type"] == "subscribe" {
						subAction, _ = msg.Item["action"].(string)
					}
					if msg.Item["type"] == "chat_request" {
						csr, _ := msg.Item["chatStreamRequest"].(map[string]any)
						recordArg(csr)
						respFrames := `{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"references":{"ref1":{"targetLink":"https://teams.microsoft.com/l/message/1","title":"Teams standup","snippet":"Latest standup update","providerDisplayName":"Teams"}},"messages":[{"messageId":"m1","author":"bot","messageType":"Chat","text":"Grounded Work IQ reply"}]}}}` + rs +
							`{"type":2,"invocationId":"1","item":{"type":"chat_response","chatResponse":{"result":{"value":"Success"},"messages":[{"messageId":"m1","author":"bot","messageType":"Chat","text":"Grounded Work IQ reply"}]}}}` + rs +
							`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"m2","author":"bot","messageType":"BotTurnUnlocked"}]}}}` + rs
						_ = conn.WriteMessage(websocket.TextMessage, []byte(respFrames))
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
		AccessToken:  "synthetic-token",
		RefreshToken: "synthetic-refresh",
		ExpiresAt:    time.Now().Add(time.Hour),
		HomeOID:      "sydney-workiq-account",
		TenantID:     "sydney-workiq-tenant",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultRuntimeSettings()
	cfg.LicenseType = "Premium"
	cfg.Scenario = "OfficeWebIncludedCopilot"
	cfg.EnableWorkIQ = enableWorkIQ
	cfg.WorkIQClientID = ""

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
	return s, func() []capturedSydneyCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedSydneyCall(nil), calls...)
	}
}

func TestSydneyWorkIQAppliesToAllModelsUnderStrictMode(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	s, getCalls := newSydneyWorkIQTestHarness(t, true)
	if err := validateSettings(s.settings.get()); err != nil {
		t.Fatalf("EnableWorkIQ without workIQClientId should validate: %v", err)
	}

	models := []struct {
		model    string
		wantTone string
	}{
		{"auto", "Magic"},
		{"copilot-365/auto", "Magic"},
		{"gpt-5.6-reasoning", "Gpt_5_6_Reasoning"},
		{"gpt-6.1-sol", gpt61SolTone},
	}
	for _, tc := range models {
		t.Run(tc.model, func(t *testing.T) {
			before := len(getCalls())
			body := `{"model":"` + tc.model + `","metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"summarize my recent emails"}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			rr := httptest.NewRecorder()
			s.openaiChat(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			var out map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			m365, _ := out["m365"].(map[string]any)
			if m365["work_iq"] != true {
				t.Fatalf("expected m365.work_iq=true, got %v", m365)
			}
			calls := getCalls()
			if len(calls) != before+1 {
				t.Fatalf("expected 1 upstream call, got %d", len(calls)-before)
			}
			c := calls[len(calls)-1]
			if c.Agent != "work" || c.LicenseType != "Premium" || c.Scenario != "officeweb" {
				t.Fatalf("unexpected WS profile: %+v", c)
			}
			if c.Tone != tc.wantTone {
				t.Fatalf("tone = %q, want %q", c.Tone, tc.wantTone)
			}
			if !strings.Contains(c.Path, "/StreamHub/") || c.ProductThreadType != "" || !slices.Contains(c.OptionsSets, "enterprise_flux_work") {
				t.Fatalf("unexpected StreamHub Work IQ payload fields: %+v", c)
			}
		})
	}
}

func TestSydneyWorkIQOverridesPriority(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	t.Run("header opt-out overrides global enableWorkIQ", func(t *testing.T) {
		s, getCalls := newSydneyWorkIQTestHarness(t, true)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.6-reasoning","metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"hello"}]}`))
		req.Header.Set("X-M365-Work-IQ", "0")
		rr := httptest.NewRecorder()
		s.openaiChat(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		calls := getCalls()
		c := calls[len(calls)-1]
		if c.Agent != "web" || c.Scenario != "OfficeWebPaidCopilot" {
			t.Fatalf("expected web+OfficeWebPaidCopilot on opt-out, got %+v", c)
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if out["m365"].(map[string]any)["work_iq"] != false {
			t.Fatalf("expected m365.work_iq=false, got %v", out["m365"])
		}
	})

	t.Run("header, metadata, and model suffix enable Work IQ when global disabled", func(t *testing.T) {
		s, getCalls := newSydneyWorkIQTestHarness(t, false)
		cases := []struct {
			name   string
			header string
			body   string
		}{
			{"header opt-in", "1", `{"model":"gpt-5.6-reasoning","metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"mail"}]}`},
			{"metadata opt-in", "", `{"model":"gpt-5.6-reasoning","metadata":{"copilot_temp_session":true,"work_iq":true},"messages":[{"role":"user","content":"mail"}]}`},
			{"model -workiq suffix", "", `{"model":"gpt-5.6-reasoning-workiq","metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"mail"}]}`},
			{"auto-workiq alias", "", `{"model":"auto-workiq","metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"mail"}]}`},
			{"workiq alias", "", `{"model":"workiq","metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"mail"}]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := len(getCalls())
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tc.body))
				if tc.header != "" {
					req.Header.Set("X-M365-Work-IQ", tc.header)
				}
				rr := httptest.NewRecorder()
				s.openaiChat(rr, req)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				calls := getCalls()
				if len(calls) != before+1 {
					t.Fatalf("expected 1 call, got %d", len(calls)-before)
				}
				c := calls[len(calls)-1]
				if c.Agent != "work" || c.Scenario != "officeweb" {
					t.Fatalf("expected work+officeweb, got %+v", c)
				}
			})
		}
	})
}

func TestModelRouteMagicAutoVerifiedUnderStrictMode(t *testing.T) {
	if got := modelRoute("copilot-365/auto", "Magic", "gpt-5.4"); got.Verification != "verified" || got.UpstreamModel != "gpt-5.4" {
		t.Fatalf("copilot-365/auto Magic route = %+v, want verified", got)
	}
	if got := modelRoute("auto", "Magic", "gpt-6"); got.Verification != "verified" || got.UpstreamModel != "gpt-6" {
		t.Fatalf("auto Magic route = %+v, want verified", got)
	}
	if got := modelRoute("gpt-5.6-reasoning-workiq", "Gpt_5_6_Reasoning", "gpt-5.6-reasoning"); got.Verification != "verified" {
		t.Fatalf("gpt-5.6-reasoning-workiq route = %+v, want verified", got)
	}
	if got := modelRoute("gpt-5.6-reasoning", "Gpt_5_6_Reasoning", "gpt-5.2"); got.Verification != "mismatch" {
		t.Fatalf("mismatched concrete model route = %+v, want mismatch", got)
	}
}

func TestSydneyWorkIQCitationsAndSingleUsageOnChatAndResponses(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	t.Run("chat completions stream includes citations and work_iq", func(t *testing.T) {
		s, _ := newSydneyWorkIQTestHarness(t, true)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"copilot-365/auto","stream":true,"messages":[{"role":"user","content":"recent teams"}]}`))
		rr := httptest.NewRecorder()
		s.openaiChat(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		var finishM365 map[string]any
		for _, line := range strings.Split(rr.Body.String(), "\n") {
			if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
				continue
			}
			var chunk map[string]any
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) == nil {
				if m, ok := chunk["m365"].(map[string]any); ok {
					finishM365 = m
				}
			}
		}
		if finishM365 == nil || finishM365["work_iq"] != true {
			t.Fatalf("stream finish chunk missing work_iq: %v", finishM365)
		}
		cites, _ := finishM365["citations"].([]any)
		if len(cites) != 1 {
			t.Fatalf("stream finish chunk missing citations: %v", finishM365)
		}
	})

	t.Run("responses stream preserves citations and records usage once", func(t *testing.T) {
		s, _ := newSydneyWorkIQTestHarness(t, true)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"copilot-365/auto","input":"recent teams","stream":true}`))
		rr := httptest.NewRecorder()
		s.responses(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		var completed map[string]any
		for _, line := range strings.Split(rr.Body.String(), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev map[string]any
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil && ev["type"] == "response.completed" {
				completed, _ = ev["response"].(map[string]any)
			}
		}
		if completed == nil {
			t.Fatalf("missing response.completed: %s", rr.Body.String())
		}
		m365, _ := completed["m365"].(map[string]any)
		cites, _ := m365["citations"].([]any)
		if len(cites) != 1 || m365["work_iq"] != true {
			t.Fatalf("responses stream missing citations/work_iq: %v", m365)
		}
		s.usage.mu.Lock()
		defer s.usage.mu.Unlock()
		if len(s.usage.records) != 1 {
			t.Fatalf("responses stream recorded usage %d times, want 1: %+v", len(s.usage.records), s.usage.records)
		}
	})

	t.Run("responses non-stream preserves citations and work_iq", func(t *testing.T) {
		s, _ := newSydneyWorkIQTestHarness(t, true)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"copilot-365/auto","input":"recent teams"}`))
		rr := httptest.NewRecorder()
		s.responses(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		m365, _ := out["m365"].(map[string]any)
		cites, _ := m365["citations"].([]any)
		if len(cites) != 1 || m365["work_iq"] != true {
			t.Fatalf("responses non-stream missing citations/work_iq: %v", m365)
		}
	})
}

func TestSydneyWorkIQToolRouterDoesNotPolluteStreamHubAnswer(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	s, getCalls := newSydneyWorkIQTestHarness(t, true)
	cfg := s.settings.get()
	cfg.ToolPlanningMode = "router"
	s.settings.v = cfg

	payload := `{
		"model": "copilot-365/auto",
		"instructions": "You are an expert coding assistant.",
		"input": "Check my latest Outlook email",
		"stream": true,
		"tools": [{"type":"function","name":"read_file","description":"Read a local file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	s.responses(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}

	var completed map[string]any
	var outputText string
	for _, line := range strings.Split(rr.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		if ev["type"] == "response.output_text.delta" {
			if d, ok := ev["delta"].(string); ok {
				outputText += d
			}
		}
		if ev["type"] == "response.completed" {
			completed, _ = ev["response"].(map[string]any)
		}
	}
	if completed == nil {
		t.Fatalf("missing response.completed: %s", rr.Body.String())
	}
	if outputText != "Grounded Work IQ reply" {
		t.Fatalf("outputText = %q, want %q", outputText, "Grounded Work IQ reply")
	}
	m365, _ := completed["m365"].(map[string]any)
	cites, _ := m365["citations"].([]any)
	if len(cites) != 1 || m365["work_iq"] != true {
		t.Fatalf("missing citations/work_iq on router-assisted StreamHub response: %v", m365)
	}

	calls := getCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 upstream calls (1 ephemeral Chathub router + 1 fresh StreamHub answer), got %d: %+v", len(calls), calls)
	}
	routerCall, answerCall := calls[0], calls[1]
	if !strings.Contains(routerCall.Path, "/Chathub/") || routerCall.Agent != "web" {
		t.Fatalf("expected ephemeral router on Chathub agent=web, got %+v", routerCall)
	}
	if !strings.Contains(answerCall.Path, "/StreamHub/") || answerCall.Agent != "work" || answerCall.SubscribeAction != "create" {
		t.Fatalf("expected clean first-turn StreamHub answer with subscribe action=create, got %+v", answerCall)
	}
	if routerCall.ConversationID == answerCall.ConversationID {
		t.Fatalf("StreamHub answer reused ephemeral router conversationId %q", answerCall.ConversationID)
	}
}
