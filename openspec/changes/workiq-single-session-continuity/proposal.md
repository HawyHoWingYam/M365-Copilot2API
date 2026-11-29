# Proposal

## Why

When a terminal coding client such as `pi` uses `copilot-365/auto` directly as its main agent with Work IQ enabled (`enableWorkIQ: true`) and local tools declared, the current gateway splits the session into a brand-new Microsoft 365 Copilot cloud conversation on every turn after the first local tool call. This happens because the isolated ephemeral tool router runs on legacy Chathub (`agent=web`), `persistToolCallBinding` overwrites the session binding with that throwaway router `conversationId`, and `buildAnswerRequest` unconditionally resets `ConversationID` and `SessionID` to empty whenever `flags.WorkIQ && hasToolHistory(body.Messages)` is true. Users running `copilot-365/auto` as their primary agent expect a single continuous M365 Copilot conversation across interleaved Work IQ queries, ordinary chat, and local tool calls.

## What Changes

- Track whether a bound session already owns a live FluxV4 StreamHub Work IQ cloud conversation (`WorkIQConversationReady`) separately from a pre-StreamHub ephemeral tool-router placeholder (`router_pending`).
- Preserve an established Work IQ StreamHub `ConversationID` and `SessionID` inside `persistToolCallBinding` and tool-call responses instead of overwriting them with the ephemeral `agent=web` router conversation ID.
- Replace the unconditional `flags.WorkIQ && hasToolHistory(body.Messages)` conversation reset and incremental-slicing bypass with a targeted readiness check (`flags.WorkIQ && !workIQConversationReady`), so every StreamHub Work IQ turn after creation reuses the same M365 `ConversationID` (`action="subscribe"`) even after arbitrarily many local tool calls.
- Upgrade a Turn-1 `router_pending` session binding in place once the first StreamHub Work IQ turn creates a real cloud conversation, preventing orphaned pending entries in `sessions.json`.
- Keep the ephemeral `agent=web` tool router strictly isolated (`DisableMemory=true`, never touching the Work IQ `ConversationID`) so internal JSON routing prompts never pollute M365 Copilot Recent chats or Work IQ answers.

**Out of Scope:**
- Standalone `POST /v1/images/generations` calls (such as `pi`'s `m365_generate_image` tool) remain isolated one-shot image requests (`DisableMemory=true`) so they do not pollute or overwrite the main chat conversation binding; natural-language image generation inside chat continues inside the same Work IQ conversation.
- Orchestrator-to-subagent delegation (e.g., GPT 6.2 Astra delegating tasks to `m365-worker`) intentionally remains task-isolated per subagent run.
- Existing `preserve-copilot-conversation` invariants (pending tool-call durability, unconfirmed-outcome errors, explicit `X-M365-Session-Id` boundaries, and never silently switching conversations on upstream errors) remain unchanged.

## Capabilities

### New Capabilities
- `workiq-session-continuity`: Single-conversation continuity for Work IQ StreamHub sessions interleaved with ephemeral local tool routing across `/v1/chat/completions` and `/v1/responses`.

### Modified Capabilities
<!-- None: no existing specs under openspec/specs/ are modified. -->

## Impact

- Affected code: `internal/web/session_resolver.go`, `internal/web/server.go`, and new/updated unit tests in `internal/web/`.
- Persistence: Backwards-compatible additive boolean field (`workIQConversationReady`, `omitempty`) on persisted `sessionBinding` records in `sessions.json`.
- Deployment & verification: Rebuilds local `m365-gateway.exe` and adds multi-turn unit tests plus live `pi --provider magpie --model copilot-365/auto` end-to-end verification.
