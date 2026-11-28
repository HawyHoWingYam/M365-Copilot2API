package web

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestDebugCapturedBodiesRedactsWorkIQContent(t *testing.T) {
	t.Skip("external Work IQ REST route and debug override commented out in favor of native Sydney WebSocket Work IQ")
	settings := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), v: defaultRuntimeSettings()}
	cfg := settings.get()
	cfg.EnableWorkIQ = true
	settings.v = cfg
	s := &Server{settings: settings}
	output := []byte(`{"choices":[{"message":{"content":"sensitive answer"}}]}`)
	for _, tc := range []struct {
		name string
		path string
		body string
		want bool
	}{
		{"bare auto chat", "/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"sensitive question"}]}`, true},
		{"prefixed auto responses", "/v1/responses", `{"model":"copilot-365/auto","input":"sensitive question"}`, true},
		{"anthropic auto", "/v1/messages", `{"model":"copilot-365/auto","messages":[{"role":"user","content":"sensitive question"}]}`, true},
		{"other model", "/v1/chat/completions", `{"model":"gpt-5.5","messages":[{"role":"user","content":"sensitive question"}]}`, false},
		{"malformed auto route body", "/v1/chat/completions", `not-json`, true},
		{"other endpoint", "/v1/images", `{"model":"auto"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", tc.path, nil)
			client, gateway := debugCapturedBodies(s, r, []byte(tc.body), output)
			encoded := mustJSON(map[string]any{"client": client, "gateway": gateway})
			if strings.Contains(encoded, "sensitive") == tc.want {
				t.Fatalf("redaction=%t, want %t: %s", !strings.Contains(encoded, "sensitive"), tc.want, encoded)
			}
			if tc.want && !strings.Contains(encoded, "redacted") {
				t.Fatalf("redaction marker missing: %s", encoded)
			}
		})
	}
}
