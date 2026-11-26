package web

import (
	"encoding/json"
	"m365-copilot2api/internal/chathub"
	"strings"
	"testing"
)

func TestCompatMetadataHidesEventsByDefault(t *testing.T) {
	t.Setenv("M365_INCLUDE_UPSTREAM_EVENTS", "")
	res := chathub.Result{ConversationID: "conv", SessionID: "sess", RequestID: "req", Events: []json.RawMessage{json.RawMessage(`{"secret":"internal"}`)}}
	m := compatM365Metadata(res)
	if _, ok := m["events"]; ok {
		t.Fatal("upstream events exposed by default")
	}
	if m["conversationId"] != "conv" || m["usage_source"] != "unavailable_from_chathub" {
		t.Fatalf("metadata=%#v", m)
	}
}

func TestCompatMetadataReportsModelRoute(t *testing.T) {
	t.Setenv("M365_INCLUDE_UPSTREAM_EVENTS", "")
	metadata := compatM365Metadata(chathub.Result{}, modelRoute("gpt-6.1-sol", "Gpt_61_Sol_Reasoning", ""))
	route, ok := metadata["model_route"].(map[string]any)
	if !ok || route["requested_model"] != "gpt-6.1-sol" || route["upstream_tone"] != "Gpt_61_Sol_Reasoning" || route["verification"] != "unverified" {
		t.Fatalf("model route metadata=%#v", metadata["model_route"])
	}
	if route["upstream_model"] != nil {
		t.Fatalf("unverified metadata fabricated upstream model: %#v", route)
	}
}

func TestCompatMetadataEventsAreExplicitOptIn(t *testing.T) {
	t.Setenv("M365_INCLUDE_UPSTREAM_EVENTS", "true")
	res := chathub.Result{Events: []json.RawMessage{json.RawMessage(`{"type":1}`)}}
	if _, ok := compatM365Metadata(res)["events"]; !ok {
		t.Fatal("opt-in events missing")
	}
}

func TestNamedToolChoiceModeIsStable(t *testing.T) {
	choice := map[string]any{"name": "weather"}
	if got := normalizedToolChoiceMode(choice); got != "named:weather" {
		t.Fatalf("mode=%q", got)
	}
	p := modelToolRouterPrompt("request", testTools(), choice)
	if !strings.Contains(p, "MODE: named:weather") || strings.Contains(p, "map[name:") {
		t.Fatalf("prompt=%s", p)
	}
}
