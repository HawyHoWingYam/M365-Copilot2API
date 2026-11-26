package web

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func namespaceFunction(namespace, name string) map[string]any {
	return map[string]any{
		"type": "namespace", "name": namespace, "description": "Client collaboration tools",
		"tools": []any{map[string]any{
			"type": "function", "name": name, "description": "Start a child agent",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"message": map[string]any{"type": "string"}}, "required": []any{"message"}},
		}},
	}
}

func TestResponsesNamespaceOutputIdentity(t *testing.T) {
	r := responsesRequest{Input: "delegate", Tools: []map[string]any{namespaceFunction("multi_agent_v1", "spawn_agent")}}
	o, err := r.openAI()
	if err != nil {
		t.Fatal(err)
	}
	var fn map[string]any
	_ = json.Unmarshal(o.Tools[0].Function, &fn)
	arguments := `{ "message" : "read only" }`
	src := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"tool_calls": []any{map[string]any{"id": "call_child", "type": "function", "function": map[string]any{"name": fn["name"], "arguments": arguments}}}}}}}
	for _, stream := range []bool{false, true} {
		w := httptest.NewRecorder()
		writeResponsesResult(w, "m", stream, src, o.responseTools)
		var items []map[string]any
		if stream {
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				var event map[string]any
				_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event)
				if item, ok := event["item"].(map[string]any); ok {
					items = append(items, item)
				}
			}
		} else {
			var body struct {
				Output []map[string]any `json:"output"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			items = body.Output
		}
		if len(items) == 0 {
			t.Fatalf("stream=%t: no output items", stream)
		}
		for _, item := range items {
			if item["namespace"] != "multi_agent_v1" || item["name"] != "spawn_agent" || item["call_id"] != "call_child" {
				t.Fatalf("stream=%t: client tool identity not restored: %#v", stream, item)
			}
			if item["status"] == "completed" && item["arguments"] != arguments {
				t.Fatal("argument bytes changed")
			}
		}
	}
}

func TestResponsesNamespaceReplayBatch(t *testing.T) {
	arguments := `{ "message" : "same task" }`
	r := responsesRequest{Tools: []map[string]any{namespaceFunction("a", "spawn_agent"), namespaceFunction("b", "spawn_agent")}, Input: []any{
		map[string]any{"type": "message", "role": "user", "content": "delegate"},
		map[string]any{"type": "function_call", "namespace": "a", "name": "spawn_agent", "call_id": "call_a", "arguments": arguments},
		map[string]any{"type": "function_call", "namespace": "b", "name": "spawn_agent", "call_id": "call_b", "arguments": arguments},
		map[string]any{"type": "function_call_output", "call_id": "call_a", "output": "child a"},
		map[string]any{"type": "function_call_output", "call_id": "call_b", "output": "child b"},
	}}
	o, err := r.openAI()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateToolConversation(o.Messages); err != nil {
		t.Fatalf("parallel call replay rejected: %v", err)
	}
	calls := o.Messages[1].ToolCalls
	if len(calls) != 2 {
		t.Fatalf("want one assistant call batch, got %#v", o.Messages)
	}
	for i, call := range calls {
		var declaration map[string]any
		_ = json.Unmarshal(o.Tools[i].Function, &declaration)
		function := call["function"].(map[string]any)
		if function["name"] != declaration["name"] || function["arguments"] != arguments {
			t.Fatalf("replay changed identity or argument bytes: %#v", function)
		}
	}
	r.Input.([]any)[3].(map[string]any)["namespace"] = "b"
	if _, err := r.openAI(); err == nil {
		t.Fatal("mismatched tool result namespace accepted")
	}
}

func TestResponsesNamespaceCollisionsAndChoices(t *testing.T) {
	tools := []map[string]any{namespaceFunction("a", "spawn_agent"), namespaceFunction("b", "spawn_agent"), {"type": "function", "name": "spawn_agent", "parameters": map[string]any{"type": "object"}}}
	first, err := (responsesRequest{Input: "inspect", Tools: tools}).openAI()
	if err != nil {
		t.Fatal(err)
	}
	reversed, err := (responsesRequest{Input: "inspect", Tools: []map[string]any{tools[2], tools[1], tools[0]}}).openAI()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for i, tool := range first.Tools {
		var a, b map[string]any
		_ = json.Unmarshal(tool.Function, &a)
		_ = json.Unmarshal(reversed.Tools[2-i].Function, &b)
		name := a["name"].(string)
		if a["name"] != b["name"] || names[name] || len(name) > 64 {
			t.Fatalf("unstable or colliding internal name: %q", name)
		}
		names[name] = true
	}
	if _, err := (responsesRequest{Input: "inspect", Tools: tools, ToolChoice: map[string]any{"type": "function", "name": "spawn_agent"}}).openAI(); err == nil {
		t.Fatal("ambiguous named choice accepted")
	}
	if _, err := (responsesRequest{Input: "inspect", Tools: tools[:1], ToolChoice: map[string]any{"type": "function", "name": "spawn_agent"}}).openAI(); err != nil {
		t.Fatalf("unambiguous choice rejected: %v", err)
	}
	duplicate := namespaceFunction("a", "spawn_agent")
	duplicate["tools"].([]any)[0].(map[string]any)["description"] = "different definition"
	if _, err := (responsesRequest{Input: "inspect", Tools: []map[string]any{tools[0], duplicate}}).openAI(); err == nil {
		t.Fatal("conflicting duplicate accepted")
	}
	if _, err := (responsesRequest{Input: "inspect", Tools: []map[string]any{tools[0], tools[0]}}).openAI(); err != nil {
		t.Fatalf("identical duplicate rejected: %v", err)
	}
	var alias map[string]any
	_ = json.Unmarshal(first.Tools[0].Function, &alias)
	collision := map[string]any{"type": "function", "name": alias["name"], "parameters": map[string]any{"type": "object"}}
	if _, err := (responsesRequest{Input: "inspect", Tools: []map[string]any{tools[0], collision}}).openAI(); err == nil {
		t.Fatal("caller name collided with a private alias")
	}
}

func TestResponsesExecAndCollaborationCoexist(t *testing.T) {
	r := responsesRequest{Input: "delegate", Tools: []map[string]any{
		{"type": "custom", "name": "exec", "format": map[string]any{"type": "grammar"}},
		namespaceFunction("multi_agent_v1", "spawn_agent"),
		namespaceFunction("collaboration", "wait_agent"),
		{"type": "function", "name": "m365_search"},
	}}
	o, err := r.openAI()
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Tools) != 3 || o.Tools[0].Type != "custom" {
		t.Fatalf("custom exec swallowed collaboration or exposed native tools: %#v", o.Tools)
	}
	if !strings.Contains(o.Messages[0].Content.(string), "Never use") {
		t.Fatal("execution restriction removed")
	}
	for _, tool := range o.Tools {
		var function map[string]any
		_ = json.Unmarshal(tool.Function, &function)
		if function["name"] == "m365_search" {
			t.Fatal("native tool exposed")
		}
	}
}

func TestResponsesTypedChoiceDistinguishesCustomAndFunction(t *testing.T) {
	tools := []map[string]any{{"type": "custom", "name": "exec"}, namespaceFunction("collaboration", "exec")}
	for _, kind := range []string{"custom", "function"} {
		o, err := (responsesRequest{Input: "invoke", Tools: tools, ToolChoice: map[string]any{"type": kind, "name": "exec"}}).openAI()
		if err != nil {
			t.Fatalf("typed %s choice was treated as ambiguous: %v", kind, err)
		}
		name := o.ToolChoice.(map[string]any)["name"].(string)
		matched := false
		for _, tool := range o.Tools {
			var function map[string]any
			_ = json.Unmarshal(tool.Function, &function)
			if function["name"] == name {
				matched = true
				if tool.Type != kind {
					t.Fatalf("forced %s choice selected %s", kind, tool.Type)
				}
			}
		}
		if !matched {
			t.Fatal("typed choice did not identify a declared tool")
		}
	}
}

func TestResponsesTopLevelNamespacesPreserveTools(t *testing.T) {
	for _, namespace := range []string{"multi_agent_v1", "collaboration"} {
		t.Run(namespace, func(t *testing.T) {
			r := responsesRequest{Input: "Delegate a read-only task", Tools: []map[string]any{
				namespaceFunction(namespace, "spawn_agent"),
				{"type": "function", "name": "shell", "parameters": map[string]any{"type": "object"}},
			}}
			o, err := r.openAI()
			if err != nil {
				t.Fatal(err)
			}
			if len(o.Tools) != 2 {
				t.Fatalf("namespace and shell tools must both survive: got %d tools", len(o.Tools))
			}
			var fn map[string]any
			if err := json.Unmarshal(o.Tools[0].Function, &fn); err != nil {
				t.Fatal(err)
			}
			parameters, _ := fn["parameters"].(map[string]any)
			properties, _ := parameters["properties"].(map[string]any)
			if properties["message"] == nil {
				t.Fatal("namespace tool lost its original parameter schema")
			}
		})
	}
}
