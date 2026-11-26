package chathub

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestChatSequentialCallsDoNotReuseInterruptedReader(t *testing.T) {
	var connections atomic.Int32
	var mu sync.Mutex
	var sockets []*websocket.Conn
	warmStarted := make(chan struct{})
	releaseWarm := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		sockets = append(sockets, conn)
		mu.Unlock()
		defer conn.Close()
		number := connections.Add(1)
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if number == 2 {
			close(warmStarted)
			<-releaseWarm
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte("{}"+rs)); err != nil {
			return
		}
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			for _, part := range strings.Split(string(payload), rs) {
				var message struct {
					Target string `json:"target"`
				}
				if json.Unmarshal([]byte(part), &message) != nil || message.Target != "chat" {
					continue
				}
				completion := `{"type":2,"item":{"result":{"value":"Success","message":"lifecycle verified"}}}` + rs + `{"type":3}` + rs
				if err := conn.WriteMessage(websocket.TextMessage, []byte(completion)); err != nil {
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
	pool := NewConnPool(dialer, http.Header{})
	t.Cleanup(func() {
		close(releaseWarm)
		pool.Close()
		mu.Lock()
		for _, conn := range sockets {
			_ = conn.Close()
		}
		mu.Unlock()
		server.Close()
	})
	client := &Client{HTTPHeader: http.Header{}, Dialer: dialer, Pool: pool}
	account := Account{AccessToken: "synthetic-token", OID: "test-account", TID: "test-tenant"}
	for turn := 0; turn < 4; turn++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		result, err := client.Chat(ctx, account, Request{Text: "Reply with lifecycle verified"})
		cancel()
		if err != nil || result.Text != "lifecycle verified" {
			t.Fatalf("turn %d failed after previous completion: text=%q err=%v", turn+1, result.Text, err)
		}
		if turn == 0 {
			select {
			case <-warmStarted:
			case <-time.After(time.Second):
				t.Fatal("background prewarm did not start")
			}
		}
	}
}
