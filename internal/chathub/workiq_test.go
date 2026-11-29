package chathub

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestResolveWSProfileAndBuildWSURLWithProfile(t *testing.T) {
	acc := Account{AccessToken: "tok", OID: "oid-1", TID: "tid-1"}
	tests := []struct {
		name        string
		license     string
		scenario    string
		workIQ      bool
		wantAgent   string
		wantLicense string
		wantScen    string
	}{
		{
			name:        "workiq upgrades starter to premium and officeweb",
			license:     "Starter",
			scenario:    "OfficeWebIncludedCopilot",
			workIQ:      true,
			wantAgent:   "work",
			wantLicense: "Premium",
			wantScen:    "officeweb",
		},
		{
			name:        "workiq preserves premium and forces officeweb",
			license:     "Premium",
			scenario:    "OfficeWebPaidCopilot",
			workIQ:      true,
			wantAgent:   "work",
			wantLicense: "Premium",
			wantScen:    "officeweb",
		},
		{
			name:        "web paid upgrades included scenario to OfficeWebPaidCopilot",
			license:     "Premium",
			scenario:    "OfficeWebIncludedCopilot",
			workIQ:      false,
			wantAgent:   "web",
			wantLicense: "Premium",
			wantScen:    "OfficeWebPaidCopilot",
		},
		{
			name:        "web starter keeps OfficeWebIncludedCopilot",
			license:     "Starter",
			scenario:    "OfficeWebIncludedCopilot",
			workIQ:      false,
			wantAgent:   "web",
			wantLicense: "Starter",
			wantScen:    "OfficeWebIncludedCopilot",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			agent, lic, scen := ResolveWSProfile(tc.license, tc.scenario, tc.workIQ)
			if agent != tc.wantAgent || lic != tc.wantLicense || scen != tc.wantScen {
				t.Fatalf("ResolveWSProfile = (%q, %q, %q), want (%q, %q, %q)", agent, lic, scen, tc.wantAgent, tc.wantLicense, tc.wantScen)
			}
			rawURL, err := BuildWSURLWithProfile(acc, "sid", "cid", "rid", tc.license, tc.scenario, false, tc.workIQ)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(rawURL)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			if q.Get("agent") != tc.wantAgent || q.Get("licenseType") != tc.wantLicense || q.Get("scenario") != tc.wantScen {
				t.Fatalf("WS URL params agent=%q licenseType=%q scenario=%q, want (%q, %q, %q)", q.Get("agent"), q.Get("licenseType"), q.Get("scenario"), tc.wantAgent, tc.wantLicense, tc.wantScen)
			}
			if tc.workIQ {
				if u.Path != "/m365Copilot/StreamHub/oid-1@tid-1" {
					t.Fatalf("Work IQ WS path = %q, want /m365Copilot/StreamHub/oid-1@tid-1", u.Path)
				}
				if !strings.Contains(q.Get("variants"), "feature.enableFluxV4") {
					t.Fatalf("Work IQ variants missing feature.enableFluxV4: %q", q.Get("variants"))
				}
			} else {
				if u.Path != "/m365Copilot/Chathub/oid-1@tid-1" {
					t.Fatalf("Web WS path = %q, want /m365Copilot/Chathub/oid-1@tid-1", u.Path)
				}
			}
		})
	}
}

func TestChatPayloadWorkIQEnterpriseOptionsSets(t *testing.T) {
	extractArg := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		parts := strings.Split(raw, rs)
		var frame map[string]any
		if err := json.Unmarshal([]byte(parts[0]), &frame); err != nil {
			t.Fatal(err)
		}
		args, _ := frame["arguments"].([]any)
		if len(args) == 0 {
			t.Fatalf("missing arguments in payload: %s", parts[0])
		}
		arg, _ := args[0].(map[string]any)
		return arg
	}
	toStrings := func(raw any) []string {
		switch arr := raw.(type) {
		case []any:
			out := make([]string, 0, len(arr))
			for _, v := range arr {
				if s, ok := v.(string); ok {
					out = append(out, s)
				}
			}
			return out
		case []string:
			return arr
		default:
			return nil
		}
	}

	workArg := buildStreamHubChatRequest(Request{
		Text:           "check my teams messages",
		Tone:           "Magic",
		SessionID:      "sid-1",
		ConversationID: "cid-1",
		FeatureFlags:   FeatureFlags{WorkIQ: true, MemoryV2: true, DeepWork: true},
	}, "req-1")
	if _, exists := workArg["productThreadType"]; exists {
		t.Fatalf("Avalon StreamHub payload must omit productThreadType, got %v", workArg["productThreadType"])
	}
	if workArg["conversationId"] != "cid-1" || workArg["requestId"] != "req-1" {
		t.Fatalf("StreamHub payload missing conversationId/requestId: %v / %v", workArg["conversationId"], workArg["requestId"])
	}
	msgObj, _ := workArg["message"].(map[string]any)
	if _, hasAttach := msgObj["attachments"]; hasAttach {
		t.Fatalf("Avalon StreamHub message must omit attachments field, got %v", msgObj["attachments"])
	}
	allowed := toStrings(workArg["allowedMessageTypes"])
	if !slices.Contains(allowed, "BotTurnUnlocked") || !slices.Contains(allowed, "EndOfRequest") {
		t.Fatalf("StreamHub allowedMessageTypes missing FluxV4 signals: %v", allowed)
	}
	workOpts := toStrings(workArg["optionsSets"])
	for _, want := range []string{
		"enterprise_flux_web",
		"enterprise_flux_work",
		"enterprise_toolbox_with_skdsstore",
		"bizchat_enable_federated_connectors",
		"enterprise_flux_smartname_early_message",
		"update_memory_plugin",
		// "enable_deep_work", // commented out with unused optionsSets flags
	} {
		if !slices.Contains(workOpts, want) {
			t.Fatalf("Work IQ optionsSets missing %q: %v", want, workOpts)
		}
	}
	for _, forbidden := range []string{"cwc_flux_v3", "enable_gg_gpt"} {
		if slices.Contains(workOpts, forbidden) {
			t.Fatalf("Work IQ optionsSets must not contain consumer flag %q", forbidden)
		}
	}

	webArg := extractArg(t, chatPayload(Request{
		Text:         "hello web",
		Tone:         "Magic",
		SessionID:    "sid-2",
		FeatureFlags: FeatureFlags{WorkIQ: false},
	}, "req-2", true))
	if _, exists := webArg["productThreadType"]; exists {
		t.Fatalf("web payload should not set productThreadType: %v", webArg["productThreadType"])
	}
	webOpts := toStrings(webArg["optionsSets"])
	if !slices.Contains(webOpts, "cwc_flux_v3") || slices.Contains(webOpts, "enterprise_flux_work") {
		t.Fatalf("unexpected web optionsSets: %v", webOpts)
	}
}

func TestConnPoolIsolatesWebAndWorkIQProfiles(t *testing.T) {
	type dialedQuery struct {
		path        string
		origin      string
		agent       string
		licenseType string
		scenario    string
		convID      string
	}
	chatted := make(chan dialedQuery, 4)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					Type   int            `json:"type"`
					Target string         `json:"target"`
					Item   map[string]any `json:"item"`
				}
				if json.Unmarshal([]byte(part), &msg) != nil {
					continue
				}
				if !isSH && msg.Target == "chat" {
					q := r.URL.Query()
					chatted <- dialedQuery{
						path:        r.URL.Path,
						origin:      r.Header.Get("Origin"),
						agent:       q.Get("agent"),
						licenseType: q.Get("licenseType"),
						scenario:    q.Get("scenario"),
						convID:      q.Get("ConversationId"),
					}
					completion := `{"type":2,"item":{"result":{"value":"Success","message":"web ok"}}}` + rs + `{"type":3}` + rs
					_ = conn.WriteMessage(websocket.TextMessage, []byte(completion))
					return
				}
				if isSH && msg.Type == 2 && msg.Item != nil && msg.Item["type"] == "chat_request" {
					q := r.URL.Query()
					chatted <- dialedQuery{
						path:        r.URL.Path,
						origin:      r.Header.Get("Origin"),
						agent:       q.Get("agent"),
						licenseType: q.Get("licenseType"),
						scenario:    q.Get("scenario"),
						convID:      q.Get("ConversationId"),
					}
					respFrames := `{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"m1","author":"bot","messageType":"Chat","text":"work iq ok"}]}}}` + rs +
						`{"type":2,"invocationId":"1","item":{"type":"chat_response","chatResponse":{"result":{"value":"Success"},"messages":[{"messageId":"m1","author":"bot","messageType":"Chat","text":"work iq ok"}]}}}` + rs +
						`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"m2","author":"bot","messageType":"BotTurnUnlocked"}]}}}` + rs
					_ = conn.WriteMessage(websocket.TextMessage, []byte(respFrames))
					return
				}
			}
		}
	}))
	dialer := &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	baseHeaders := http.Header{"Origin": []string{"https://m365.cloud.microsoft"}}
	pool := NewConnPool(dialer, baseHeaders)
	defer func() {
		pool.Close()
		server.Close()
	}()
	client := &Client{HTTPHeader: baseHeaders, Dialer: dialer, Pool: pool}
	acc := Account{AccessToken: "tok", OID: "oid-iso", TID: "tid-iso"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	webURL, err := BuildWSURLWithProfile(acc, "web-sid", "web-cid", "web-rid", "Premium", "OfficeWebIncludedCopilot", false, false)
	if err != nil {
		t.Fatal(err)
	}
	workURL, err := BuildWSURLWithProfile(acc, "work-sid", "work-cid", "work-rid", "Premium", "OfficeWebIncludedCopilot", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if !pool.Warm(ctx, acc, webURL) {
		t.Fatal("failed to warm web socket")
	}
	if got := pool.Idle(acc.OID, acc.TID); got != 1 {
		t.Fatalf("Idle = %d, want 1", got)
	}
	if got := pool.IdleForURL(acc.OID, acc.TID, webURL); got != 1 {
		t.Fatalf("IdleForURL(web) = %d, want 1", got)
	}
	if got := pool.IdleForURL(acc.OID, acc.TID, workURL); got != 0 {
		t.Fatalf("IdleForURL(work) = %d, want 0", got)
	}

	res, err := client.Chat(ctx, acc, Request{
		Text:         "summarize my mail",
		LicenseType:  "Premium",
		Scenario:     "OfficeWebIncludedCopilot",
		FeatureFlags: FeatureFlags{WorkIQ: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "work iq ok" {
		t.Fatalf("res.Text = %q", res.Text)
	}
	got := <-chatted
	if !strings.Contains(got.path, "/StreamHub/") || got.origin != "https://copilot.cloud.microsoft" {
		t.Fatalf("Work IQ request used wrong StreamHub path/origin: %+v", got)
	}
	if got.agent != "work" || got.licenseType != "Premium" || got.scenario != "officeweb" {
		t.Fatalf("Work IQ request used wrong WS profile: %+v", got)
	}
	if got.convID == "web-cid" {
		t.Fatalf("Work IQ request reused prewarmed agent=web socket")
	}
	if idleWeb := pool.IdleForURL(acc.OID, acc.TID, webURL); idleWeb != 1 {
		t.Fatalf("prewarmed web socket was unexpectedly consumed: idleWeb=%d", idleWeb)
	}
}
