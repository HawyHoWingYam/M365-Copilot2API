# Design

## Context

`internal/web/server.go` routes tool selection, repair, retries and final answers through ChatHub; the client receives structured `tool_calls` and executes them externally. The gateway cannot observe a side effect unless the client returns the matching tool result. `sessionResolver` retains tenant-scoped chat history, but ordinary binds are flushed asynchronously; a pending tool call therefore needs a synchronous durable boundary before it is returned to the client. The earlier continuity changes already preserve a single upstream binding and isolate explicit chats and temporary sessions.

The repository's HAR summaries contain no verified signal for permanent Copilot conversation invalidation. Generic HTTP status, timeout, or a silent reconnect is ambiguous and is not evidence to replace a conversation.

## Goals / Non-Goals

**Goals:** Keep one upstream conversation per identifiable persistent client chat; preserve it on transient or unknown failures; make pending tool calls discoverable on client retry; and prevent the gateway from returning the same unresolved tool write again.

**Non-Goals:** Infer permanent conversation invalidation, automatically replace a bound chat, guarantee exactly-once execution by an external client-side tool runner, or automatically select a read-only verification tool without a trusted semantic designation.

## Decisions

1. **Use the client's chat identity as the boundary.** Continue using tenant-scoped `X-M365-Session-Id` and existing ownership-checked session resolution. A new explicit ID starts an independent persistent chat. Temporary one-shot requests neither read nor write persistent bindings or conversation cache.
2. **Carry the binding through every model step.** Router, repair, constrained retry, final answer and subsequent turns use the same account, conversation ID and session ID. Persist structured tool-call history, including call ID, name and arguments, before returning the call to the client.
3. **Never infer invalidation from ambiguous errors.** For timeout, 429, cancellation and unknown errors, retain the original binding, return retryable continuation guidance, and do not switch accounts, clear the binding or create another conversation. The client retries with the same identity. A new conversation exists only when the client explicitly chooses a new tenant-scoped session ID.
4. **Durably reserve pending tool calls before delivery.** Under a tenant/chat-scoped atomic update, append the structured call(s) to the binding and synchronously flush that binding before the response can expose `tool_calls`. If persistence fails, withhold the tool call. Concurrent requests may not both transition the same chat from no pending call to a pending call; only the request that records the pending call may deliver it.
5. **Reconcile pending calls and retain completed evidence before planning again.** On a retry, compare the binding's stored assistant tool calls with client-returned tool results by call ID. If a previously delivered call has no result, return an explicit unconfirmed-outcome error before asking the model to plan more work. If matching results are present, atomically replace the pending reservation with durable completed-call evidence, then continue on the same chat. Rebuild planning evidence from the owned binding when the client omits older tool messages, so a later answer failure followed by a minimal retry cannot make the completed write appear unexecuted. Do not synthesize success. Without an explicitly trusted read-only verification designation, report an unresolved result as unconfirmed rather than guessing or retrying the write.

## Risks / Trade-offs

- **Copilot's conversation is actually unavailable but provides no verified signal** → retain the binding and return a retryable error; an explicit client-created session starts a separate chat rather than an automatic, potentially incorrect migration.
- **The client loses the tool-call response after the pending call is durably stored** → subsequent retries are blocked as outcome-unknown until the client returns a result or the user explicitly starts another chat. This is intentionally at-most-once gateway delivery, not exactly-once external execution.
- **The synchronous flush fails** → do not emit the tool call; return an error before the client can execute the external operation.
- **Parallel requests target one identifiable chat** → atomically reserve the pending call so only one response can deliver it; requests that observe the pending call receive an unconfirmed-result response.

## Migration Plan

Do not merge, delete or backfill existing Copilot conversations. Existing explicit session IDs continue to resolve as before. Use a local fake upstream and temporary persistence files to verify sync durability, reload, retries and races; never perform test writes against NetSuite. Rollback restores the gateway version; it does not alter existing cloud conversations.
