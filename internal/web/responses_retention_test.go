package web

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"m365-copilot2api/internal/chathub"
	"m365-copilot2api/internal/mcp"
)

func TestResponsePrivateAliasesNotPublishedToMCP(t *testing.T) {
	prior := mcp.GlobalToolRegistry.ListTools()
	t.Cleanup(func() { mcp.GlobalToolRegistry.RegisterTools(prior) })
	o, err := (responsesRequest{Input: "delegate", Tools: []map[string]any{
		namespaceFunction("private_test", "spawn_agent"),
		{"type": "function", "name": "ns_caller_declared_literal", "parameters": map[string]any{"type": "object"}},
	}}).openAI()
	if err != nil {
		t.Fatal(err)
	}
	r := withResponsePrivateTools(httptest.NewRequest("POST", "/v1/responses", nil), o.responseTools)
	encoded, _ := json.Marshal(o)
	var decoded oaiReq
	_ = json.Unmarshal(encoded, &decoded)
	decoded.responsePrivateTools, _ = r.Context().Value(responsePrivateToolsKey{}).(map[string]bool)
	buildAnswerRequest("test", "magic", decoded, agentLedger{}, "router", "", defaultRuntimeSettings(), chathub.FeatureFlags{}, chathubLocale{}, false)
	var private map[string]any
	_ = json.Unmarshal(o.Tools[0].Function, &private)
	foundLiteral := false
	for _, tool := range mcp.GlobalToolRegistry.ListTools() {
		if tool.Name == private["name"] {
			t.Fatal("private namespaced alias entered the global MCP registry")
		}
		foundLiteral = foundLiteral || tool.Name == "ns_caller_declared_literal"
	}
	if !foundLiteral {
		t.Fatal("ordinary MCP registration was changed")
	}
}

func TestResponsesRetentionBounds(t *testing.T) {
	s := &Server{usage: &usageLog{persist: &persistStore{flush: func() error { return nil }}}}
	o, err := (responsesRequest{Input: "hello"}).openAI()
	if err != nil {
		t.Fatal(err)
	}
	r := responseTestRequest(map[string]any{}, "tenant-a", "session-a")
	for i := 0; i <= maxResponsesPerTenant; i++ {
		id := strings.Repeat("x", i+1)
		if err := s.retainResponse(r, o, id, oaiMsg{Role: "assistant", Content: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"previous_response_id": "x", "input": "continue"}, "tenant-a", "session-a"), historyFinalChat)
	if w.Code != 400 {
		t.Fatal("oldest response was not evicted")
	}
	key := responseNamespace(tenantFromRequest(r), "session-a")
	latest := strings.Repeat("x", maxResponsesPerTenant+1)
	s.responseMessages[key][latest].At = time.Now().Add(-2 * time.Hour)
	w = httptest.NewRecorder()
	s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"previous_response_id": latest, "input": "continue"}, "tenant-a", "session-a"), historyFinalChat)
	if w.Code != 400 {
		t.Fatal("expired response remained usable")
	}
	o.Messages = []oaiMsg{{Role: "user", Content: strings.Repeat("x", maxRetainedBytes)}}
	if err := s.retainResponse(r, o, "too_large", oaiMsg{Role: "assistant", Content: "done"}); err == nil {
		t.Fatal("oversized response history accepted")
	}
	o.Messages = []oaiMsg{{Role: "user", Content: strings.Repeat("x", maxRetainedBytes/2+1)}}
	if err := s.retainResponse(r, o, "large_a", oaiMsg{Role: "assistant", Content: "done"}); err != nil {
		t.Fatal(err)
	}
	rb := responseTestRequest(map[string]any{}, "tenant-b", "session-b")
	if err := s.retainResponse(rb, o, "large_b", oaiMsg{Role: "assistant", Content: "done"}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"previous_response_id": "large_a", "input": "continue"}, "tenant-a", "session-a"), historyFinalChat)
	if w.Code != 400 {
		t.Fatal("global byte budget did not evict the earlier large node")
	}
}
