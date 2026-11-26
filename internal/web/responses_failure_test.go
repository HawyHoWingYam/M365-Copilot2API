package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResponsesFailurePreservesSafeCause(t *testing.T) {
	for _, tc := range []struct {
		name, wire, wantCode string
		status               int
	}{
		{"inner_http_timeout", `{"error":{"type":"upstream_error","message":"tool router: upstream timed out waiting for the response stream (WS_READ_TIMEOUT)"}}`, "upstream_timeout", http.StatusBadGateway},
		{"inner_http_overloaded", `{"error":{"type":"upstream_error","message":"upstream overload"}}`, "upstream_overloaded", http.StatusServiceUnavailable},
		{"sse_timeout", "data: {\"error\":{\"type\":\"upstream_error\",\"code\":\"upstream_timeout\",\"message\":\"read tcp 10.1.2.3:4443 token=m365_synthetic-secret\"}}\n\ndata: [DONE]\n\n", "upstream_timeout", http.StatusOK},
		{"sse_overloaded", "data: {\"error\":{\"type\":\"upstream_error\",\"code\":\"upstream_overloaded\",\"message\":\"internal route unavailable\"}}\n\ndata: [DONE]\n\n", "upstream_overloaded", http.StatusOK},
		{"sse_retained_binding", "data: {\"error\":{\"type\":\"upstream_error\",\"code\":\"upstream_error\",\"message\":\"upstream request failed " + conversationBindingRetainedNotice + " Retry this same turn using the same client session after addressing the upstream error.\"}}\n\ndata: [DONE]\n\n", "upstream_error", http.StatusOK},
		{"sse_incomplete", "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n", "upstream_incomplete_stream", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{}
			w := httptest.NewRecorder()
			s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"stream": true, "input": "continue after child result"}, "tenant-test", "session-test"), func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.wire)
			})
			response, _ := responseTestResult(t, w, true)
			failure, _ := response["error"].(map[string]any)
			if response["status"] != "failed" || failure["code"] != tc.wantCode {
				t.Fatalf("actual cause lost: %s", w.Body.String())
			}
			if tc.name == "sse_retained_binding" && (!strings.Contains(failure["message"].(string), conversationBindingRetainedNotice) || !strings.Contains(failure["message"].(string), "Retry this same turn")) {
				t.Fatalf("Responses stream failure lost continuation guidance: %v", failure)
			}
			if strings.Contains(w.Body.String(), "10.1.2.3") || strings.Contains(w.Body.String(), "synthetic-secret") {
				t.Fatal("private upstream details leaked")
			}
			if len(s.responseMessages) != 0 {
				t.Fatal("failed response retained as a successful continuation")
			}
		})
	}
}
