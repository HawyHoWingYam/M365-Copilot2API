# Tasks

## 1. Enforce exact model-name routing

- [x] 1.1 Add table-driven tests for every advertised model ID proving it has an explicit upstream route; in `M365_STRICT_MODEL=1`, reject unknown IDs and recognized IDs without a route instead of falling back to `Magic`. Verify with focused model-routing Go tests.
- [x] 1.2 Keep the existing `gpt-6.1-sol` → `Gpt_61_Sol_Reasoning` and `gpt-5.6-reasoning` routes, document that strict mode rejects unknown/unmapped IDs but does not block a response solely because upstream identity is unavailable, and verify README/env documentation against the implementation.

## 2. Report upstream model identity honestly

- [x] 2.1 Inspect existing redacted protocol evidence for a server-origin model identifier; add a parser and fixture only for a field supported by that evidence. If none exists, test and report `unverified` rather than guessing from tone, request echoes, metering, or assistant prose.
- [x] 2.2 Carry requested model, selected tone, optional authoritative upstream model ID, and verification status separately through the ChatHub result; add tests for `verified`, `unverified`, and explicit `mismatch` classification.
- [x] 2.3 Add `m365.model_route` status to Chat Completions and Responses results, and distinguish connectivity success from identity status in model probes and admin request reporting; verify with protocol, probe, and UI tests.

## 3. Preserve output safely and answer identity questions truthfully

- [x] 3.1 In strict mode, buffer Chat Completions and Responses streams until route status is final; release content for `verified` or `unverified`, discard it on explicit `mismatch`, and fail safely on buffer overflow. Verify with stream tests that no mismatched content leaks.
- [x] 3.2 Ensure direct model-identity questions and `M365_PUBLIC_IDENTITY_POLICY` never claim an unverified request ID as the actual model; verify with identity-policy and protocol tests.

## 4. Verify local Pi Skills and deployment behavior

- [x] 4.1 Set the dedicated Gateway's persisted `toolPlanningMode` to `router`, keep the code default unchanged, and verify the effective setting after reload.
- [x] 4.2 Add or run a Pi integration test using explicit `/skill:<name>` that requires a local tool call; verify Pi executes the returned tool locally and sends the result back through the Gateway. Document that Pi owns Skill loading and execution; the Gateway does not expose local Skill files.
- [x] 4.3 Test through Magpie that `gpt-5.6-reasoning` and `gpt-6.1-sol` can respond with truthful route status, while `asd` is rejected in strict mode; verify the test output distinguishes connection success from model verification.

## 5. Regression verification

- [x] 5.1 Run `go test ./internal/chathub ./internal/web` and fix regressions in the touched model, protocol, stream, or tool-routing paths.
