package web

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

func workIQTestAccessToken(oid, tid, audience, scope string) string {
	payload, err := json.Marshal(map[string]string{"aud": audience, "scp": scope, "oid": oid, "tid": tid})
	if err != nil {
		panic(err)
	}
	return "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func newWorkIQTestServer(t *testing.T, linked bool) (*Server, auth.AccountToken) {
	t.Helper()
	t.Setenv("M365_MASTER_KEY", "workiq-test-encryption-key")
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(auth.TokenSet{
		AccessToken: "chat-token",
		ExpiresAt:   time.Now().Add(time.Hour),
		HomeOID:     "workiq-account",
		TenantID:    "tenant",
	})
	if err != nil {
		t.Fatal(err)
	}
	if linked {
		token := workIQTestAccessToken(acc.OID, acc.TID, workIQAccessTokenAudience, workIQRequiredScope)
		if err := store.SetWorkIQToken(acc.ID, token, "workiq-refresh", time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		acc, _ = store.Get(acc.ID)
	}
	st := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), v: defaultRuntimeSettings()}
	cfg := st.get()
	cfg.EnableWorkIQ = true
	cfg.WorkIQClientID = "11111111-1111-1111-1111-111111111111"
	st.v = cfg
	return &Server{tokens: store, settings: st}, acc
}

func TestWorkIQAutoModelDetection(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  bool
	}{
		{"auto", true},
		{"Auto", true},
		{" copilot-365/auto ", true},
		{"copilot-365/AUTO", true},
		{"copilot-365/gpt-6.1-sol", false},
		{"gpt-5.5", false},
		{"", false},
	} {
		if got := isWorkIQAutoModel(tc.model); got != tc.want {
			t.Errorf("isWorkIQAutoModel(%q) = %t, want %t", tc.model, got, tc.want)
		}
	}
}

func TestWorkIQConversationAnswerSelectsResponseMessage(t *testing.T) {
	conversation := workIQConversation{Messages: []workIQMessage{
		{Type: "#microsoft.graph.copilotConversationRequestMessage", Text: "question"},
		{Type: "#microsoft.graph.copilotConversationResponseMessage", Text: "first answer"},
		{Type: "#microsoft.graph.copilotConversationResponseMessage", Text: "final answer", Attributions: []map[string]any{{"name": "Doc"}}},
	}}
	text, attributions := conversation.answer()
	if text != "final answer" || len(attributions) != 1 || attributions[0]["name"] != "Doc" {
		t.Fatalf("answer = %q attributions=%v", text, attributions)
	}
	fallback := workIQConversation{Messages: []workIQMessage{{Text: "plain"}}}
	if text, _ := fallback.answer(); text != "plain" {
		t.Fatalf("fallback answer = %q", text)
	}
}

func TestWorkIQAutoWithOptionalToolsUsesRESTAndReturnsText(t *testing.T) {
	var createCalls, chatCalls int
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+workIQTestAccessToken("workiq-account", "tenant", workIQAccessTokenAudience, workIQRequiredScope) {
			t.Errorf("unexpected authorization header")
		}
		switch r.URL.Path {
		case "/rest/conversations":
			createCalls++
			if r.Method != http.MethodPost {
				t.Errorf("create method = %s", r.Method)
			}
			body := map[string]any{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 0 {
				t.Errorf("create body = %v err=%v", body, err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"conv-1"}`))
		case "/rest/conversations/conv-1/chat":
			chatCalls++
			var payload workIQChatRequest
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(payload.Message.Text, "What meetings do I have today?") || payload.LocationHint.TimeZone != "Europe/Berlin" {
				t.Errorf("chat payload = %+v", payload)
			}
			_, _ = w.Write([]byte(`{"id":"conv-1","messages":[
				{"@odata.type":"#microsoft.graph.copilotConversationRequestMessage","text":"What meetings do I have today?"},
				{"@odata.type":"#microsoft.graph.copilotConversationResponseMessage","text":"9 AM standup","attributions":[{"name":"Calendar"}]}
			]}`))
		default:
			t.Errorf("unexpected Work IQ path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	previous := workIQEndpoint
	workIQEndpoint = fake.URL
	defer func() { workIQEndpoint = previous }()

	s, acc := newWorkIQTestServer(t, true)
	s.usage = &usageLog{persist: &persistStore{flush: func() error { return nil }}}
	body := &oaiReq{
		Model:      "copilot-365/auto",
		Messages:   []oaiMsg{{Role: "user", Content: "What meetings do I have today?"}},
		Tools:      []chathub.Tool{{Type: "function", Function: json.RawMessage(`{"name":"lookup","parameters":{"type":"object"}}`)}},
		ToolChoice: "auto",
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	request.Header.Set("X-M365-TimeZone", "Europe/Berlin")
	recorder := httptest.NewRecorder()

	s.handleWorkIQChat(recorder, request, body, acc, "req", time.Now())

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	if createCalls != 1 || chatCalls != 1 {
		t.Fatalf("create calls=%d chat calls=%d", createCalls, chatCalls)
	}
	var out map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	choices, _ := out["choices"].([]any)
	message, _ := choices[0].(map[string]any)["message"].(map[string]any)
	if message["content"] != "9 AM standup" {
		t.Fatalf("content = %v", message["content"])
	}
	if _, ok := message["tool_calls"]; ok {
		t.Fatalf("Work IQ unexpectedly returned tool calls: %v", message["tool_calls"])
	}
	m365, _ := out["m365"].(map[string]any)
	workiq, _ := m365["workiq"].(map[string]any)
	if workiq["conversationId"] != "conv-1" || workiq["scope"] != workIQPermissionScope || workiq["responseMode"] != "text-only; optional tools were not invoked" {
		t.Fatalf("workiq metadata = %v", workiq)
	}
	attributions, _ := workiq["attributions"].([]any)
	if len(attributions) != 1 {
		t.Fatalf("attributions = %v", workiq["attributions"])
	}
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	if len(s.usage.records) != 1 || s.usage.records[0].Endpoint != "/v1/chat/completions" {
		t.Fatalf("usage records = %+v", s.usage.records)
	}
}

func TestWorkIQAccessTokenUsesSeparateRefreshToken(t *testing.T) {
	t.Setenv("M365_MASTER_KEY", "workiq-test-encryption-key")
	refreshAccessToken := workIQTestAccessToken("workiq-refresh-account", "tenant", workIQAccessTokenAudience, workIQRequiredScope)
	var form url.Values
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		form = r.PostForm
		response, _ := json.Marshal(map[string]any{"access_token": refreshAccessToken, "refresh_token": "workiq-refresh-new", "expires_in": 3600})
		_, _ = w.Write(response)
	}))
	defer tokenServer.Close()
	t.Setenv("M365_TOKEN_ENDPOINT", tokenServer.URL)

	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(auth.TokenSet{AccessToken: "chat-token", RefreshToken: "chat-refresh", ExpiresAt: time.Now().Add(time.Hour), HomeOID: "workiq-refresh-account", TenantID: "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetWorkIQToken(acc.ID, "", "workiq-refresh", time.Time{}); err != nil {
		t.Fatal(err)
	}
	acc, _ = store.Get(acc.ID)
	s := &Server{tokens: store}
	cfg := workIQConfig{ClientID: "11111111-1111-1111-1111-111111111111", BaseURL: workIQEndpoint, Scope: workIQScope}
	token, err := s.workIQAccessToken(acc, cfg)
	if err != nil || token != refreshAccessToken {
		t.Fatalf("token = %q err=%v", token, err)
	}
	if form.Get("refresh_token") != "workiq-refresh" || form.Get("client_id") != cfg.ClientID || form.Get("scope") != workIQScope {
		t.Fatalf("token form = %v", form)
	}
	stored, _ := store.Get(acc.ID)
	if stored.RefreshToken != "chat-refresh" {
		t.Fatal("Work IQ refresh overwrote the ChatHub refresh token")
	}
	if stored.WorkIQRefreshToken != "workiq-refresh-new" || stored.WorkIQAccessToken != refreshAccessToken {
		t.Fatalf("Work IQ rotation not persisted: %+v", stored)
	}
}

func TestWorkIQLinkRejectsUnmatchedIdentityAndInvalidTokenClaims(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oid        string
		tid        string
		audience   string
		scope      string
		wantLinked bool
	}{
		{"matching identity and Work IQ claims", "workiq-account", "tenant", workIQAccessTokenAudience, workIQRequiredScope, true},
		{"different object id", "another-account", "tenant", workIQAccessTokenAudience, workIQRequiredScope, false},
		{"different tenant", "workiq-account", "another-tenant", workIQAccessTokenAudience, workIQRequiredScope, false},
		{"wrong audience", "workiq-account", "tenant", "api://other-resource", workIQRequiredScope, false},
		{"missing Ask scope", "workiq-account", "tenant", workIQAccessTokenAudience, "User.Read", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accessToken := workIQTestAccessToken(tc.oid, tc.tid, tc.audience, tc.scope)
			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Errorf("parse token request: %v", err)
				}
				if r.Form.Get("client_id") != "11111111-1111-1111-1111-111111111111" || r.Form.Get("scope") != workIQScope {
					t.Errorf("Work IQ token request form = %v", r.Form)
				}
				response, _ := json.Marshal(map[string]any{"access_token": accessToken, "refresh_token": "workiq-refresh", "expires_in": 3600})
				_, _ = w.Write(response)
			}))
			defer tokenServer.Close()
			t.Setenv("M365_TOKEN_ENDPOINT", tokenServer.URL)

			s, acc := newWorkIQTestServer(t, false)
			state := "workiq-link-test"
			s.pkce = map[string]pendingPKCE{state: {
				Verifier: "verifier", Created: time.Now(), Status: "pending",
				RedirectURI: "https://example.test/callback", Kind: "workiq", AccountID: acc.ID,
			}}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/api/auth/callback?state="+state+"&code=fake-code", nil)
			s.callbackPKCE(recorder, request)

			stored, _ := s.tokens.Get(acc.ID)
			p := s.pkce[state]
			if tc.wantLinked {
				if recorder.Code != http.StatusOK || stored.WorkIQAccessToken != accessToken || p.Status != "authenticated" {
					t.Fatalf("valid link failed: status=%d body=%s stored=%+v state=%+v", recorder.Code, recorder.Body.String(), stored, p)
				}
			} else if recorder.Code != http.StatusBadRequest || stored.WorkIQAccessToken != "" || stored.WorkIQRefreshToken != "" || p.Status != "error" || p.Error == "" {
				t.Fatalf("invalid link was not rejected cleanly: status=%d body=%s stored=%+v state=%+v", recorder.Code, recorder.Body.String(), stored, p)
			}
		})
	}
}

func TestWorkIQStoredTokenRequiresAudienceAndAskScope(t *testing.T) {
	for _, tc := range []struct {
		name     string
		audience string
		scope    string
	}{
		{"wrong audience", "api://other-resource", workIQRequiredScope},
		{"missing Ask scope", workIQAccessTokenAudience, "User.Read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, acc := newWorkIQTestServer(t, true)
			token := workIQTestAccessToken(acc.OID, acc.TID, tc.audience, tc.scope)
			if err := s.tokens.SetWorkIQToken(acc.ID, token, "workiq-refresh", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			acc, _ = s.tokens.Get(acc.ID)
			cfg, err := s.workIQConfig()
			if err != nil {
				t.Fatal(err)
			}
			if got, err := s.workIQAccessToken(acc, cfg); err == nil || got != "" {
				t.Fatalf("invalid stored Work IQ token was returned: token=%q err=%v", got, err)
			}
		})
	}
}

func TestWorkIQAutoSelectsLinkedAccountWhenAnyExists(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/conversations":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"linked-conversation"}`))
		case "/rest/conversations/linked-conversation/chat":
			_, _ = w.Write([]byte(`{"messages":[{"@odata.type":"#microsoft.graph.copilotConversationResponseMessage","text":"Linked account answer"}]}`))
		default:
			t.Errorf("unexpected Work IQ path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	previous := workIQEndpoint
	workIQEndpoint = fake.URL
	defer func() { workIQEndpoint = previous }()

	s, linked := newWorkIQTestServer(t, true)
	unlinked, err := s.tokens.Upsert(auth.TokenSet{
		AccessToken: "unlinked-chat-token", ExpiresAt: time.Now().Add(time.Hour),
		HomeOID: "unlinked-account", TenantID: linked.TID,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.accountPool = newAccountHealth()
	s.accountConcurrency = newAccountConcurrency()
	s.lastHealthyAccount = unlinked.ID
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	recorder := httptest.NewRecorder()
	body := &oaiReq{Model: "copilot-365/auto", Messages: []oaiMsg{{Role: "user", Content: "hello"}}}

	if !s.maybeHandleWorkIQ(recorder, request, body, "req", time.Now()) {
		t.Fatal("Work IQ route did not handle auto")
	}
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "Linked account answer") {
		t.Fatalf("status=%d response=%s", recorder.Code, recorder.Body.String())
	}
}

func TestWorkIQLinkReturnsConfiguredRedirect(t *testing.T) {
	t.Setenv("M365_WORKIQ_REDIRECT_URI", "http://localhost:4141/api/auth/callback")
	s, acc := newWorkIQTestServer(t, false)
	s.pkce = map[string]pendingPKCE{}
	s.adminSessions = map[string]time.Time{"test-session": time.Now().Add(time.Hour)}
	request := httptest.NewRequest(http.MethodPost, "/api/accounts/workiq/link", strings.NewReader(`{"id":"`+acc.ID+`"}`))
	request.AddCookie(&http.Cookie{Name: "m365_admin_session", Value: "test-session"})
	recorder := httptest.NewRecorder()
	s.workIQLinkAccount(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d response=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		URL         string `json:"url"`
		RedirectURI string `json:"redirectUri"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	authorizeURL, err := url.Parse(response.URL)
	if err != nil {
		t.Fatal(err)
	}
	if response.RedirectURI != workIQRedirectURI() || authorizeURL.Query().Get("redirect_uri") != workIQRedirectURI() {
		t.Fatalf("redirect mismatch: response=%q authorize=%q", response.RedirectURI, authorizeURL.Query().Get("redirect_uri"))
	}
	state := authorizeURL.Query().Get("state")
	if state == "" || s.pkce[state].Kind != "workiq" || s.pkce[state].AccountID != acc.ID {
		t.Fatalf("PKCE state was not bound to Work IQ account: %q %+v", state, s.pkce[state])
	}
}

func TestWorkIQResponsesAutoUsesSharedAdapter(t *testing.T) {
	t.Skip("external Work IQ REST route commented out in favor of native Sydney WebSocket Work IQ")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/conversations":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"conv-responses"}`))
		case "/rest/conversations/conv-responses/chat":
			_, _ = w.Write([]byte(`{"messages":[{"@odata.type":"#microsoft.graph.copilotConversationResponseMessage","text":"Grounded answer","attributions":[{"name":"Mail"}]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	previous := workIQEndpoint
	workIQEndpoint = fake.URL
	defer func() { workIQEndpoint = previous }()

	s, _ := newWorkIQTestServer(t, true)
	s.accountPool = newAccountHealth()
	s.accountConcurrency = newAccountConcurrency()
	s.usage = &usageLog{persist: &persistStore{flush: func() error { return nil }}}
	recorder := httptest.NewRecorder()
	s.responses(recorder, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"copilot-365/auto","input":"What meetings do I have today?"}`)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "Grounded answer") {
		t.Fatalf("responses output missing Work IQ answer: %s", recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "citations") || !strings.Contains(recorder.Body.String(), "Mail") {
		t.Fatalf("responses output dropped Work IQ citations: %s", recorder.Body.String())
	}
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	if len(s.usage.records) != 1 || s.usage.records[0].Endpoint != "/v1/responses" {
		t.Fatalf("Responses usage was not recorded exactly once: %+v", s.usage.records)
	}
}

func TestWorkIQResponsesStreamingPreservesCitations(t *testing.T) {
	t.Skip("external Work IQ REST route commented out in favor of native Sydney WebSocket Work IQ")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/conversations":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"stream-conversation"}`))
		case "/rest/conversations/stream-conversation/chat":
			_, _ = w.Write([]byte(`{"messages":[{"@odata.type":"#microsoft.graph.copilotConversationResponseMessage","text":"Streamed grounded answer","attributions":[{"name":"Teams"}]}]}`))
		default:
			t.Errorf("unexpected Work IQ path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	previous := workIQEndpoint
	workIQEndpoint = fake.URL
	defer func() { workIQEndpoint = previous }()

	s, _ := newWorkIQTestServer(t, true)
	s.accountPool = newAccountHealth()
	s.accountConcurrency = newAccountConcurrency()
	s.usage = &usageLog{persist: &persistStore{flush: func() error { return nil }}}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"copilot-365/auto","input":"Find a recent Teams message","stream":true}`))
	s.responses(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d stream=%s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "response.completed") || !strings.Contains(recorder.Body.String(), "Streamed grounded answer") {
		t.Fatalf("stream did not complete with the Work IQ answer: %s", recorder.Body.String())
	}
	var completed map[string]any
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) == nil && event["type"] == "response.completed" {
			completed, _ = event["response"].(map[string]any)
		}
	}
	if completed == nil {
		t.Fatalf("missing response.completed event: %s", recorder.Body.String())
	}
	metadata, _ := completed["m365"].(map[string]any)
	citations, _ := metadata["citations"].([]any)
	workiq, _ := metadata["workiq"].(map[string]any)
	if len(citations) != 1 || len(workiq) == 0 {
		t.Fatalf("stream completion dropped Work IQ metadata: %v", metadata)
	}
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	if len(s.usage.records) != 1 || s.usage.records[0].Endpoint != "/v1/responses" {
		t.Fatalf("stream usage was not recorded exactly once: %+v", s.usage.records)
	}
}

func TestWorkIQAnthropicUsageIsRecordedOnce(t *testing.T) {
	t.Skip("external Work IQ REST route commented out in favor of native Sydney WebSocket Work IQ")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/conversations":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"anthropic-conversation"}`))
		case "/rest/conversations/anthropic-conversation/chat":
			_, _ = w.Write([]byte(`{"messages":[{"@odata.type":"#microsoft.graph.copilotConversationResponseMessage","text":"Grounded answer"}]}`))
		default:
			t.Errorf("unexpected Work IQ path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	previous := workIQEndpoint
	workIQEndpoint = fake.URL
	defer func() { workIQEndpoint = previous }()

	s, _ := newWorkIQTestServer(t, true)
	s.accountPool = newAccountHealth()
	s.accountConcurrency = newAccountConcurrency()
	s.usage = &usageLog{persist: &persistStore{flush: func() error { return nil }}}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"copilot-365/auto","messages":[{"role":"user","content":"Find a recent Teams message"}]}`))
	s.anthropicMessages(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d response=%s", recorder.Code, recorder.Body.String())
	}
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	if len(s.usage.records) != 1 || s.usage.records[0].Endpoint != "/v1/messages" {
		t.Fatalf("Anthropic Work IQ usage was not recorded once: %+v", s.usage.records)
	}
}

func TestWorkIQAutoWithoutLinkedCredentialSurfacesConsentRequirement(t *testing.T) {
	s, acc := newWorkIQTestServer(t, false)
	body := &oaiReq{Model: "auto", Messages: []oaiMsg{{Role: "user", Content: "hello"}}}
	recorder := httptest.NewRecorder()

	s.handleWorkIQChat(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), body, acc, "req", time.Now())

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	var out struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Error.Type != "workiq_consent_required" || !strings.Contains(out.Error.Message, "admin consent") {
		t.Fatalf("error = %+v", out.Error)
	}
}

func TestWorkIQAutoRejectsToolsInsteadOfFabricatingCalls(t *testing.T) {
	s, acc := newWorkIQTestServer(t, true)
	body := &oaiReq{
		Model:      "auto",
		Messages:   []oaiMsg{{Role: "user", Content: "hello"}},
		Tools:      []chathub.Tool{{Type: "function"}},
		ToolChoice: "required",
	}
	recorder := httptest.NewRecorder()
	s.handleWorkIQChat(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), body, acc, "req", time.Now())
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "required or named") {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestWorkIQRejectsResponseFormatAttachmentsAndToolMessages(t *testing.T) {
	s, acc := newWorkIQTestServer(t, true)
	for _, tc := range []struct {
		name string
		body *oaiReq
		want string
	}{
		{"response_format", &oaiReq{Model: "auto", Messages: []oaiMsg{{Role: "user", Content: "hello"}}, ResponseFormat: &responseFormat{Type: "json_object"}}, "response_format"},
		{"attachments field", &oaiReq{Model: "auto", Messages: []oaiMsg{{Role: "user", Content: "hello"}}, Attachments: []chathub.Attachment{{Type: "image"}}}, "attachments"},
		{"input image", &oaiReq{Model: "auto", Messages: []oaiMsg{{Role: "user", Content: []any{map[string]any{"type": "input_image"}}}}}, "attachments"},
		{"tool choice", &oaiReq{Model: "auto", Messages: []oaiMsg{{Role: "user", Content: "hello"}}, ToolChoice: "required"}, "required or named"},
		{"tool message", &oaiReq{Model: "auto", Messages: []oaiMsg{{Role: "tool", ToolCallID: "call-1", Content: "result"}}}, "tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			s.handleWorkIQChat(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), tc.body, acc, "req", time.Now())
			if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), tc.want) {
				t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestWorkIQResponsesRejectsResponseFormat(t *testing.T) {
	t.Skip("external Work IQ REST route commented out in favor of native Sydney WebSocket Work IQ")
	s, _ := newWorkIQTestServer(t, false)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"legacy response_format", `{"model":"copilot-365/auto","input":"hello","response_format":{"type":"json_object"}}`, "response_format"},
		{"Responses text format", `{"model":"copilot-365/auto","input":"hello","text":{"format":{"type":"json_schema","name":"answer"}}}`, "text.format"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			s.responses(recorder, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body)))
			if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), tc.want) {
				t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestWorkIQSettingsRequireClientID(t *testing.T) {
	t.Skip("external Work IQ REST client ID requirement commented out in favor of native Sydney WebSocket Work IQ")
	cfg := defaultRuntimeSettings()
	cfg.EnableWorkIQ = true
	if err := validateSettings(cfg); err == nil {
		t.Fatal("enabled Work IQ without a client ID was accepted")
	}
	cfg.WorkIQClientID = "11111111-1111-1111-1111-111111111111"
	if err := validateSettings(cfg); err != nil {
		t.Fatalf("valid Work IQ client ID rejected: %v", err)
	}
}

func TestWorkIQStatusSurfacesMissingConfiguration(t *testing.T) {
	s, _ := newWorkIQTestServer(t, true)
	status := s.workIQStatus()
	if status["enabled"] != true || status["clientIdConfigured"] != true || status["scope"] != workIQPermissionScope {
		t.Fatalf("status = %v", status)
	}
	cfg := s.settings.get()
	cfg.WorkIQClientID = ""
	s.settings.v = cfg
	if status := s.workIQStatus(); status["clientIdConfigured"] != false {
		t.Fatalf("missing client ID not surfaced: %v", status)
	}
}

func TestWorkIQLinkedScopeSkipsUnlinkedAccounts(t *testing.T) {
	s, linked := newWorkIQTestServer(t, true)
	unlinked, err := s.tokens.Upsert(auth.TokenSet{AccessToken: "chat-token-2", ExpiresAt: time.Now().Add(time.Hour), HomeOID: "unlinked-account", TenantID: "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	scope := s.workIQLinkedScope()
	if !scope[linked.ID] || scope[unlinked.ID] {
		t.Fatalf("Work IQ account scope = %v, linked=%s unlinked=%s", scope, linked.ID, unlinked.ID)
	}
}

func TestWorkIQGateLeavesOtherModelsAndDisabledFeatureUntouched(t *testing.T) {
	s, _ := newWorkIQTestServer(t, true)
	if s.maybeHandleWorkIQ(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), &oaiReq{Model: "gpt-5.5"}, "req", time.Now()) {
		t.Fatal("non-auto model was routed to Work IQ")
	}
	cfg := s.settings.get()
	cfg.EnableWorkIQ = false
	s.settings.v = cfg
	if s.maybeHandleWorkIQ(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), &oaiReq{Model: "auto"}, "req", time.Now()) {
		t.Fatal("auto model was routed to Work IQ while the feature gate was disabled")
	}
}
