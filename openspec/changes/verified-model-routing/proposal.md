# Proposal

## Why

The Gateway currently accepts arbitrary model names unless strict mode is enabled, maps public IDs to ChatHub tones, and echoes the requested model in API responses; those facts do not prove which model Microsoft served. The user wants unknown IDs and silent tone fallback stopped, while preserving useful replies when Microsoft provides no identity evidence and clearly labeling those replies as unverified.

## What Changes

- Make strict model mode reject unknown IDs and prevent fallback to `Magic` or another model tone for every supported model and protocol.
- Track requested model, selected upstream tone, and any authoritative upstream model identity separately; report `verified`, `unverified`, or `mismatch` without inferring identity from tone, response echoes, or assistant prose.
- Return answers marked `unverified` when Microsoft supplies no authoritative model identity; reject only an authoritative mismatch or an unavailable exact route.
- Expose route/verification status in responses, model probes, and the admin request view; keep configured models selectable while making clear that the catalog is not proof of runtime identity.
- Verify Pi/Magpie local Skills through the existing `router` tool-planning mode: Pi remains responsible for loading Skill files and executing local tools; the Gateway does not expose local files.

## Capabilities

### New Capabilities
- `model-routing-assurance`: Route supported public model IDs without silent substitution and report upstream model identity as verified, unverified, or mismatched.

### Modified Capabilities

None. The project has no existing OpenSpec capability specs.

## Impact

- Go model resolution, ChatHub response parsing, streaming adapters, usage/request reporting, admin UI, and tests.
- Chat Completions and Responses APIs, plus the Gateway's existing `M365_STRICT_MODEL` and `toolPlanningMode` configuration.
- Pi/Magpie integration verification. Skills remain owned and executed by the local Pi host; no remote skill bridge or skill-file exposure is added.
- Microsoft ChatHub remains the source of any authoritative model identity. Current repository evidence contains no response-side model identifier, so responses may remain `unverified` while still being returned.
