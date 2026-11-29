# Spec Delta

## Purpose

Ensures long-running reasoning, multi-source Work IQ queries, cloud Office document generation, and image generation turns complete reliably over FluxV4 StreamHub without premature first-token timeouts, false-positive single-account rate-limit lockouts, 120-second disconnect drops, broken symbolic file links, or leaked control markers.

## ADDED Requirements

### Requirement: First-token timeout recognizes upstream activity signals
The gateway SHALL stop or reset the first-token timeout timer whenever upstream emits active work signals over StreamHub—including reasoning deltas, progress updates (`Loading image`, `Coding and executing`, search queries), or generated code—rather than waiting exclusively for the first final-answer text token.

#### Scenario: Reasoning or image generation runs longer than first-token timeout before emitting answer text
- **WHEN** upstream emits reasoning frames or progress frames (such as `Loading image` or `Coding and executing`) within the configured `firstTokenTimeoutSeconds` window, and final answer text or image output arrives later within `chatTimeoutSeconds`
- **THEN** the gateway does not abort the turn with a first-token timeout

#### Scenario: Completely silent stalled upstream stream
- **WHEN** upstream emits neither answer text nor any reasoning/progress/image activity for the entire `firstTokenTimeoutSeconds` duration
- **THEN** the gateway aborts the stalled turn with a timeout error

### Requirement: First-token timeouts do not trigger false 429 rate-limit account lockouts
The gateway SHALL classify first-token timeout errors as upstream timeout failures (HTTP 504 or 502) and SHALL NOT cool down the sole healthy account with a 429 rate-limit lockout when a single slow turn times out.

#### Scenario: Single-account deployment experiences one slow turn timeout
- **WHEN** a deployment with one signed-in M365 account hits a first-token timeout on a heavy query
- **THEN** the gateway returns a timeout error for that request and keeps the account immediately usable for subsequent requests instead of rejecting follow-up requests with HTTP 429 `rate_limit_exhausted`

### Requirement: Bounded SignalR reconnect-replay for long StreamHub turns
When upstream closes a StreamHub WebSocket mid-turn with a SignalR close frame carrying `allowReconnect: true` before completion, the gateway SHALL attempt a bounded reconnect and topic resubscription for the same conversation/request within the remaining `chatTimeoutSeconds` budget instead of immediately failing the turn.

#### Scenario: Upstream hits the 120-second WebSocket boundary with `allowReconnect: true`
- **WHEN** an image generation or complex PPT/reasoning turn receives `{"type":7,"allowReconnect":true}` around 120 seconds with remaining request budget
- **THEN** the gateway opens a fresh StreamHub WebSocket, resubscribes to the conversation topic without re-sending a duplicate user message, and continues collecting frames until turn completion or budget exhaustion

#### Scenario: Reconnect attempts exceed the retry bound or request deadline
- **WHEN** reconnect fails or exceeds the bounded retry limit or `chatTimeoutSeconds`
- **THEN** the gateway fails cleanly with an upstream error without looping indefinitely

### Requirement: Symbolic cloud artifact links are resolved to real SharePoint/OneDrive URLs
When Microsoft 365 cloud Code Interpreter or Work IQ generates files (such as `.xlsx`, `.pptx`, or `.docx`) and emits symbolic Markdown links like `[label](turn1fileN)`, the gateway SHALL resolve `turn1fileN` against upstream reference metadata (`citationRefId` -> `targetLink`) so clients receive directly usable SharePoint/OneDrive URLs.

#### Scenario: Cloud Code Interpreter creates an Excel or PowerPoint file in OneDrive
- **WHEN** assistant text contains `[Download file](turn1file2)` and upstream references contain an entry with `citationRefId: "turn1file2"` and a `targetLink` SharePoint URL
- **THEN** the gateway rewrites the Markdown link target to the resolved `targetLink` URL in both non-streaming and streaming completions (while also preserving `m365.citations`)

### Requirement: Raw StreamHub citation control markers are stripped from assistant text
The gateway SHALL remove leaked private-use citation control sequences (`\uE200cite\uE202...\uE201`) from StreamHub assistant responses before returning text to OpenAI-compatible clients.

#### Scenario: Upstream emits raw `\uE200cite...` tokens in Planner or Outlook responses
- **WHEN** a StreamHub response contains `\uE200cite\uE202turn1search13\uE201`
- **THEN** the returned assistant message text omits the raw control markers while preserving readable prose and structured `m365.citations`

### Requirement: Settings UI exposes first-token timeout configuration
The gateway Settings web UI SHALL expose `firstTokenTimeoutSeconds` (validated within 15–600 seconds) alongside `chatTimeoutSeconds` so users can tune reasoning and Work IQ timeouts without hand-editing `settings.json`, while keeping previously disabled unused feature flags commented out.

#### Scenario: Operator updates first-token timeout in Settings UI
- **WHEN** the user changes `firstTokenTimeoutSeconds` in the Settings page and saves
- **THEN** the gateway persists and applies the new timeout value without requiring manual JSON edits
