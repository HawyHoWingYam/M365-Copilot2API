package chathub

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"
)

func TestChatPreservesUnclassifiedDialHTTPStatus(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	dialer := &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	client := &Client{HTTPHeader: make(http.Header), Dialer: dialer}
	_, err := client.Chat(context.Background(), Account{AccessToken: "synthetic-token", OID: "test-account", TID: "test-tenant"}, Request{
		Text: "continue existing conversation", ConversationID: "existing-conversation", SessionID: "existing-session",
	})
	if err == nil {
		t.Fatal("expected the local upstream to reject the websocket handshake")
	}
	var dialErr *DialError
	if !errors.As(err, &dialErr) {
		t.Fatalf("error type=%T, want *DialError: %v", err, err)
	}
	if dialErr.Status != http.StatusNotFound {
		t.Fatalf("dial status=%d, want %d: %v", dialErr.Status, http.StatusNotFound, err)
	}
}
