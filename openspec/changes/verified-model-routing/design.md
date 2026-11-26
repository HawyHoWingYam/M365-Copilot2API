# Design

## Context

See `proposal.md` and `specs/model-routing-assurance/spec.md` for motivation and observable behavior.

The Gateway currently resolves a public model to a ChatHub `tone`; for example, `gpt-6.1-sol` maps to `Gpt_61_Sol_Reasoning`. The request leaves `threadLevelGptId` empty. The ChatHub result retains raw events but has no normalized served-model identity, and OpenAI `model` fields plus the admin probe currently echo the requested ID. Unknown model IDs can reach `Magic` unless `M365_STRICT_MODEL` is enabled. The optional public identity policy can answer identity questions from the requested ID without contacting ChatHub. Current repository evidence does not contain an authoritative response-side model ID.

Pi is the local agent host: it loads local Skills and executes local tools. The Gateway only translates model/tool protocols. Its tool-planning mode currently defaults to `native`; repository evidence recommends `router` for client-local tools. The user's Gateway is dedicated to Pi/Magpie, so its persisted runtime mode can be set to `router` without changing other deployments' defaults.

## Goals / Non-Goals

**Goals:**
- Reject unknown model IDs and prevent silent tone substitution in strict mode.
- Distinguish a configured/requested model from an upstream-verified model.
- Preserve answers when upstream identity is absent, but label them `unverified`; reject only a confirmed mismatch or unavailable route.
- Surface status in both chat protocols, model probes, and admin request reporting without logging prompts or credentials.
- Verify that Pi can load an explicit local Skill and execute the returned local tool call through the Gateway's `router` mode.

**Non-Goals:**
- Claim an actual model identity based only on the outgoing tone, response echo, metering, style, or assistant prose.
- Add a skill loader, local shell/file executor, or remote MCP bridge to this Gateway.
- Change the default tool-planning mode for other installations.

## Decisions

1. **Separate route selection from runtime identity.** Carry the requested public ID and selected tone as route intent. Parse an actual model ID only from an authoritative, server-origin response field supported by a redacted capture or protocol evidence. If no such field exists, set status to `unverified`; do not invent a field or infer identity from the tone.
   - Alternative rejected: use `Gpt_61_Sol_Reasoning` or the response's requested `model` value as proof. Both are controlled by the request, not independent confirmation.

2. **Make strict mode enforce names and exact routes, not block on missing identity.** `M365_STRICT_MODEL=1` rejects unknown IDs and any recognized ID without a specific route; it forbids fallback to `Magic` or another tone. A completion with no authoritative upstream identity is still returned with `unverified`; an authoritative mismatch is an error. Keep configured IDs visible in `/v1/models` so Pi/Magpie can select them, but do not represent catalog presence as proof.
   - Rationale: the user explicitly prefers preserving the currently useful GPT-5.6 path while reporting uncertainty honestly.

3. **Add protocol-neutral route status and project it to both APIs.** Keep the OpenAI-compatible `model` field as the requested public ID for compatibility, and add an `m365.model_route` object containing requested ID, selected tone, upstream ID when known, and status (`verified`, `unverified`, or `mismatch`). The admin probe and usage/request UI use the same status. A probe can be connectivity-successful and model-unverified at the same time.
   - Alternative rejected: overload the standard model echo, or change it to a synthetic name that breaks clients.

4. **Buffer strict-mode streams until final route status.** Buffer completion content until ChatHub ends and any authoritative ID is parsed. Release content with `verified` or `unverified` metadata; discard it and return an error on an explicit mismatch. Apply a bounded buffer and fail safely on overflow.
   - Trade-off: strict mode has increased time-to-first-token; correctness on explicit mismatch takes priority.

5. **Keep identity answers factual.** In strict mode, bypass request-derived identity shortcuts or have them state the requested route and whether the actual model is verified. Never turn an assistant self-description into an attestation.

6. **Keep Pi Skills and execution on the Pi host.** Set this dedicated Gateway's existing persisted `toolPlanningMode` to `router`; leave the repository default unchanged. Validate the loop with Pi: Pi loads `/skill:<name>`, sends tool schemas, Gateway returns a tool call, Pi executes locally, and Pi sends the result back. Do not expose local skill directories to Microsoft or add an MCP bridge.
   - Alternative rejected: rely on M365 `native` plugins for client-local tools; repository deployment evidence reports that path unavailable.

## Risks / Trade-offs

- [Risk] An unverified answer can still come from a different upstream model → label it `unverified` in the response and UI; this is not a hard backend-identity guarantee.
- [Risk] Microsoft may add/change identity fields → unknown or malformed response fields remain `unverified`; only confirmed protocol evidence may update the parser.
- [Risk] Buffering increases latency/memory → enforce a bounded buffer; leave non-strict behavior unchanged.
- [Risk] `M365_STRICT_MODEL=1` changes the behavior of unknown or unmapped model IDs → document the explicit errors and preserve legacy behavior when disabled.
- [Risk] Pi may not invoke a Skill automatically → test explicit `/skill:<name>` invocation and a local tool call; do not promise automatic selection for every Skill.

## Migration Plan

1. Enable `M365_STRICT_MODEL=1` for the Gateway used by Magpie/Pi; this rejects unknown IDs but permits supported responses marked `unverified`.
2. Set the dedicated Gateway's persisted tool-planning mode to `router`; do not change the global default.
3. Deploy route-status metadata and the response/UI updates; keep the `model` alias field compatible.
4. Run Go unit/integration tests, then a low-cost Magpie model request and a Pi explicit-Skill local-tool test. Confirm `gpt-5.6-reasoning` and `gpt-6.1-sol` are route-labeled, and an unknown ID such as `asd` fails.
5. If route metadata or tool mode causes an operational regression, unset `M365_STRICT_MODEL` or restore the prior persisted tool mode; this rollback removes the strict-name and local-tool-routing behaviors but preserves stored API keys and account data.

## Open Questions

None that change the contract. The availability of an authoritative Microsoft response-side model ID remains unknown; absence means a visible `unverified` result, not a fabricated identity or a blocked completion.
