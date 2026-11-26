package chathub

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type wireChatIdentity struct {
	conversationID   string
	sessionID        string
	payloadSessionID string
	urlRequestID     string
	requestID        string
}

func TestPrewarmedChatIdentityContinuesAcrossTurns(t *testing.T) {
	requests := make(chan wireChatIdentity, 2)
	upgrader := websocket.Upgrader{}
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
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			for _, part := range strings.Split(string(frame), rs) {
				var request struct {
					Target    string `json:"target"`
					Arguments []struct {
						SessionID           string `json:"sessionId"`
						ClientCorrelationID string `json:"clientCorrelationId"`
					} `json:"arguments"`
				}
				if json.Unmarshal([]byte(part), &request) != nil || request.Target != "chat" || len(request.Arguments) == 0 {
					continue
				}
				requests <- wireChatIdentity{
					conversationID:   r.URL.Query().Get("ConversationId"),
					sessionID:        r.URL.Query().Get("X-SessionId"),
					payloadSessionID: request.Arguments[0].SessionID,
					urlRequestID:     r.URL.Query().Get("chatsessionid"),
					requestID:        request.Arguments[0].ClientCorrelationID,
				}
				completion := `{"type":2,"item":{"result":{"value":"Success","message":"continued"}}}` + rs + `{"type":3}` + rs
				_ = conn.WriteMessage(websocket.TextMessage, []byte(completion))
				return
			}
		}
	}))
	dialer := &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	pool := NewConnPool(dialer, http.Header{})
	defer func() {
		pool.Close()
		server.Close()
	}()
	client := &Client{HTTPHeader: http.Header{}, Dialer: dialer, Pool: pool}
	account := Account{AccessToken: "synthetic-token", OID: "test-account", TID: "test-tenant"}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	warmURL, err := BuildWSURL(account, "warm-session", "warm-conversation", "warm-request", "", "")
	if strings.Contains(websocketURLWithoutToken(warmURL), account.AccessToken) || strings.Contains(websocketURLWithoutToken(warmURL), "access_token=") {
		t.Fatal("pooled URL identity retained the access token")
	}
	if err != nil || !pool.Warm(ctx, account, warmURL) {
		t.Fatalf("prewarm failed: %v", err)
	}

	first, err := client.Chat(ctx, account, Request{Text: "choose a tool"})
	if err != nil {
		t.Fatal(err)
	}
	firstWire := <-requests
	if first.ConversationID != firstWire.conversationID || first.SessionID != firstWire.sessionID || firstWire.payloadSessionID != firstWire.sessionID || firstWire.urlRequestID != "warm-request" || firstWire.requestID != firstWire.urlRequestID {
		t.Fatalf("first turn returned identity %#v but used wire identity %#v", first, firstWire)
	}

	second, err := client.Chat(ctx, account, Request{
		Text: "answer using the tool result", ConversationID: first.ConversationID, SessionID: first.SessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	secondWire := <-requests
	if second.ConversationID != first.ConversationID || second.SessionID != first.SessionID || secondWire.conversationID != firstWire.conversationID || secondWire.sessionID != firstWire.sessionID || secondWire.payloadSessionID != secondWire.sessionID || secondWire.requestID != secondWire.urlRequestID {
		t.Fatalf("tool continuation split conversation: first=%#v/%#v second=%#v/%#v", first, firstWire, second, secondWire)
	}
}
