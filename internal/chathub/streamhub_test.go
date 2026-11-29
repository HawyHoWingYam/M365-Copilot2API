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
	"sync/atomic"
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

	wantText := "你好，這是昨天的郵件摘要。"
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
	clean, urls := StripCitationMarkers("你好，這是昨天的郵件摘要"+cite+"。", res.References)
	if clean != wantText || len(urls) != 1 || urls[0] != "https://outlook.office.com/mail/id/123" {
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
						csr, _ := item["chatStreamRequest"].(map[string]any)
						reqID, _ := csr["requestId"].(string)
						f := `{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","requestId":"` + reqID + `","argument":{"requestId":"` + reqID + `","messages":[{"messageId":"m1","author":"bot","messageType":"Chat","text":"continued ok"}]}}}` + rs +
							`{"type":2,"invocationId":"1","item":{"type":"request_end","requestId":"` + reqID + `","outcome":{"category":"Success"}}}` + rs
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

func readUntilChatRequest(conn *websocket.Conn) (subAction string, sawChat bool) {
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return subAction, sawChat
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
			if typ, _ := m["type"].(float64); int(typ) == 2 {
				if item, ok := m["item"].(map[string]any); ok {
					switch item["type"] {
					case "subscribe":
						subAction, _ = item["action"].(string)
					case "chat_request":
						sawChat = true
						return subAction, sawChat
					}
				}
			}
		}
	}
}

func TestStreamHubFirstTokenTimeoutStoppedByProgressOrReasoning(t *testing.T) {
	client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
		readUntilChatRequest(conn)

		// Emit Loading image progress before 100ms FirstTokenTimeout fires.
		time.Sleep(25 * time.Millisecond)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"p-1","author":"bot","messageType":"Progress","text":"Loading image"}]}}}`+rs))

		// Wait longer than FirstTokenTimeout before emitting answer text.
		time.Sleep(180 * time.Millisecond)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"a-1","author":"bot","messageType":"Chat","text":"完成"}]}}}`+rs))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"request_end","outcome":{"category":"Success"}}}`+rs))
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:              "generate",
		FeatureFlags:      FeatureFlags{WorkIQ: true},
		FirstTokenTimeout: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("expected progress frame to stop firstTokenTimeout, got err=%v", err)
	}
	if res.Text != "完成" {
		t.Fatalf("res.Text = %q, want 完成", res.Text)
	}
}

func TestStreamHubFirstTokenTimeoutFiresOnSilentStream(t *testing.T) {
	client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
		readUntilChatRequest(conn)
		time.Sleep(500 * time.Millisecond)
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:              "silent",
		FeatureFlags:      FeatureFlags{WorkIQ: true},
		FirstTokenTimeout: 80 * time.Millisecond,
	})
	if !errors.Is(err, ErrFirstTokenTimeout) {
		t.Fatalf("err = %v, want ErrFirstTokenTimeout", err)
	}
}

func TestStreamHubReconnectOnType7AllowReconnect(t *testing.T) {
	var connCount atomic.Int32
	var secondSawChatRequest atomic.Bool
	var secondSubAction atomic.Value

	client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
		n := connCount.Add(1)
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
		if n == 1 {
			readUntilChatRequest(conn)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"p-1","author":"bot","messageType":"Progress","text":"Loading image"}]}}}`+rs))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":7,"error":"Connection closed with an error.","allowReconnect":true}`+rs))
			return
		}
		// Second connection must subscribe without action="create" and without resending chat_request.
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				break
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
				if typ, _ := m["type"].(float64); int(typ) == 2 {
					if item, ok := m["item"].(map[string]any); ok {
						switch item["type"] {
						case "subscribe":
							act, _ := item["action"].(string)
							secondSubAction.Store(act)
						case "chat_request":
							secondSawChatRequest.Store(true)
						}
					}
				}
			}
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"a-1","author":"bot","messageType":"Chat","text":"重連成功"}]}}}`+rs))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"request_end","outcome":{"category":"Success"}}}`+rs))
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:         "heavy task",
		FeatureFlags: FeatureFlags{WorkIQ: true},
	})
	if err != nil {
		t.Fatalf("expected reconnect to succeed, got err=%v", err)
	}
	if res.Text != "重連成功" {
		t.Fatalf("res.Text = %q, want 重連成功", res.Text)
	}
	if connCount.Load() != 2 {
		t.Fatalf("connCount = %d, want 2", connCount.Load())
	}
	if secondSawChatRequest.Load() {
		t.Fatal("reconnect must not resend duplicate chat_request")
	}
	if gotAct, _ := secondSubAction.Load().(string); gotAct == "create" {
		t.Fatalf("reconnect subscribe action = %q, must not be create", gotAct)
	}
}

func TestStreamHubReconnectBoundedLimit(t *testing.T) {
	var connCount atomic.Int32
	client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
		n := connCount.Add(1)
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
		if n == 1 {
			readUntilChatRequest(conn)
		} else {
			_, _, _ = conn.ReadMessage()
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":7,"error":"Connection closed with an error.","allowReconnect":true}`+rs))
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:         "keeps closing",
		FeatureFlags: FeatureFlags{WorkIQ: true},
	})
	if err == nil {
		t.Fatal("expected error after exceeding reconnect bound")
	}
	if connCount.Load() != int32(1+maxStreamHubReconnects) {
		t.Fatalf("connCount = %d, want %d", connCount.Load(), 1+maxStreamHubReconnects)
	}
}

func TestStreamHubResolvesTurnFileLinksAndStripsRawCitations(t *testing.T) {
	multiCite := string([]rune{0xE200}) + "cite" + string([]rune{0xE202}) + "turn1search13" + string([]rune{0xE202}) + "turn1search14" + string([]rune{0xE201})
	shareURL := "https://tenant-my.sharepoint.com/:x:/g/personal/user/IQDEg2nujbQDTp0"

	client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
		readUntilChatRequest(conn)

		// Split multiCite across two deltas, and stream (turn1file2) before the final reference arrives.
		frames := []string{
			`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"a-1","author":"bot","messageType":"Chat","text":""}],"cursor":{"j":"$['a-1'].text","p":0}}}}`,
			`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"w":"已建立檔案` + multiCite[:5] + `"}}}`,
			`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"w":"` + multiCite[5:] + `。\n\n[下載 Excel 檔案](turn1file2)"}}}`,
			`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"a-1","author":"bot","messageType":"Chat","text":"已建立檔案` + multiCite + `。\n\n[下載 Excel 檔案](turn1file2)","references":{"下載 Excel 檔案-fdd492":{"citationRefId":"turn1file2","targetLink":"` + shareURL + `","title":"極簡清單.xlsx"}}}]}}}`,
			`{"type":2,"invocationId":"1","item":{"type":"request_end","outcome":{"category":"Success"}}}`,
		}
		for _, f := range frames {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(f+rs))
		}
	})
	defer cleanup()

	var streamed strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := client.ChatWithDelta(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:         "create excel",
		FeatureFlags: FeatureFlags{WorkIQ: true},
	}, func(d string) error {
		streamed.WriteString(d)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatWithDelta failed: %v", err)
	}
	if strings.ContainsRune(res.Text, 0xE200) || strings.ContainsRune(streamed.String(), 0xE200) {
		t.Fatalf("leaked raw citation marker: text=%q streamed=%q", res.Text, streamed.String())
	}
	wantText := "已建立檔案。\n\n[下載 Excel 檔案](" + shareURL + ")"
	if res.Text != wantText {
		t.Fatalf("res.Text = %q, want %q", res.Text, wantText)
	}
	if !strings.Contains(streamed.String(), shareURL) {
		t.Fatalf("streamed text missing resolved SharePoint URL: %q", streamed.String())
	}
}

func TestStreamHubImageOnlyCompletionAndArtifactExclusion(t *testing.T) {
	designerURL := "https://designerapp.officeapps.live.com/designerapp/document.ashx?path=%2Fabc%2Fdalle-123.png&speType=Image&fileToken=AAD-1"

	t.Run("image-only completion succeeds", func(t *testing.T) {
		client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
			readUntilChatRequest(conn)
			frames := []string{
				`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"img-1","author":"bot","messageType":"Progress","contentType":"GraphicArt","contentOrigin":"ImageGeneration","text":"Loading image","contentGenerationProgressList":[{"contentType":"image","ImageReferenceUrls":["` + designerURL + `"]}]}]}}}`,
				`{"type":2,"invocationId":"1","item":{"type":"request_end","outcome":{"category":"Success"}}}`,
			}
			for _, f := range frames {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(f+rs))
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
			Text:         "draw cat",
			FeatureFlags: FeatureFlags{WorkIQ: true},
		})
		if err != nil {
			t.Fatalf("expected image-only completion to succeed, got err=%v", err)
		}
		if len(res.Images) != 1 || res.Images[0] != designerURL {
			t.Fatalf("res.Images = %v, want [%s]", res.Images, designerURL)
		}
	})

	t.Run("non-image artifactvalidatepass excluded and empty fails", func(t *testing.T) {
		raw := []json.RawMessage{json.RawMessage(`{"url":"https://jp-prod.asyncgw.teams.microsoft.com/v1/objects/0-ea-d11/views/original/test.artifactvalidatepass","icon":"https://res.cdn.office.net/icon.png"}`)}
		if got := imageURLs(raw); len(got) != 0 {
			t.Fatalf("expected non-image artifact & CDN icon excluded, got %v", got)
		}

		client, cleanup := newTestStreamHubServer(t, func(conn *websocket.Conn, r *http.Request) {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs))
			readUntilChatRequest(conn)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"request_end","outcome":{"category":"Success"}}}`+rs))
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.Chat(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
			Text:         "empty",
			FeatureFlags: FeatureFlags{WorkIQ: true},
		})
		if !errors.Is(err, ErrEmptyCompletion) {
			t.Fatalf("err = %v, want ErrEmptyCompletion", err)
		}
	})
}

func TestCleanAndResolveStreamHubLenticularFileMarkers(t *testing.T) {
	shareURL := "https://tenant-my.sharepoint.com/personal/user/_layouts/15/Doc.aspx?file=m365_link_verify_test.xlsx"
	refs := map[string]Reference{
		"Download m365_link_verify_test.xlsx-9ffe54": {
			Title:      "m365_link_verify_test.xlsx",
			TargetLink: shareURL,
		},
		"1-ba4217": {
			Title:      "m365_link_verify_test",
			TargetLink: shareURL,
		},
	}
	in := "Created and saved to OneDrive:\n\n【Download m365_link_verify_test.xlsx-9ffe54】 【1-ba4217】"
	got, resolved := CleanAndResolveStreamHubText(in, refs)
	want := "Created and saved to OneDrive:\n\n[Download m365_link_verify_test.xlsx](" + shareURL + ") [1](" + shareURL + ")"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved count = %d, want 2", len(resolved))
	}
}

func TestStreamHubContinuationIgnoresPriorTurnReplay(t *testing.T) {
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
				if item, ok := m["item"].(map[string]any); ok && item["type"] == "chat_request" {
					csr, _ := item["chatStreamRequest"].(map[string]any)
					curReqID, _ := csr["requestId"].(string)
					oldReqID := "5f52536e-3276-4b22-a6a5-f375effb2e64"
					frames := []string{
						// Prior turn replay (text + image + BotTurnUnlocked + EndOfRequest) must be ignored completely.
						`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","requestId":"` + oldReqID + `","argument":{"requestId":"` + oldReqID + `","messages":[{"messageId":"old-m1","requestId":"` + oldReqID + `","author":"bot","messageType":"Chat","text":"ACK1"}]}}}`,
						`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","requestId":"` + oldReqID + `","argument":{"requestId":"` + oldReqID + `","messages":[{"messageId":"old-img","requestId":"` + oldReqID + `","author":"bot","messageType":"GenerateGraphicArt","adaptiveCards":[{"type":"AdaptiveCard","body":[{"type":"Image","url":"https://designerapp.officeapps.live.com/designerapp/document.ashx?path=/old.png"}]}]}]}}}`,
						`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","requestId":"` + oldReqID + `","argument":{"requestId":"` + oldReqID + `","messages":[{"messageId":"old-unlock","requestId":"` + oldReqID + `","author":"bot","messageType":"BotTurnUnlocked"}]}}}`,
						`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","requestId":"` + oldReqID + `","argument":{"requestId":"` + oldReqID + `","messages":[{"messageId":"old-end","requestId":"` + oldReqID + `","messageType":"EndOfRequest"}]}}}`,
						// Current turn actual response.
						`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","requestId":"` + curReqID + `","argument":{"requestId":"` + curReqID + `","messages":[{"messageId":"new-m1","requestId":"` + curReqID + `","author":"bot","messageType":"Chat","text":"BANANA"}]}}}`,
						`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","requestId":"` + curReqID + `","argument":{"requestId":"` + curReqID + `","messages":[{"messageId":"new-unlock","requestId":"` + curReqID + `","author":"bot","messageType":"BotTurnUnlocked"}]}}}`,
						`{"type":2,"invocationId":"1","item":{"type":"request_end","requestId":"` + curReqID + `","outcome":{"category":"Success"}}}`,
					}
					for _, f := range frames {
						_ = conn.WriteMessage(websocket.TextMessage, []byte(f+rs))
					}
					return
				}
			}
		}
	})
	defer cleanup()

	var streamed strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := client.ChatWithDelta(ctx, Account{AccessToken: "tok", OID: "oid1", TID: "tid1"}, Request{
		Text:           "say BANANA",
		ConversationID: "existing-conv-id",
		SessionID:      "existing-sess-id",
		FeatureFlags:   FeatureFlags{WorkIQ: true},
	}, func(d string) error {
		streamed.WriteString(d)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatWithDelta failed: %v", err)
	}
	if res.Text != "BANANA" || streamed.String() != "BANANA" {
		t.Fatalf("got res.Text=%q streamed=%q, want BANANA (prior turn ACK1 leaked)", res.Text, streamed.String())
	}
	if len(res.Images) != 0 {
		t.Fatalf("prior turn image leaked into res.Images: %v", res.Images)
	}
}
