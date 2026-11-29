# Design

## Context

In `internal/web/server.go` (introduced in commit `938da7a` for native FluxV4 StreamHub Work IQ):
1. `routerBoundRequest` (lines 2658–2667) intentionally sends tool-routing JSON classification prompts over ephemeral legacy Chathub (`agent=web`, `ConversationID: ""`, `SessionID: ""`, `DisableMemory: true`, `WorkIQ: false`) so routing prompts do not pollute Work IQ answers (enforced by `TestSydneyWorkIQToolRouterDoesNotPolluteStreamHubAnswer`).
2. However, when the router selects one or more tools, `persistToolCallBinding(routeRes, calls)` (lines 2675–2707, called at lines 2759, 3385, 3414) unconditionally binds `sessionResolver`, `userSessions`, and `sessions` to `routeRes.ConversationID` — which is a throwaway Chathub `agent=web` conversation ID rather than the active StreamHub `agent=work` conversation ID.
3. Because sending a Chathub `agent=web` conversation ID to StreamHub `agent=work` (`action="subscribe"`) fails, commit `938da7a` added two blanket guards:
   - `buildAnswerRequest` (lines 2214–2216): `if flags.WorkIQ && hasToolHistory(body.Messages) { convID, sessID = "", "" }`
   - Incremental slicing (line 2490): `&& !(workIQEnabled && hasToolHistory(body.Messages))`
4. Since `hasToolHistory(body.Messages)` remains `true` on every turn after the first tool call in a `pi` session, every subsequent turn clears `convID, sessID` and opens a brand-new M365 Copilot cloud conversation.

## Goals / Non-Goals

**Goals:**
- Keep a single M365 Copilot FluxV4 StreamHub `ConversationID` for the entire lifetime of a `pi` (or OpenAI `/v1/chat/completions` / `/v1/responses`) main-agent session running with Work IQ enabled, across any mix of Work IQ queries, chat, chat image generation, and local tool calls.
- Handle both session entry orders seamlessly:
  - Entry A: Turn 1 answers via StreamHub (`C_work` exists) -> Turn 2+ calls local tools -> Turn 3+ answers via StreamHub (`C_work`).
  - Entry B: Turn 1 calls local tools before StreamHub has run -> Turn 2 creates `C_work` via StreamHub -> Turn 3+ calls tools and answers via `C_work`.
- Preserve 100% of existing invariants: isolated ephemeral `agent=web` router (`TestSydneyWorkIQToolRouterDoesNotPolluteStreamHubAnswer`), pending tool-call durability (`session_resolver_pending_test.go`), conversation continuity tests (`conversation_continuity_test.go`, `responses_continuity_test.go`), and `sessions.json` backwards compatibility.

**Non-Goals:**
- Merging `/v1/images/generations` into the chat `ConversationID` (standalone image generation stays isolated with `DisableMemory=true` so it does not pollute chat context or overwrite `convCache`).
- Sharing a single M365 `ConversationID` across separate subagent runs (e.g., `m365-worker` invoked from an Astra main agent).
- Changing Microsoft upstream StreamHub protocol semantics or removing `agent=web` router isolation.

## Decisions

### Decision 1: Track `PendingWorkIQCreate bool` on `sessionBinding` and `ResolveResult`
Add an additive, backwards-compatible field `PendingWorkIQCreate bool` (`json:"pendingWorkIQCreate,omitempty"`) to `sessionBinding` and `ResolveResult` in `internal/web/session_resolver.go`, plus a request-scoped `pendingWorkIQCreate bool` flag on `oaiReq` (mirroring `body.workIQ`).

**Why `PendingWorkIQCreate` (default `false`) instead of `WorkIQReady` (default `false`)?**
- Existing persisted Work IQ bindings in `sessions.json` (created by completed StreamHub turns before this change) naturally default to `PendingWorkIQCreate: false`, meaning they are immediately recognized as live StreamHub Work IQ conversations with zero schema migration.
- Only a pre-StreamHub Turn-1 Work IQ tool-call binding sets `PendingWorkIQCreate: true`.

### Decision 2: Preserve established Work IQ binding inside `persistToolCallBinding` and `writeToolResponse`
In `internal/web/server.go`:
- Track `resolvedSessionID string` and `resolvedPendingWorkIQCreate bool` from `sessionResolver.Resolve` / `convCache` lookup.
- Define `hasLiveWorkIQConv := workIQEnabled && body.ConversationID != "" && !resolvedPendingWorkIQCreate`.
- When `persistToolCallBinding(result, calls)` is invoked from a router call while `workIQEnabled`:
  - **If `hasLiveWorkIQConv` is true**: construct `bindingResult := result` with `bindingResult.ConversationID = body.ConversationID` and `bindingResult.SessionID = body.SessionID`, set `historyBody.pendingWorkIQCreate = false`, and return `bindingResult` so `writeToolResponse` also reports the preserved Work IQ `ConversationID` in `m365.conversationId` (never leaking the ephemeral router ID).
  - **If `hasLiveWorkIQConv` is false** (Turn-1 tool call before StreamHub has created `C_work`): keep a durable placeholder binding (reusing existing `body.ConversationID`/`body.SessionID` if this is a chained Turn-2 tool call while still `resolvedPendingWorkIQCreate`, else `result.ConversationID`/`result.SessionID`), set `historyBody.pendingWorkIQCreate = true`, and skip writing this placeholder into `s.userSessions` or `s.sessions` so those stores only ever reference real StreamHub conversations.
- Callers at lines 2759, 3385, and 3414 pass the resolved `bindingResult` (returned by `persistToolCallBinding`) to `writeToolResponse`.

### Decision 3: Replace `hasToolHistory` reset with `!hasLiveWorkIQConv` (`pendingWorkIQCreate`)
- In `buildAnswerRequest`: replace
  ```go
  if flags.WorkIQ && hasToolHistory(body.Messages) {
      convID, sessID = "", ""
  }
  ```
  with:
  ```go
  if flags.WorkIQ && body.pendingWorkIQCreate {
      convID, sessID = "", ""
  }
  ```
  `body.pendingWorkIQCreate` is set to `resolvedPendingWorkIQCreate` before building `answerReq`:
  - When `hasLiveWorkIQConv` is true (`body.ConversationID != ""` and `!body.pendingWorkIQCreate`), `buildAnswerRequest` retains `(body.ConversationID, body.SessionID)` even when `hasToolHistory(body.Messages)` is true, so StreamHub connects with `action="subscribe"` on `C_work`!
  - When `body.pendingWorkIQCreate` is true (first StreamHub turn after Turn-1 tool call), `buildAnswerRequest` clears `convID, sessID = "", ""` so StreamHub sends `action="create"` and establishes `C_work`.
- At incremental prompt slicing (`server.go:2490`):
  - Replace `!(workIQEnabled && hasToolHistory(body.Messages))` with `!(workIQEnabled && resolvedPendingWorkIQCreate)`.
  - Additionally, when `workIQEnabled && !resolvedPendingWorkIQCreate && len(activeLedger.Completed) > 0` (continuing a turn after ephemeral router tool execution where StreamHub has not yet seen the active user turn `u2` or its attachments), retain attachments from `activeMessages(body.Messages)` alongside `currentUserTaskPrompt(body.Messages, answerPrompt)` + `ledger.RouterContext()`, ensuring StreamHub sees the full active user turn, attachments, and tool outputs without resending older already-synced turns.

### Decision 4: Upgrade Turn-1 `pendingWorkIQCreate` binding in place on first StreamHub completion
In `internal/web/session_resolver.go` (`bind`):
- Allow matching an existing `targetKey` via `body.replaceSessionID` (set to `resolvedSessionID` when upgrading a `resolvedPendingWorkIQCreate` session after StreamHub completes with real `res.ConversationID`/`res.SessionID`).
- When upgrading in place:
  - Preserve `CreatedAt`, `ExplicitID`, `UserField`, `SessionKey`.
  - Set `PendingWorkIQCreate = false`, `ConversationID = res.ConversationID`, `SessionID = res.SessionID`, `ContextHistory = history`, `PendingToolCalls = nil`.
  - If `res.SessionID != targetKey`, drop the old map key (`dropLocked(targetKey, oldSess)`) and re-insert under `res.SessionID` via `reindexLocked`, keeping `sessions.json` cleanly 1:1 with zero stale placeholder records.
- Also in `openaiChat`: when `convCache` hits for a `:workiq` key (line 2583), `resolvedPendingWorkIQCreate` remains `false` (since `storeConvCache` only ever caches completed answer turns, never router placeholders).

### Decision 5: Filter prior-turn replay notes by `requestId` on StreamHub continuations
Live Microsoft FluxV4 StreamHub replays all historical notes of the conversation (tagged with the earlier turn's `requestId` UUID, including `BotTurnUnlocked` and `EndOfRequest`) right after subscribing to an existing conversation (`first_turn=false`). In `internal/chathub/streamhub.go`, drop any incoming SignalR `type: 2` note whose `item.requestId`, `argument.requestId`, or `chatResponse.requestId` is non-empty and does not match the current turn's `requestID` before recording into `events` or applying to `basin`/terminal handlers, preventing prior-turn text, images, or completion signals from leaking into Turn 2+.

## Risks / Trade-offs

- **Risk: Upstream StreamHub conversation length/turn limit on very long `pi` sessions**: Keeping all turns in one M365 `ConversationID` means an extraordinarily long session (dozens of turns with large tool outputs) may eventually hit Microsoft's server-side conversation limit.
  - *Mitigation*: Incremental slicing on post-tool turns keeps per-turn payload compact (only the new turn + active tool outputs rather than re-flattening the entire session every turn). If a user ever wants a fresh M365 conversation, passing a new `X-M365-Session-Id` or starting a new `pi` session cleanly starts a new `ConversationID`.
- **Risk: Backwards compatibility with existing `sessions.json` or `preserve-copilot-conversation` tests**:
  - *Mitigation*: Using `PendingWorkIQCreate bool` with `omitempty` defaults all existing records to `false`. Non-Work IQ paths (`workIQEnabled == false`) are completely untouched. All existing tests (`TestSydneyWorkIQToolRouterDoesNotPolluteStreamHubAnswer`, `conversation_continuity_test.go`, `responses_continuity_test.go`, `session_resolver_pending_test.go`) will be run unchanged and extended with dedicated Work IQ multi-turn tool continuity tests.
