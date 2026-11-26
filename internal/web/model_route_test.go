package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnknownModelRejectedByBothAPIs(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	keys := newAPIKeyStore(filepath.Join(t.TempDir(), "keys.json"))
	_, key, err := keys.create("test")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{apiKeys: keys}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", server.openaiChat)
	mux.HandleFunc("/v1/responses", server.responses)
	handler := server.adminMiddleware(mux)
	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"asd","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/chat/completions", `{"model":"asd","stream":true}`},
		{"/v1/responses", `{"model":"asd","input":"hi"}`},
		{"/v1/responses", `{"model":"asd","input":"hi","stream":true}`},
	} {
		r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unknown model: asd") {
			t.Errorf("%s %s: status=%d body=%s", tc.path, tc.body, w.Code, w.Body.String())
		}
	}
}

func TestModelRouteBufferFlushesOnlyAfterVerification(t *testing.T) {
	buffer := newModelRouteBuffer(5)
	if err := buffer.Add("content", "abc"); err != nil {
		t.Fatal(err)
	}
	if err := buffer.Add("reasoning_content", "de"); err != nil {
		t.Fatal(err)
	}
	var got []bufferedModelDelta
	if len(got) != 0 {
		t.Fatal("buffer emitted content before verification")
	}
	if err := buffer.Flush(func(field, text string) error {
		got = append(got, bufferedModelDelta{Field: field, Text: text})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []bufferedModelDelta{{Field: "content", Text: "abc"}, {Field: "reasoning_content", Text: "de"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("flushed chunks=%#v, want %#v", got, want)
	}
	if err := buffer.Add("content", "123456"); err == nil {
		t.Fatal("buffer accepted content beyond its configured limit")
	}
}

func TestModelRouteVerification(t *testing.T) {
	for _, tc := range []struct {
		name, requested, tone, confirmed, want string
	}{
		{"missing_upstream_identity", "gpt-6.1-sol", "Gpt_61_Sol_Reasoning", "", "unverified"},
		{"confirmed", "gpt-6.1-sol", "Gpt_61_Sol_Reasoning", "gpt-6.1-sol", "verified"},
		{"confirmed_case_insensitive", "gpt-6.1-sol", "Gpt_61_Sol_Reasoning", "GPT-6.1-SOL", "verified"},
		{"mismatch", "gpt-6.1-sol", "Gpt_61_Sol_Reasoning", "gpt-5.6-reasoning", "mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := modelRoute(tc.requested, tc.tone, tc.confirmed)
			if got.Verification != tc.want {
				t.Fatalf("verification=%q, want %q", got.Verification, tc.want)
			}
			if got.RequestedModel != tc.requested || got.UpstreamTone != tc.tone {
				t.Fatalf("route metadata lost request/selector: %+v", got)
			}
			if tc.confirmed == "" && got.UpstreamModel != "" {
				t.Fatalf("missing identity was fabricated: %+v", got)
			}
		})
	}
}
