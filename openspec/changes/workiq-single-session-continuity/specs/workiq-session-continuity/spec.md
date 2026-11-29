# Spec Delta

## Purpose

Preserves a single continuous Microsoft 365 Copilot FluxV4 StreamHub conversation when a client uses a Work IQ-enabled model directly as its primary agent across interleaved Work IQ queries, ordinary chat turns, and ephemeral local tool calls.

## ADDED Requirements

### Requirement: Established Work IQ StreamHub conversation persists across local tool calls
When Work IQ is enabled and a client chat already owns a live FluxV4 StreamHub conversation, subsequent turns that trigger ephemeral local tool routing SHALL preserve that existing Work IQ `ConversationID` and `SessionID` rather than replacing them with the ephemeral router's conversation ID or resetting the conversation on later turns.

#### Scenario: Work IQ chat followed by local tool call and follow-up turns stays in one M365 conversation
- **WHEN** Turn 1 creates a live StreamHub Work IQ conversation `C_work`, Turn 2 triggers a local tool call via the isolated `agent=web` tool router (which receives a separate throwaway router conversation ID `C_router`), Turn 3 submits the tool output and receives a StreamHub answer, and Turn 4 sends a follow-up Work IQ or chat turn
- **THEN** Turn 2 binds the pending tool call against `C_work` (never overwriting the binding with `C_router`), Turn 3 and Turn 4 both subscribe to `C_work` (`action="subscribe"`) on StreamHub, and the entire multi-turn interaction remains inside the single M365 conversation `C_work`

#### Scenario: Multiple chained local tool calls keep the same Work IQ conversation
- **WHEN** a live Work IQ conversation `C_work` executes two or more consecutive local tool-calling turns before returning a final assistant answer
- **THEN** each intermediate pending tool-call binding and the final StreamHub answer remain bound to `C_work` without spawning additional M365 Work IQ conversations

### Requirement: Turn-1 local tool call transitions cleanly into one durable Work IQ conversation
When the very first turn of a Work IQ session triggers a local tool call before any StreamHub Work IQ conversation exists, the gateway SHALL record a durable pending tool-call binding marked as awaiting initial StreamHub creation (`pendingWorkIQCreate: true`), create the StreamHub Work IQ conversation once on the first StreamHub answer turn, upgrade the existing session binding in place, and reuse that single StreamHub conversation on all subsequent turns.

#### Scenario: Turn 1 calls a local tool, Turn 2 creates the Work IQ conversation, and Turn 3+ reuse it
- **WHEN** Turn 1 of a fresh Work IQ session triggers a local tool call via the ephemeral `agent=web` router, Turn 2 returns the tool output and runs the first StreamHub Work IQ answer (`action="create"` producing `C_work`), and Turn 3 triggers another local tool call followed by Turn 4's StreamHub answer
- **THEN** Turn 1 durably persists pending tool calls with `pendingWorkIQCreate: true`, Turn 2 creates `C_work` and upgrades the existing session binding in place (clearing `pendingWorkIQCreate` and leaving zero orphaned pending entries), and Turn 3 and Turn 4 both remain bound to `C_work`

### Requirement: Ephemeral tool router remains isolated from Work IQ cloud conversations
When Work IQ is enabled in router planning mode, the gateway SHALL continue dispatching tool-routing classification prompts on an isolated ephemeral `agent=web` (`DisableMemory=true`, empty `ConversationID`) request so internal JSON routing instructions never pollute the user's M365 Work IQ conversation or M365 Copilot Recent chat history.

#### Scenario: Tool routing request never reuses the Work IQ conversation ID
- **WHEN** a live Work IQ conversation `C_work` receives a new user prompt while local tools are declared in router planning mode
- **THEN** the tool-router classification call uses `agent=web` with an empty `ConversationID` and `DisableMemory=true`, and the StreamHub answer call (if no tool is selected) or pending tool binding (if tools are selected) preserves `C_work`

### Requirement: Pending tool durability and explicit session isolation invariants remain intact
Preserving Work IQ single-session continuity SHALL NOT weaken pending tool-call reconciliation, single-flight request locking, explicit session boundaries, or standalone image API isolation.

#### Scenario: Unconfirmed tool outcome still rejects before running StreamHub
- **WHEN** a Work IQ session has a persisted pending tool call (whether on an established `C_work` or on a Turn-1 `pendingWorkIQCreate` binding) and the client sends a follow-up turn missing the corresponding tool output
- **THEN** the gateway still rejects the request with the unconfirmed-tool-outcome error without silently starting a new Work IQ conversation

#### Scenario: Explicit new session ID or temporary session starts an independent conversation
- **WHEN** a client sends a distinct `X-M365-Session-Id` header or sets `metadata.copilot_temp_session: true`
- **THEN** the gateway starts an isolated conversation and does not reuse another session's Work IQ `ConversationID`

#### Scenario: Standalone image generation API does not overwrite the active Work IQ chat conversation
- **WHEN** a client invokes `POST /v1/images/generations` (e.g., via `pi`'s `m365_generate_image` tool) while an active Work IQ chat session `C_work` is in progress
- **THEN** the standalone image request executes with `DisableMemory=true` and does not overwrite or invalidate `C_work` in `sessionResolver` or `convCache`, so the next chat turn continues inside `C_work`
