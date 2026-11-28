package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"m365-copilot2api/internal/chathub"
)

func responseTestRequest(body map[string]any, tenant, session string) *http.Request {
	encoded, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(encoded)))
	r.Header.Set("Authorization", "Bearer "+tenant)
	r.Header.Set(sessionHeaderName, session)
	return r
}

func responseTestResult(t *testing.T, w *httptest.ResponseRecorder, stream bool) (map[string]any, []map[string]any) {
	t.Helper()
	var result map[string]any
	var events []map[string]any
	if !stream {
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result, events
	}
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
		if event["type"] == "response.completed" || event["type"] == "response.failed" {
			result, _ = event["response"].(map[string]any)
		}
	}
	if result == nil {
		t.Fatalf("missing terminal response: %s", w.Body.String())
	}
	return result, events
}

func TestResponsesRejectsMissingCallIdentity(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "")
	for _, stream := range []bool{false, true} {
		s := &Server{usage: &usageLog{persist: &persistStore{flush: func() error { return nil }}}}
		w := httptest.NewRecorder()
		s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"model": "m", "stream": stream, "input": "delegate", "tools": []any{namespaceFunction("multi_agent_v1", "spawn_agent")}}, "tenant-a", "session-a"), func(w http.ResponseWriter, r *http.Request) {
			var request oaiReq
			_ = json.NewDecoder(r.Body).Decode(&request)
			var function map[string]any
			_ = json.Unmarshal(request.Tools[0].Function, &function)
			_ = writeToolResponse(w, "chat_test", "m", stream, false, []detectedToolCall{{Name: function["name"].(string), Type: "function", Arguments: json.RawMessage(`{}`)}}, chathub.Result{})
		})
		result, _ := responseTestResult(t, w, stream)
		if result["status"] == "completed" || len(s.responseMessages) != 0 {
			t.Fatalf("stream=%t: malformed call retained as success: %s", stream, w.Body.String())
		}
	}
}

func seedResponseHistory(t *testing.T, stream bool) (*Server, string) {
	t.Helper()
	t.Setenv("M365_STRICT_MODEL", "")
	s := &Server{usage: &usageLog{persist: &persistStore{flush: func() error { return nil }}}}
	w := httptest.NewRecorder()
	s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"model": "m", "stream": stream, "input": "delegate", "tools": []any{namespaceFunction("multi_agent_v1", "spawn_agent")}}, "tenant-a", "session-a"), func(w http.ResponseWriter, r *http.Request) {
		var request oaiReq
		_ = json.NewDecoder(r.Body).Decode(&request)
		var function map[string]any
		_ = json.Unmarshal(request.Tools[0].Function, &function)
		_ = writeToolResponse(w, "chat_test", "m", stream, false, []detectedToolCall{{ID: "call_child", Name: function["name"].(string), Type: "function", Arguments: json.RawMessage(`{"message":"read marker"}`)}}, chathub.Result{})
	})
	response, _ := responseTestResult(t, w, stream)
	return s, response["id"].(string)
}

func historyFinalChat(w http.ResponseWriter, r *http.Request) {
	jsonOut(w, map[string]any{"id": "chat_done", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "child completed"}}}})
}

func TestResponsesInvalidResultsDoNotConsumeParent(t *testing.T) {
	cases := []map[string]any{
		{"type": "function_call_output", "call_id": "unknown", "output": "no"},
		{"type": "function_call_output", "call_id": "call_child", "namespace": "other", "output": "no"},
		{"type": "function_call_output", "call_id": "call_child", "name": "wrong_tool", "output": "no"},
		{"type": "custom_tool_call_output", "call_id": "call_child", "output": "no"},
	}
	for i, invalid := range cases {
		s, id := seedResponseHistory(t, true)
		bad := httptest.NewRecorder()
		s.responsesWithChatHandler(bad, responseTestRequest(map[string]any{"previous_response_id": id, "input": []any{invalid}}, "tenant-a", "session-a"), historyFinalChat)
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("case %d: accepted invalid association: %s", i, bad.Body.String())
		}
		good := httptest.NewRecorder()
		s.responsesWithChatHandler(good, responseTestRequest(map[string]any{"previous_response_id": id, "input": []any{map[string]any{"type": "function_call_output", "call_id": "call_child", "output": "ok"}}}, "tenant-a", "session-a"), historyFinalChat)
		if good.Code != http.StatusOK {
			t.Fatalf("invalid association consumed parent: %s", good.Body.String())
		}
	}
}

func TestResponsesHistoryOwnershipAndSingleConsumption(t *testing.T) {
	s, id := seedResponseHistory(t, true)
	body := map[string]any{"previous_response_id": id, "input": []any{map[string]any{"type": "function_call_output", "call_id": "call_child", "output": "ok"}}}
	for _, owner := range [][2]string{{"tenant-b", "session-a"}, {"tenant-a", "session-b"}} {
		w := httptest.NewRecorder()
		s.responsesWithChatHandler(w, responseTestRequest(body, owner[0], owner[1]), historyFinalChat)
		if w.Code != http.StatusBadRequest {
			t.Fatal("cross-owner continuation accepted")
		}
	}
	for _, want := range []int{http.StatusOK, http.StatusConflict} {
		w := httptest.NewRecorder()
		s.responsesWithChatHandler(w, responseTestRequest(body, "tenant-a", "session-a"), historyFinalChat)
		if w.Code != want {
			t.Fatalf("continuation status=%d want=%d: %s", w.Code, want, w.Body.String())
		}
	}
}

func TestResponsesStreamingErrorsDoNotRetainSuccess(t *testing.T) {
	for _, panicAfterText := range []bool{false, true} {
		s := &Server{}
		w := httptest.NewRecorder()
		s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"stream": true, "input": "hello"}, "tenant-a", "session-a"), func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
			if panicAfterText {
				panic("synthetic upstream failure")
			}
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"synthetic failure\"}}\n\n")
		})
		response, _ := responseTestResult(t, w, true)
		if response["status"] != "failed" || len(s.responseMessages) != 0 {
			t.Fatal("failed stream retained as a successful response")
		}
	}
}

func TestResponsesHistoricalToolsAreNotCallable(t *testing.T) {
	s, id := seedResponseHistory(t, true)
	w := httptest.NewRecorder()
	s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"stream": true, "previous_response_id": id, "input": []any{map[string]any{"type": "function_call_output", "call_id": "call_child", "output": "ok"}}}, "tenant-a", "session-a"), func(w http.ResponseWriter, r *http.Request) {
		var request oaiReq
		_ = json.NewDecoder(r.Body).Decode(&request)
		if len(request.Tools) != 0 {
			t.Error("history reintroduced callable tools")
		}
		function := request.Messages[1].ToolCalls[0]["function"].(map[string]any)
		_ = writeToolResponse(w, "chat_test", "m", true, false, []detectedToolCall{{ID: "call_unauthorized", Name: function["name"].(string), Type: "function", Arguments: json.RawMessage(`{}`)}}, chathub.Result{})
	})
	response, _ := responseTestResult(t, w, true)
	if response["status"] != "failed" {
		t.Fatalf("historical tool executed without current declaration: %s", w.Body.String())
	}
}

func TestResponsesLiveCustomNamespaceInput(t *testing.T) {
	s := &Server{usage: &usageLog{persist: &persistStore{flush: func() error { return nil }}}}
	input := "console.log(\"marker\")\n"
	arguments, _ := json.Marshal(map[string]any{"input": input})
	w := httptest.NewRecorder()
	s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"stream": true, "input": "inspect", "tools": []any{map[string]any{"type": "namespace", "name": "functions", "tools": []any{map[string]any{"type": "custom", "name": "exec"}}}}}, "tenant-a", "session-a"), func(w http.ResponseWriter, r *http.Request) {
		var request oaiReq
		_ = json.NewDecoder(r.Body).Decode(&request)
		var function map[string]any
		_ = json.Unmarshal(request.Tools[0].Function, &function)
		_ = writeToolResponse(w, "chat_test", "m", true, false, []detectedToolCall{{ID: "call_exec", Name: function["name"].(string), Type: "function", Arguments: arguments}}, chathub.Result{})
	})
	result, events := responseTestResult(t, w, true)
	item := result["output"].([]any)[0].(map[string]any)
	if item["type"] != "custom_tool_call" || item["namespace"] != "functions" || item["name"] != "exec" || item["input"] != input {
		t.Fatalf("custom identity/input lost: %#v", item)
	}
	var deltas strings.Builder
	for _, event := range events {
		if event["type"] == "response.output_item.added" && event["item"].(map[string]any)["input"] != "" {
			t.Fatal("input duplicated in added item")
		}
		if event["type"] == "response.custom_tool_call_input.delta" {
			deltas.WriteString(event["delta"].(string))
		}
	}
	if deltas.String() != input {
		t.Fatalf("custom input deltas corrupted: %q", deltas.String())
	}
	continued := httptest.NewRecorder()
	s.responsesWithChatHandler(continued, responseTestRequest(map[string]any{"previous_response_id": result["id"], "input": []any{map[string]any{"type": "custom_tool_call_output", "call_id": "call_exec", "namespace": "functions", "name": "exec", "output": "marker"}}}, "tenant-a", "session-a"), historyFinalChat)
	if continued.Code != http.StatusOK || !strings.Contains(continued.Body.String(), "child completed") {
		t.Fatalf("namespaced custom output continuation failed: %s", continued.Body.String())
	}
}

func TestResponsesConcurrentContinuationConsumesOnce(t *testing.T) {
	s, id := seedResponseHistory(t, true)
	body := map[string]any{"previous_response_id": id, "input": []any{map[string]any{"type": "function_call_output", "call_id": "call_child", "output": "ok"}}}
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			w := httptest.NewRecorder()
			s.responsesWithChatHandler(w, responseTestRequest(body, "tenant-a", "session-a"), historyFinalChat)
			results <- w.Code
		}()
	}
	codes := map[int]int{}
	codes[<-results]++
	codes[<-results]++
	if codes[http.StatusOK] != 1 || codes[http.StatusConflict] != 1 {
		t.Fatalf("concurrent requests consumed one parent more than once: %v", codes)
	}
}

func TestResponsesIncompleteStreamNotRetained(t *testing.T) {
	s := &Server{}
	w := httptest.NewRecorder()
	s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"stream": true, "input": "hello"}, "tenant-a", "session-a"), func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
	})
	response, _ := responseTestResult(t, w, true)
	if response["status"] != "failed" || len(s.responseMessages) != 0 {
		t.Fatal("incomplete upstream stream retained as success")
	}
}

func TestResponsesCancellationUnblocksStream(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := responseTestRequest(map[string]any{"stream": true, "input": "hello"}, "tenant-a", "session-a").WithContext(ctx)
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	go func() {
		s.responsesWithChatHandler(httptest.NewRecorder(), request, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		})
		close(finished)
	}()
	<-started
	cancel()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("cancelled stream remained blocked on upstream")
	}
	if len(s.responseMessages) != 0 {
		t.Fatal("cancelled stream retained history")
	}
}

type responseCompletionFailWriter struct{ *httptest.ResponseRecorder }

func (w responseCompletionFailWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "response.completed") {
		return 0, errors.New("synthetic disconnected client")
	}
	return w.ResponseRecorder.Write(p)
}

func TestResponsesCompletionWriteFailureRemovesHistory(t *testing.T) {
	s := &Server{}
	w := responseCompletionFailWriter{httptest.NewRecorder()}
	s.responsesWithChatHandler(w, responseTestRequest(map[string]any{"stream": true, "input": "hello"}, "tenant-a", "session-a"), func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n")
	})
	for _, bucket := range s.responseMessages {
		if len(bucket) != 0 {
			t.Fatal("unsent completed response retained history")
		}
	}
}

func TestResponsesLiveNamespaceContinuation(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "")
	for _, firstStream := range []bool{true, false} {
		t.Run(fmt.Sprint(firstStream), func(t *testing.T) {
			s := &Server{usage: &usageLog{persist: &persistStore{flush: func() error { return nil }}}, responseMessages: map[string]map[string]*RespNode{}}
			round := 0
			chat := func(w http.ResponseWriter, r *http.Request) {
				var request oaiReq
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if err := validateToolConversation(request.Messages); err != nil {
					t.Error(err)
				}
				round++
				if round <= 2 {
					if len(request.Tools) != 1 {
						t.Errorf("expected one callable tool, got %d", len(request.Tools))
						return
					}
					var function map[string]any
					_ = json.Unmarshal(request.Tools[0].Function, &function)
					calls := []detectedToolCall{{ID: fmt.Sprintf("call_%d", round), Type: "function", Name: function["name"].(string), Arguments: json.RawMessage(`{ "message" : "read marker" }`)}}
					_ = writeToolResponse(w, "chat_test", "m", request.Stream, false, calls, chathub.Result{})
					return
				}
				jsonOut(w, map[string]any{"id": "chat_final", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "child completed"}}}})
			}
			first := httptest.NewRecorder()
			s.responsesWithChatHandler(first, responseTestRequest(map[string]any{"model": "m", "stream": firstStream, "input": "delegate", "tools": []any{namespaceFunction("multi_agent_v1", "spawn_agent")}}, "tenant-a", "session-a"), chat)
			result, events := responseTestResult(t, first, firstStream)
			output, _ := result["output"].([]any)
			if len(output) != 1 {
				t.Fatalf("missing child call: %#v", result)
			}
			item := output[0].(map[string]any)
			if item["namespace"] != "multi_agent_v1" || item["name"] != "spawn_agent" {
				t.Fatalf("live output lost namespace: %#v", item)
			}
			for _, event := range events {
				if frame, ok := event["item"].(map[string]any); ok {
					if frame["namespace"] != item["namespace"] || frame["name"] != item["name"] || frame["id"] != item["id"] || frame["call_id"] != item["call_id"] {
						t.Fatalf("inconsistent live frame: %#v", frame)
					}
				}
			}
			second := httptest.NewRecorder()
			s.responsesWithChatHandler(second, responseTestRequest(map[string]any{"model": "m", "stream": !firstStream, "previous_response_id": result["id"], "input": []any{map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "child-id"}}, "tools": []any{namespaceFunction("multi_agent_v1", "wait_agent")}}, "tenant-a", "session-a"), chat)
			result, _ = responseTestResult(t, second, !firstStream)
			output, _ = result["output"].([]any)
			if len(output) != 1 || output[0].(map[string]any)["name"] != "wait_agent" {
				t.Fatalf("continuation failed: %s", second.Body.String())
			}
			last := httptest.NewRecorder()
			s.responsesWithChatHandler(last, responseTestRequest(map[string]any{"model": "m", "previous_response_id": result["id"], "input": []any{map[string]any{"type": "function_call_output", "call_id": "call_2", "output": "marker verified"}}}, "tenant-a", "session-a"), chat)
			if last.Code != 200 || !strings.Contains(last.Body.String(), "child completed") || round != 3 {
				t.Fatalf("final round failed: %s", last.Body.String())
			}
		})
	}
}
