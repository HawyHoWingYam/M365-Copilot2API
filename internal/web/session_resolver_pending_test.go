package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPendingToolCallsPersistAndReloadExactly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("M365_SESSION_CACHE", path)
	sr := openSessionResolver()
	req := tenantReq("pending-owner", "203.0.113.10", "pending-test")
	req.Header.Set(sessionHeaderName, "chat-pending")
	calls := []detectedToolCall{
		{ID: "call_update_1", Name: "update_order", Arguments: json.RawMessage(`{ "order_id": "SO-17", "memo": "changed" }`)},
		{ID: "call_update_2", Name: "confirm_order", Arguments: json.RawMessage(`{"order_id":"SO-17","fields":["memo"]}`)},
	}
	toolCalls := make([]map[string]any, 0, len(calls))
	for _, raw := range toolCallMaps(calls) {
		if call, ok := raw.(map[string]any); ok {
			toolCalls = append(toolCalls, call)
		}
	}
	history := []oaiMsg{
		{Role: "user", Content: "Update and confirm order SO-17"},
		{Role: "assistant", ToolCalls: toolCalls},
	}
	if err := sr.BindPendingToolCalls("session-pending", "conversation-pending", "account-pending", &oaiReq{Messages: history}, calls, req); err != nil {
		t.Fatalf("persist pending calls: %v", err)
	}

	// Opening a fresh resolver models process restart; no extra flush is allowed
	// between recording and reload because BindPendingToolCalls is synchronous.
	reloaded := openSessionResolver()
	owner := tenantFromRequest(req)
	binding, ok := reloaded.GetSession(owner, "chat-pending")
	if !ok {
		t.Fatal("explicit chat binding missing after resolver reload")
	}
	if len(binding.PendingToolCalls) != len(calls) {
		t.Fatalf("reloaded pending calls=%d, want %d: %#v", len(binding.PendingToolCalls), len(calls), binding.PendingToolCalls)
	}
	for i, want := range calls {
		got := binding.PendingToolCalls[i]
		if got.CallID != want.ID || got.Name != want.Name || got.Arguments != string(want.Arguments) {
			t.Errorf("pending[%d]=(%q,%q,%s), want (%q,%q,%s)", i, got.CallID, got.Name, got.Arguments, want.ID, want.Name, want.Arguments)
		}
	}
	if _, ok := reloaded.GetSession(tenantFromRequest(tenantReq("other-owner", "203.0.113.10", "pending-test")), "chat-pending"); ok {
		t.Fatal("pending call leaked across tenant scope")
	}
}

func TestPendingToolCallPersistenceFailureWithholdsResponse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("M365_SESSION_CACHE", path)
	sr := openSessionResolver()
	// Keep this intentionally failing store out of the background persistence loop.
	sr.persist.registered = true
	req := tenantReq("pending-owner", "203.0.113.10", "pending-test")
	req.Header.Set(sessionHeaderName, "chat-pending")
	calls := []detectedToolCall{{ID: "call_write", Name: "update_order", Arguments: json.RawMessage(`{"order_id":"SO-17"}`)}}
	err := sr.BindPendingToolCalls("session-pending", "conversation-pending", "account-pending", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "update"}}}, calls, req)
	if err == nil {
		t.Fatal("expected resolver flush failure")
	}
	if _, ok := sr.GetSession(tenantFromRequest(req), "chat-pending"); ok {
		t.Fatal("failed flush left a phantom pending binding in memory")
	}

	response := httptest.NewRecorder()
	writePendingToolCallPersistenceError(response, nil, err)
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "tool_calls") {
		t.Fatalf("flush failure response must be an error without tool_calls: status=%d body=%s", response.Code, response.Body.String())
	}
	if _, ok := openSessionResolver().GetSession(tenantFromRequest(req), "chat-pending"); ok {
		t.Fatal("failed flush unexpectedly left a reloadable pending binding")
	}
}

func TestBindPendingToolCallsEmptyIsNoop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("M365_SESSION_CACHE", path)
	sr := openSessionResolver()
	req := tenantReq("pending-owner", "203.0.113.10", "pending-test")
	req.Header.Set(sessionHeaderName, "chat-pending")
	if err := sr.BindPendingToolCalls("session-pending", "conversation-pending", "account-pending", &oaiReq{}, nil, req); err != nil {
		t.Fatalf("empty call list should be a no-op: %v", err)
	}
	if _, ok := sr.GetSession(tenantFromRequest(req), "chat-pending"); ok {
		t.Fatal("empty call list created a resolver binding")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("empty call list wrote a resolver file: err=%v", err)
	}
}

func TestPendingReservationBlocksStaleAndOrdinaryBindingUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("M365_SESSION_CACHE", path)
	sr := openSessionResolver()
	req := tenantReq("pending-owner", "203.0.113.10", "pending-test")
	req.Header.Set(sessionHeaderName, "chat-pending")
	call := detectedToolCall{ID: "call_reserved", Name: "update_order", Arguments: json.RawMessage(`{"order_id":"SO-17","memo":"urgent"}`)}
	if err := sr.BindPendingToolCalls("session-original", "conversation-original", "account-original", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "update"}}}, []detectedToolCall{call}, req); err != nil {
		t.Fatal(err)
	}

	// A stale ordinary bind and a stale planner may not replace the account or
	// conversation that owns the newer durable reservation.
	sr.Bind("session-stale", "conversation-stale", "account-stale", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "stale"}}}, "", req)
	stale := detectedToolCall{ID: "call_stale", Name: "delete_order", Arguments: json.RawMessage(`{"order_id":"SO-17"}`)}
	if err := sr.BindPendingToolCalls("session-stale", "conversation-stale", "account-stale", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "stale plan"}}}, []detectedToolCall{stale}, req); !errors.Is(err, errPendingToolCallExists) {
		t.Fatalf("stale planner error=%v, want pending-call conflict", err)
	}

	binding, ok := sr.GetSession(tenantFromRequest(req), "chat-pending")
	if !ok || binding.SessionID != "session-original" || binding.ConversationID != "conversation-original" || binding.AccountID != "account-original" {
		t.Fatalf("stale binding overwrote original owner: binding=%+v ok=%t", binding, ok)
	}
	if len(binding.PendingToolCalls) != 1 || binding.PendingToolCalls[0].CallID != call.ID || binding.PendingToolCalls[0].Name != call.Name {
		t.Fatalf("stale or ordinary bind erased/replaced pending reservation: %+v", binding.PendingToolCalls)
	}
	if reloaded := openSessionResolver(); func() bool {
		persisted, exists := reloaded.GetSession(tenantFromRequest(req), "chat-pending")
		return !exists || persisted.SessionID != binding.SessionID || len(persisted.PendingToolCalls) != 1 || persisted.PendingToolCalls[0].CallID != call.ID
	}() {
		t.Fatal("stale planner changed the durable pending reservation")
	}
}

func TestPendingCallRollbackPreservesConcurrentBindingUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("M365_SESSION_CACHE", path)
	sr := openSessionResolver()
	sr.persist.registered = true
	req := tenantReq("pending-owner", "203.0.113.10", "pending-test")
	req.Header.Set(sessionHeaderName, "chat-pending")
	sr.Bind("session-pending", "conversation-pending", "account-pending", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "before"}}}, "", req)
	if err := sr.persist.flushNowBlocking(); err != nil {
		t.Fatal(err)
	}

	sr.persist.flush = func() error {
		done := make(chan struct{})
		go func() {
			sr.Bind("session-pending", "conversation-pending", "account-pending", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "concurrent update"}}}, "", req)
			close(done)
		}()
		<-done
		return errors.New("simulated flush failure")
	}
	calls := []detectedToolCall{{ID: "call_write", Name: "update_order", Arguments: json.RawMessage(`{"order_id":"SO-17"}`)}}
	if err := sr.BindPendingToolCalls("session-pending", "conversation-pending", "account-pending", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "write"}}}, calls, req); err == nil {
		t.Fatal("expected simulated flush failure")
	}
	binding, ok := sr.GetSession(tenantFromRequest(req), "chat-pending")
	if !ok {
		t.Fatal("rollback discarded the concurrently updated binding")
	}
	if len(binding.PendingToolCalls) != 0 {
		t.Fatalf("rollback retained pending calls: %#v", binding.PendingToolCalls)
	}
	if got := contentToString(binding.ContextHistory[0].Content); got != "concurrent update" {
		t.Fatalf("rollback clobbered concurrent binding update: got %q", got)
	}
}

func TestPendingToolReconciliationRejectsLossyOrOversizedArgumentNormalization(t *testing.T) {
	largePayload := strings.Repeat("x", 64<<10)
	largeArguments := `{"payload":"` + largePayload + `"}`
	tests := []struct {
		name           string
		pendingArgs    string
		echoedArgs     string
		wantUnresolved bool
	}{
		{
			name:           "changed large integer with result",
			pendingArgs:    `{"order_id":9007199254740992}`,
			echoedArgs:     `{"order_id":9007199254740993}`,
			wantUnresolved: true,
		},
		{
			name:        "equivalent numeric spelling with result",
			pendingArgs: `{"order_id":1e2}`,
			echoedArgs:  `{"order_id":100}`,
		},
		{
			name:        "equivalent nested numeric spelling with result",
			pendingArgs: `{"nested":{"values":[1e2]}}`,
			echoedArgs:  `{ "nested" : { "values" : [100] } }`,
		},
		{
			name:           "duplicate keys do not normalize",
			pendingArgs:    `{"order_id":1,"order_id":2}`,
			echoedArgs:     ` {"order_id":1,"order_id":2} `,
			wantUnresolved: true,
		},
		{
			name:           "unpaired escaped surrogates do not normalize",
			pendingArgs:    `{"text":"\ud800","value":1}`,
			echoedArgs:     `{ "value" : 1, "text" : "\ud801" }`,
			wantUnresolved: true,
		},
		{
			name:        "reordered whitespace changed arguments",
			pendingArgs: `{"order_id":9007199254740992,"memo":"urgent"}`,
			echoedArgs:  ` { "memo" : "urgent", "order_id" : 9007199254740992 } `,
		},
		{
			name:           "oversized reformatted arguments remain exact only",
			pendingArgs:    largeArguments,
			echoedArgs:     `{ "payload" : "` + largePayload + `" }`,
			wantUnresolved: true,
		},
		{
			name:        "oversized exact arguments retain fast match",
			pendingArgs: largeArguments,
			echoedArgs:  largeArguments,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.json")
			t.Setenv("M365_SESSION_CACHE", path)
			sr := openSessionResolver()
			req := tenantReq("pending-owner", "203.0.113.10", "pending-test")
			req.Header.Set(sessionHeaderName, "chat-pending")
			call := detectedToolCall{ID: "call_reconcile", Name: "update_order", Arguments: json.RawMessage(tt.pendingArgs)}
			if err := sr.BindPendingToolCalls("session-pending", "conversation-pending", "account-pending", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "update order"}}}, []detectedToolCall{call}, req); err != nil {
				t.Fatalf("persist pending call: %v", err)
			}
			messages := []oaiMsg{
				{Role: "assistant", ToolCalls: []map[string]any{{
					"id":       call.ID,
					"function": map[string]any{"name": call.Name, "arguments": tt.echoedArgs},
				}}},
				{Role: "tool", ToolCallID: call.ID, Name: call.Name, Content: "done"},
			}
			err := sr.ReconcileExplicitPendingToolCalls(tenantFromRequest(req), "chat-pending", messages)
			if tt.wantUnresolved {
				if !errors.Is(err, errPendingToolOutcomeUnconfirmed) {
					t.Fatalf("reconcile error=%v, want unconfirmed pending outcome", err)
				}
			} else if err != nil {
				t.Fatalf("reconcile equivalent arguments: %v", err)
			}

			checkPending := func(resolver *sessionResolver) {
				t.Helper()
				binding, ok := resolver.GetSession(tenantFromRequest(req), "chat-pending")
				if !ok {
					t.Fatal("pending binding missing")
				}
				wantCount := 0
				if tt.wantUnresolved {
					wantCount = 1
				}
				if len(binding.PendingToolCalls) != wantCount {
					t.Fatalf("pending calls=%+v, want count %d", binding.PendingToolCalls, wantCount)
				}
				if tt.wantUnresolved && binding.PendingToolCalls[0].Arguments != tt.pendingArgs {
					t.Fatalf("pending arguments=%q, want original %q", binding.PendingToolCalls[0].Arguments, tt.pendingArgs)
				}
			}
			checkPending(sr)
			checkPending(openSessionResolver())
		})
	}
}

func TestBindPendingWorkIQCreateUpgradeInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("M365_SESSION_CACHE", path)
	sr := openSessionResolver()
	req := tenantReq("workiq-owner", "203.0.113.20", "pi-client")
	call := detectedToolCall{ID: "call_read_1", Name: "read", Arguments: json.RawMessage(`{"path":"README.md"}`)}
	toolCalls := []map[string]any{{
		"id":       call.ID,
		"type":     "function",
		"function": map[string]any{"name": call.Name, "arguments": string(call.Arguments)},
	}}
	turn1History := []oaiMsg{
		{Role: "user", Content: "Read README.md"},
		{Role: "assistant", ToolCalls: toolCalls},
	}
	if err := sr.BindPendingToolCalls(
		"router-sess-1",
		"router-conv-1",
		"acc-1",
		&oaiReq{
			Messages:            turn1History,
			User:                "u-1",
			SessionKey:          "sk-1",
			workIQ:              true,
			pendingWorkIQCreate: true,
		},
		[]detectedToolCall{call},
		req,
	); err != nil {
		t.Fatalf("BindPendingToolCalls: %v", err)
	}

	// Reload from disk to verify pendingWorkIQCreate persists across restart.
	reloaded := openSessionResolver()
	turn2Messages := append(cloneMessages(turn1History), oaiMsg{
		Role:       "tool",
		ToolCallID: call.ID,
		Name:       call.Name,
		Content:    "README body",
	})
	res := reloaded.Resolve(req, &oaiReq{Messages: turn2Messages, workIQ: true})
	if res.IsNew || res.SessionID != "router-sess-1" || res.ConversationID != "router-conv-1" || !res.PendingWorkIQCreate {
		t.Fatalf("Resolve after Turn-1 tool call = %+v, want router-sess-1/router-conv-1 with PendingWorkIQCreate=true", res)
	}
	origBinding, ok := reloaded.GetSession(tenantFromRequest(req), res.SessionID)
	if !ok {
		t.Fatal("missing placeholder binding")
	}

	// Reconcile tool output, then upgrade placeholder in place with real StreamHub Work IQ conversation.
	if err := reloaded.ReconcileResolvedPendingToolCalls(tenantFromRequest(req), res.SessionID, turn2Messages); err != nil {
		t.Fatalf("ReconcileResolvedPendingToolCalls: %v", err)
	}
	reloaded.Bind(
		"streamhub-sess-1",
		"streamhub-conv-1",
		"acc-1",
		&oaiReq{
			Messages:            turn2Messages,
			workIQ:              true,
			pendingWorkIQCreate: false,
			replaceSessionID:    res.SessionID,
		},
		"Summary of README",
		req,
	)

	if sessions := reloaded.ListSessions(); len(sessions) != 1 {
		t.Fatalf("expected 1 session after in-place upgrade (no orphan placeholder), got %d: %+v", len(sessions), sessions)
	}
	turn3Messages := append(cloneMessages(turn2Messages),
		oaiMsg{Role: "assistant", Content: "Summary of README"},
		oaiMsg{Role: "user", Content: "Now check my Outlook emails"},
	)
	res3 := reloaded.Resolve(req, &oaiReq{Messages: turn3Messages, workIQ: true})
	if res3.IsNew || res3.SessionID != "streamhub-sess-1" || res3.ConversationID != "streamhub-conv-1" || res3.PendingWorkIQCreate {
		t.Fatalf("Resolve after upgrade = %+v, want streamhub-sess-1/streamhub-conv-1 with PendingWorkIQCreate=false", res3)
	}
	upgraded, ok := reloaded.GetSession(tenantFromRequest(req), "streamhub-sess-1")
	if !ok {
		t.Fatal("upgraded binding missing under new session ID")
	}
	if !upgraded.CreatedAt.Equal(origBinding.CreatedAt) || upgraded.UserField != "u-1" || upgraded.SessionKey != "sk-1" {
		t.Fatalf("upgrade lost preserved metadata: got=%+v orig=%+v", upgraded, origBinding)
	}
}
