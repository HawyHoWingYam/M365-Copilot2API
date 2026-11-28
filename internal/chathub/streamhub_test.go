package chathub

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestStreamHubBasinUTF16CursorAndPatches(t *testing.T) {
	b := newStreamHubBasin()
	b.SetMessages([]any{
		map[string]any{"messageId": "m1", "author": "bot", "messageType": "Chat", "text": ""},
	})
	b.RegisterCursor(map[string]any{"j": "$['m1'].text", "p": float64(0)})

	// Traditional Chinese + emoji (surrogate pair = 2 UTF-16 code units) + cite marker.
	b.WriteAtCursor("你好🚀")
	b.WriteAtCursor("，這是昨天")
	cite := string([]rune{0xE200}) + "cite" + string([]rune{0xE202}) + "turn0ref1" + string([]rune{0xE201})
	b.WriteAtCursor("的郵件" + cite + "。")

	want := "你好🚀，這是昨天的郵件" + cite + "。"
	if got := b.ReconstructedAnswerText(); got != want {
		t.Fatalf("after UTF-16 cursor writes: got %q, want %q", got, want)
	}

	// Test patches: append and truncate using UTF-16 code units.
	// "你好🚀" = 1 + 1 + 2 = 4 UTF-16 units.
	b.ApplyPatches([]any{
		map[string]any{"op": "truncate", "path": "/m1/text", "value": float64(4)},
		map[string]any{"op": "append", "path": "/m1/text", "value": "！完成"},
	})
	if got := b.ReconstructedAnswerText(); got != "你好🚀！完成" {
		t.Fatalf("after UTF-16 truncate+append: got %q, want %q", got, "你好🚀！完成")
	}
}

func newTestStreamHubServer(t *testing.T, handler func(conn *websocket.Conn, r *http.Request)) (*Client, func()) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn, r)
	}))
	dialer := &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	headers := http.Header{"Origin": []string{"https://m365.cloud.microsoft"}}
	client := &Client{HTTPHeader: headers, Dialer: dialer}
	return client, srv.Close
}

func TestStreamHubFullTurnDeltasReasoningCitations(t *testing.T) {
	cite := string([]rune{0xE200}) + "cite" + string([]rune{0xE202}) + "turn0ref1" + string([]rune{0xE201})
	type captured struct {
		origin    string
		referer   string
		openFrame map[string]any
		subFrame  map[string]any
		chatFrame map[string]any
	}
	gotCh := make(chan captured, 1)

	client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
		var capData captured
		capData.origin = r.Header.Get("Origin")
		capData.referer = r.Header.Get("Referer")

		// 1. Handshake
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))

		// Read until we have open, subscribe, chat_request
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			for _, part := range strings.Split(string(raw), rs) {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				var m map[string]any
				if json.Unmarshal([]byte(part), &m) != nil {
					continue
				}
				typ, _ := m["type"].(float64)
				if int(typ) == 4 && m["target"] == "stream" {
					capData.openFrame = m
				}
				if int(typ) == 2 {
					if item, ok := m["item"].(map[string]any); ok {
						switch item["type"] {
						case "subscribe":
							capData.subFrame = m
						case "chat_request":
							capData.chatFrame = m
							gotCh <- capData
							// Stream reasoning, then answer via cursor + shorthand w/r, then chat_response + BotTurnUnlocked.
							frames := []string{
								`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"cot-1","author":"bot","contentOrigin":"ChainOfThoughtSummary","text":""}],"cursor":{"j":"$['cot-1'].text","p":0}}}}`,
								`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"w":"搜尋郵件中..."}}}`,
								`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"ans-1","author":"bot","messageType":"Chat","text":""}],"cursor":{"j":"$['ans-1'].text","p":0}}}}`,
								`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"w":"你好，這是昨天"}}}`,
								`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"w":"的郵件摘要` + cite + `。","r":{"turn0ref1":{"targetLink":"https://outlook.office.com/mail/id/123","displayData":{"content":"{\"Title\":\"Yesterday Mail\",\"providerDisplayName\":\"Outlook\"}"}}}}}}`,
								`{"type":2,"invocationId":"1","item":{"type":"chat_response","chatResponse":{"result":{"value":"Success"},"messages":[{"messageId":"ans-1","author":"bot","messageType":"Chat","text":"你好，這是昨天的郵件摘要` + cite + `。"}]}}}`,
								`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"unlock-1","author":"bot","messageType":"BotTurnUnlocked"}]}}}`,
							}
							for _, f := range frames {
								_ = conn.WriteMessage(websocket.TextMessage, []byte(f+rs))
							}
							return
						}
					}
				}
			}
		}
	})
	defer cleanup()

	var streamedText strings.Builder
	var streamedReasoning strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := client.ChatWithReasoning(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:         "請查昨天郵件",
		Tone:         "Magic",
		LicenseType:  "Premium",
		FeatureFlags: FeatureFlags{WorkIQ: true},
	}, func(d string) error {
		streamedText.WriteString(d)
		return nil
	}, func(r string) error {
		streamedReasoning.WriteString(r)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatWithReasoning failed: %v", err)
	}

	capData := <-gotCh
	if capData.origin != "https://copilot.cloud.microsoft" || capData.referer != "https://copilot.cloud.microsoft/" {
		t.Fatalf("unexpected dial headers: origin=%q referer=%q", capData.origin, capData.referer)
	}
	if capData.openFrame["invocationId"] != "1" {
		t.Fatalf("open stream invocationId = %v, want 1", capData.openFrame["invocationId"])
	}
	streamIDs, _ := capData.openFrame["streamIds"].([]any)
	if len(streamIDs) != 1 || streamIDs[0] != "0" {
		t.Fatalf("open stream streamIds = %v, want [0]", streamIDs)
	}
	subItem, _ := capData.subFrame["item"].(map[string]any)
	if capData.subFrame["invocationId"] != "0" || subItem["action"] != "create" {
		t.Fatalf("first turn subscribe frame mismatch: %#v", capData.subFrame)
	}
	chatItem, _ := capData.chatFrame["item"].(map[string]any)
	csr, _ := chatItem["chatStreamRequest"].(map[string]any)
	if _, hasPTT := csr["productThreadType"]; hasPTT {
		t.Fatalf("Avalon chatStreamRequest must omit productThreadType")
	}
	msgObj, _ := csr["message"].(map[string]any)
	if _, hasAtt := msgObj["attachments"]; hasAtt {
		t.Fatalf("Avalon chatStreamRequest message must omit attachments")
	}

	wantText := "你好，這是昨天的郵件摘要" + cite + "。"
	if res.Text != wantText {
		t.Fatalf("res.Text = %q, want %q", res.Text, wantText)
	}
	if streamedText.String() != wantText {
		t.Fatalf("streamedText = %q, want %q", streamedText.String(), wantText)
	}
	if streamedReasoning.String() != "搜尋郵件中..." || res.Reasoning != "搜尋郵件中..." {
		t.Fatalf("reasoning = %q / %q, want 搜尋郵件中...", streamedReasoning.String(), res.Reasoning)
	}
	ref, ok := res.References["turn0ref1"]
	if !ok || ref.TargetLink != "https://outlook.office.com/mail/id/123" || ref.Title != "Yesterday Mail" {
		t.Fatalf("unexpected reference: %+v (ok=%t)", ref, ok)
	}
	clean, urls := StripCitationMarkers(res.Text, res.References)
	if clean != "你好，這是昨天的郵件摘要。" || len(urls) != 1 || urls[0] != "https://outlook.office.com/mail/id/123" {
		t.Fatalf("StripCitationMarkers = (%q, %v)", clean, urls)
	}
}

func TestStreamHubContinuationOmitsSubscribeCreateAction(t *testing.T) {
	subCh := make(chan map[string]any, 1)
	client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			for _, part := range strings.Split(string(raw), rs) {
				var m map[string]any
				if json.Unmarshal([]byte(strings.TrimSpace(part)), &m) != nil {
					continue
				}
				if item, ok := m["item"].(map[string]any); ok {
					switch item["type"] {
					case "subscribe":
						subCh <- item
					case "chat_request":
						f := `{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"m1","author":"bot","messageType":"Chat","text":"continued ok"}]}}}` + rs +
							`{"type":2,"invocationId":"1","item":{"type":"request_end","requestId":"r1","outcome":{"category":"Success"}}}` + rs
						_ = conn.WriteMessage(websocket.TextMessage, []byte(f))
						return
					}
				}
			}
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:           "follow up",
		ConversationID: "existing-conv-id",
		SessionID:      "existing-sess-id",
		Started:        false,
		FeatureFlags:   FeatureFlags{WorkIQ: true},
	})
	if err != nil {
		t.Fatalf("continuation Chat failed: %v", err)
	}
	if res.Text != "continued ok" {
		t.Fatalf("res.Text = %q, want continued ok", res.Text)
	}
	sub := <-subCh
	if _, hasAction := sub["action"]; hasAction {
		t.Fatalf("continuation subscribe must omit action=create, got %#v", sub)
	}
	if sub["topicId"] != "/conversations/existing-conv-id" {
		t.Fatalf("topicId = %v, want /conversations/existing-conv-id", sub["topicId"])
	}
}

func TestStreamHubErrorAndDisengagedHandling(t *testing.T) {
	t.Run("error note returns error", func(t *testing.T) {
		client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if strings.Contains(string(raw), `"chat_request"`) {
					errFrame := `{"type":2,"invocationId":"1","item":{"type":"error","errorCategory":"BadRequest","errorCode":"InvalidPayload","rejectedNoteType":"chat_request","message":"missing field"}}` + rs
					_ = conn.WriteMessage(websocket.TextMessage, []byte(errFrame))
					return
				}
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
			Text:         "hi",
			FeatureFlags: FeatureFlags{WorkIQ: true},
		})
		if err == nil || !strings.Contains(err.Error(), "InvalidPayload") {
			t.Fatalf("expected InvalidPayload error, got %v", err)
		}
	})

	t.Run("rate limit notice maps to ErrRateLimitNotice", func(t *testing.T) {
		client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if strings.Contains(string(raw), `"chat_request"`) {
					f := `{"type":2,"invocationId":"1","item":{"type":"error","errorCategory":"Throttled","errorCode":"Throttled","message":"Too many requests"}}` + rs
					_ = conn.WriteMessage(websocket.TextMessage, []byte(f))
					return
				}
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
			Text:         "hi",
			FeatureFlags: FeatureFlags{WorkIQ: true},
		})
		if !errors.Is(err, ErrRateLimitNotice) {
			t.Fatalf("expected ErrRateLimitNotice, got %v", err)
		}
	})

	t.Run("disengaged content policy maps to ErrOffensiveContent", func(t *testing.T) {
		client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if strings.Contains(string(raw), `"chat_request"`) {
					f := `{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"d1","author":"bot","messageType":"Disengaged","text":"I'm sorry, I cannot respond to that."}]}}}` + rs
					_ = conn.WriteMessage(websocket.TextMessage, []byte(f))
					return
				}
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
			Text:         "hi",
			FeatureFlags: FeatureFlags{WorkIQ: true},
		})
		if !errors.Is(err, ErrOffensiveContent) {
			t.Fatalf("expected ErrOffensiveContent, got %v", err)
		}
	})

	t.Run("apology and jailbreak classifier map to ErrOffensiveContent", func(t *testing.T) {
		client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if strings.Contains(string(raw), `"chat_request"`) {
					f := `{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"a1","author":"bot","contentOrigin":"Apology","text":"很抱歉，我似乎無法聊這個主題。"}]}}}` + rs +
						`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"j1","author":"bot","messageType":"Disengaged","contentOrigin":"JailBreakClassifier","text":""}]}}}` + rs
					_ = conn.WriteMessage(websocket.TextMessage, []byte(f))
					return
				}
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
			Text:         "hi",
			FeatureFlags: FeatureFlags{WorkIQ: true},
		})
		if !errors.Is(err, ErrOffensiveContent) {
			t.Fatalf("expected ErrOffensiveContent for Apology/JailBreakClassifier, got %v", err)
		}
	})
}

func TestStreamHubAdaptiveCardsCursorAndNonAnswerFiltering(t *testing.T) {
	client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if strings.Contains(string(raw), `"chat_request"`) {
				frames := []string{
					`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"cursor":{"j":"$['msg-1'].adaptiveCards[0].body[0].text","p":-1},"messages":[{"messageId":"msg-1","author":"bot","contentOrigin":"DeepLeo","text":"1"}]}}}`,
					`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"writeAtCursor":","}}}`,
					`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"writeAtCursor":" 2, 3, "}}}`,
					`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"writeAtCursor":"4, 5"}}}`,
					`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"name-1","author":"bot","messageType":"ChatName","text":"Counting From One To Five"}]}}}`,
					`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"int-1","author":"bot","messageType":"Internal","contentOrigin":"annotation-provider","text":"{\"tokenToEntityMappings\":{}}"}]}}}`,
					`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"unlock-1","author":"bot","messageType":"BotTurnUnlocked"}]}}}`,
				}
				for _, f := range frames {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(f+rs))
				}
				return
			}
		}
	})
	defer cleanup()

	var streamed strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := client.ChatWithDelta(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:         "count",
		FeatureFlags: FeatureFlags{WorkIQ: true},
	}, func(d string) error {
		streamed.WriteString(d)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatWithDelta failed: %v", err)
	}
	if streamed.String() != "1, 2, 3, 4, 5" || res.Text != "1, 2, 3, 4, 5" {
		t.Fatalf("adaptiveCards cursor streaming mismatch: streamed=%q res.Text=%q", streamed.String(), res.Text)
	}
}

func TestSanitizeStreamHubPrompt(t *testing.T) {
	if got := sanitizeStreamHubPrompt("[user]\nReply with OK"); got != "Reply with OK" {
		t.Fatalf("single [user] prompt = %q, want %q", got, "Reply with OK")
	}
	in := "[system]\nBe concise.\n\n[assistant]\nHello\n\n[tool result id=call_1]\n{\"ok\":true}\n\n[user]\nCheck my calendar"
	got := sanitizeStreamHubPrompt(in)
	for _, forbidden := range []string{"[system]", "[user]", "[assistant]", "[tool result id="} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("sanitized prompt still contains %q: %q", forbidden, got)
		}
	}
	for _, want := range []string{"Context instructions:", "Be concise.", "Previous assistant reply:", "Previous tool output (call_1):", "User request:", "Check my calendar"} {
		if !strings.Contains(got, want) {
			t.Fatalf("sanitized prompt missing %q: %q", want, got)
		}
	}
}
