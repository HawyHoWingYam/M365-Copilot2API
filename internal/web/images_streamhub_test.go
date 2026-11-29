package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

var testMinimalPNG = []byte{
	0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
	0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
}

func newMockStreamHubImageServer(t *testing.T, designerURL string) (*Server, *atomic.Int32) {
	t.Helper()
	var sawStreamHubChatReq atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	wsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e"))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if strings.Contains(string(raw), `"chat_request"`) {
				sawStreamHubChatReq.Add(1)
				break
			}
		}
		// Emit an image-only completion with a Designer asset URL and empty text.
		payload := fmt.Sprintf(`{"type":2,"invocationId":"1","item":{"type":"message_part","target":"update","argument":{"messages":[{"messageId":"img-1","author":"bot","messageType":"GenerateGraphicArt","contentOrigin":"ImageGeneration","text":"","adaptiveCards":[{"type":"AdaptiveCard","body":[{"type":"Image","url":%q}]}]}]}}}`, designerURL)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(payload+"\x1e"))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":2,"invocationId":"1","item":{"type":"request_end","outcome":{"category":"Success"}}}`+"\x1e"))
	}))
	t.Cleanup(wsServer.Close)

	dataDir := t.TempDir()
	t.Setenv("M365_DATA_DIR", dataDir)

	dialer := &websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, wsServer.Listener.Addr().String())
		},
	}
	store, err := auth.OpenStore(filepath.Join(dataDir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	acc, err := store.Upsert(auth.TokenSet{
		AccessToken:  "chat-token-should-not-be-sent-to-designer",
		RefreshToken: "refresh-tok",
		ExpiresAt:    time.Now().Add(time.Hour),
		HomeOID:      "img-oid",
		TenantID:     "img-tid",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultRuntimeSettings()
	cfg.LicenseType = "Premium"
	cfg.EnableWorkIQ = true
	cfg.FirstTokenTimeoutSeconds = 10
	cfg.ChatTimeoutSeconds = 30
	cfg.ImageTimeoutSeconds = 30

	s := &Server{
		tokens:              store,
		accountPool:         newAccountHealth(),
		accountConcurrency:  newAccountConcurrency(),
		chat:                &chathub.Client{HTTPHeader: make(http.Header), Dialer: dialer},
		sessions:            openSessionStore(),
		userSessions:        openUserSessionStore(30 * time.Minute),
		sessionResolver:     openSessionResolver(),
		conversationManager: openConversationManager(),
		settings:            &settingsStore{path: filepath.Join(dataDir, "settings.json"), v: cfg},
		convCache:           newConversationCache(),
		contextAffinity:     newContextAffinity(),
		responseMessages:    map[string]map[string]*RespNode{},
		usage:               &usageLog{Path: filepath.Join(dataDir, "usage.jsonl"), persist: &persistStore{flush: func() error { return nil }}},
	}
	healthPingMu.Lock()
	healthPingSeen[acc.ID] = time.Now()
	healthPingMu.Unlock()
	t.Cleanup(func() {
		healthPingMu.Lock()
		delete(healthPingSeen, acc.ID)
		healthPingMu.Unlock()
	})
	return s, &sawStreamHubChatReq
}

func installDesignerImageDownloadMock(t *testing.T, expectedURL string) *atomic.Int32 {
	t.Helper()
	var downloads atomic.Int32
	origClient := imageDownloadHTTPClient
	origToken := designerAccessTokenOverride
	t.Cleanup(func() {
		imageDownloadHTTPClient = origClient
		designerAccessTokenOverride = origToken
	})
	designerAccessTokenOverride = func(acc auth.AccountToken) (string, error) {
		return "designer-scoped-token", nil
	}
	imageDownloadHTTPClient = func() *http.Client {
		return &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != expectedURL {
					return nil, fmt.Errorf("unexpected download URL: %s", req.URL.String())
				}
				if got := req.Header.Get("Authorization"); got != "Bearer designer-scoped-token" {
					return nil, fmt.Errorf("expected Designer bearer token, got %q", got)
				}
				downloads.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/png"}},
					Body:       io.NopCloser(bytes.NewReader(testMinimalPNG)),
				}, nil
			}),
		}
	}
	return &downloads
}

func TestImageGenerationsRoutesOverStreamHubAndServesPersistedFile(t *testing.T) {
	designerURL := "https://designerapp.officeapps.live.com/designerapp/document.ashx?path=/abc/flux-gen.png&dcHint=EastUS"
	s, sawStreamHub := newMockStreamHubImageServer(t, designerURL)
	downloads := installDesignerImageDownloadMock(t, designerURL)

	// 1. url response_format -> returns local /v1/images/files/<id> and persists on disk
	reqURL := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/images/generations", strings.NewReader(`{"model":"flux-4","prompt":"a red apple","size":"1024x1024","response_format":"url"}`))
	wURL := httptest.NewRecorder()
	s.imageGenerations(wURL, reqURL)
	if wURL.Code != http.StatusOK {
		t.Fatalf("url generation status = %d body=%s", wURL.Code, wURL.Body.String())
	}
	if sawStreamHub.Load() == 0 {
		t.Fatal("expected /v1/images/generations to route over Work IQ StreamHub")
	}
	if downloads.Load() != 1 {
		t.Fatalf("expected 1 Designer download, got %d", downloads.Load())
	}
	var urlResp struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wURL.Body.Bytes(), &urlResp); err != nil || len(urlResp.Data) != 1 {
		t.Fatalf("unexpected url response: %s", wURL.Body.String())
	}
	localURL := urlResp.Data[0].URL
	if !strings.HasPrefix(localURL, "http://127.0.0.1:4141/v1/images/files/") {
		t.Fatalf("expected local gateway URL, got %q", localURL)
	}
	fileID := strings.TrimPrefix(localURL, "http://127.0.0.1:4141/v1/images/files/")

	// Fresh server with empty memory map must still serve the persisted image from disk.
	fresh := &Server{}
	wFile := httptest.NewRecorder()
	fresh.generatedImageFile(wFile, httptest.NewRequest(http.MethodGet, "/v1/images/files/"+fileID, nil))
	if wFile.Code != http.StatusOK {
		t.Fatalf("persisted file GET status = %d, want 200", wFile.Code)
	}
	if gotCT := wFile.Header().Get("Content-Type"); gotCT != "image/png" {
		t.Fatalf("persisted file Content-Type = %q, want image/png", gotCT)
	}
	if !bytes.Equal(wFile.Body.Bytes(), testMinimalPNG) {
		t.Fatalf("persisted file bytes mismatch: got %d bytes", wFile.Body.Len())
	}

	// 2. b64_json response_format -> returns decodable PNG bytes
	reqB64 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/images/generations", strings.NewReader(`{"model":"flux-4","prompt":"a blue cup","size":"1024x1024","response_format":"b64_json"}`))
	wB64 := httptest.NewRecorder()
	s.imageGenerations(wB64, reqB64)
	if wB64.Code != http.StatusOK {
		t.Fatalf("b64 generation status = %d body=%s", wB64.Code, wB64.Body.String())
	}
	var b64Resp struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wB64.Body.Bytes(), &b64Resp); err != nil || len(b64Resp.Data) != 1 {
		t.Fatalf("unexpected b64 response: %s", wB64.Body.String())
	}
	decoded, err := base64.StdEncoding.DecodeString(b64Resp.Data[0].B64)
	if err != nil || !bytes.Equal(decoded, testMinimalPNG) {
		t.Fatalf("decoded b64_json mismatch err=%v len=%d", err, len(decoded))
	}
}

func TestImageDiskStorePrunesExpiredAndExcessFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	// Create 1 expired file + (maxGeneratedImages + 3) fresh files.
	expiredPath := filepath.Join(dir, "00000000-0000-0000-0000-000000000000.png")
	if err := os.WriteFile(expiredPath, testMinimalPNG, 0600); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-(generatedImageTTL + time.Hour))
	_ = os.Chtimes(expiredPath, oldTime, oldTime)

	for i := 0; i < maxGeneratedImages+3; i++ {
		p := filepath.Join(dir, fmt.Sprintf("img-%04d.png", i))
		if err := os.WriteFile(p, testMinimalPNG, 0600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-time.Duration(maxGeneratedImages+3-i) * time.Second)
		_ = os.Chtimes(p, mt, mt)
	}

	pruneGeneratedImageDisk(dir, now)

	if _, err := os.Stat(expiredPath); !os.IsNotExist(err) {
		t.Fatalf("expired image was not removed")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != maxGeneratedImages {
		t.Fatalf("remaining disk image count = %d, want %d", len(entries), maxGeneratedImages)
	}
}

func TestChatCompletionsStreamAndNonStreamMaterializeDesignerImages(t *testing.T) {
	designerURL := "https://designerapp.officeapps.live.com/designerapp/document.ashx?path=/xyz/chat-img.png&dcHint=EastUS"
	s, _ := newMockStreamHubImageServer(t, designerURL)
	downloads := installDesignerImageDownloadMock(t, designerURL)

	// 1. Streaming /v1/chat/completions
	streamReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true,"metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"draw a cat"}]}`))
	wStream := httptest.NewRecorder()
	s.openaiChat(wStream, streamReq)
	if wStream.Code != http.StatusOK {
		t.Fatalf("stream status = %d body=%s", wStream.Code, wStream.Body.String())
	}
	streamBody := wStream.Body.String()
	if strings.Contains(streamBody, "data:image/") {
		t.Fatalf("stream response must not inline base64 data URIs: %s", streamBody)
	}
	if strings.Contains(streamBody, "designerapp.officeapps.live.com") {
		t.Fatalf("stream response must not leak raw Designer URL: %s", streamBody)
	}
	if !strings.Contains(streamBody, "![Generated Image](http://127.0.0.1:4141/v1/images/files/") {
		t.Fatalf("stream response missing local Markdown image link: %s", streamBody)
	}
	if !strings.Contains(streamBody, `"images":["http://127.0.0.1:4141/v1/images/files/`) {
		t.Fatalf("stream finish chunk missing m365.images local URL: %s", streamBody)
	}

	// 2. Non-streaming /v1/chat/completions
	nonStreamReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":false,"metadata":{"copilot_temp_session":true},"messages":[{"role":"user","content":"draw a dog"}]}`))
	wNonStream := httptest.NewRecorder()
	s.openaiChat(wNonStream, nonStreamReq)
	if wNonStream.Code != http.StatusOK {
		t.Fatalf("non-stream status = %d body=%s", wNonStream.Code, wNonStream.Body.String())
	}
	nsBody := wNonStream.Body.String()
	if strings.Contains(nsBody, "data:image/") {
		t.Fatalf("non-stream response must not inline base64 data URIs: %s", nsBody)
	}
	if strings.Contains(nsBody, "designerapp.officeapps.live.com") {
		t.Fatalf("non-stream response must not leak raw Designer URL: %s", nsBody)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content []map[string]any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		M365 struct {
			Images []string `json:"images"`
		} `json:"m365"`
	}
	if err := json.Unmarshal(wNonStream.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("failed to parse non-stream response: %v body=%s", err, nsBody)
	}
	if len(parsed.M365.Images) != 1 || !strings.HasPrefix(parsed.M365.Images[0], "http://127.0.0.1:4141/v1/images/files/") {
		t.Fatalf("unexpected m365.images: %+v", parsed.M365.Images)
	}
	if len(parsed.Choices) != 1 || len(parsed.Choices[0].Message.Content) != 2 {
		t.Fatalf("expected text + image_url multipart content, got %+v", parsed.Choices)
	}
	imgPart, _ := parsed.Choices[0].Message.Content[1]["image_url"].(map[string]any)
	if imgPart["url"] != parsed.M365.Images[0] {
		t.Fatalf("image_url = %v, want %s", imgPart["url"], parsed.M365.Images[0])
	}
	if downloads.Load() != 2 {
		t.Fatalf("expected 2 Designer downloads (stream + non-stream), got %d", downloads.Load())
	}

	// Verify the returned local URL serves the PNG bytes.
	fileID := strings.TrimPrefix(parsed.M365.Images[0], "http://127.0.0.1:4141/v1/images/files/")
	wFile := httptest.NewRecorder()
	s.generatedImageFile(wFile, httptest.NewRequest(http.MethodGet, "/v1/images/files/"+fileID, nil))
	if wFile.Code != http.StatusOK || !bytes.Equal(wFile.Body.Bytes(), testMinimalPNG) {
		t.Fatalf("GET local file failed status=%d len=%d", wFile.Code, wFile.Body.Len())
	}
}
