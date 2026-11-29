# Proposal

## Why

Empirical probing against Microsoft 365 Copilot Premium (`agent=work` over FluxV4 StreamHub) proved that `M365-Copilot2API` already unlocks almost the entire enterprise M365 tool surface (Outlook read + draft creation, Teams, Calendar, OneDrive/SharePoint read/write, Planner/To Do, Microsoft Lists, Power BI DAX queries, People, Forms, Viva Engage, OneNote search/partial read, and cloud Code Interpreter generating real `.xlsx`/`.pptx` files into OneDrive), while revealing four concrete gateway defects that currently break image generation, long reasoning/artifact turns, and cloud file links. Fixing these gateway gaps and packaging a dedicated `pi` specialist subagent + image extension lets a stronger main model in `pi` (such as GPT 6.2 Astra) orchestrate local project work and delegate M365 intelligence, cloud artifacts, and image generation to `M365-Copilot2API` in a single continuous terminal session.

## What Changes

- **StreamHub Image Generation & Delivery**:
  - Allow image-only StreamHub completions (`len(Images) > 0` with empty answer text) to succeed instead of failing with `ErrEmptyCompletion`.
  - Route `/v1/images/generations` through FluxV4 StreamHub when Work IQ / enterprise Premium mode is active (instead of legacy `Chathub`, which closes with `close 1000` after ~135s on enterprise AAD accounts).
  - Download generated `designerapp.officeapps.live.com` images using `designerAccessToken` (fixing the non-streaming chat bug that passed `acc.AccessToken`), persist images locally with a stable local URL (`/v1/images/files/<id>`), and deliver generated image links cleanly in **both** streaming (`stream: true`) and non-streaming chat responses without bloating chat context with multi-megabyte base64 payloads.
  - Keep image editing (`/v1/images/edits`) out of active scope for this change while preserving compatible file-based tool schemas for future extension.
- **StreamHub Long-Turn Resilience & Artifact Link Resolution**:
  - Stop/reset the first-token timer whenever upstream emits active progress, reasoning, code-interpreter, or `Loading image` frames so long `6.2 Sol` / `Reasoning` / image / `.pptx` turns are not killed prematurely.
  - Stop classifying `ErrFirstTokenTimeout` as a 429 rate-limit lockout on single-account deployments.
  - Handle SignalR `type: 7` with `allowReconnect: true` (~120s server idle/queue boundary) via bounded reconnect-replay so >120s image or artifact turns can complete cleanly.
  - Rewrite symbolic cloud artifact links (`[label](turn1fileN)`) in assistant text using `citationRefId` -> `targetLink` (real OneDrive/SharePoint URLs) from `res.References`, and strip leaked raw citation markers (`\uE200cite...\uE201`) in StreamHub outputs.
  - Expose `firstTokenTimeoutSeconds` in the Settings UI alongside `chatTimeoutSeconds` and keep the 7 commented-out no-op feature flags cleanly preserved (commented out, never deleted).
- **`pi` Orchestrator Integration (`m365-worker` Subagent & `m365-image` Extension)**:
  - Add canonical `pi` integration assets in the repository (`integrations/pi/agents/m365-worker.md` and `integrations/pi/extensions/m365-image.ts`) with an explicit install/sync guide for `~/.pi/agent/`.
  - Document the empirically verified tenant capability matrix (Green: Outlook read/draft, Teams, Calendar/Transcripts, OneDrive/SharePoint read/write, cloud `.xlsx`/`.pptx`/`.docx` generation to OneDrive, Planner/To Do, Lists, Power BI DAX, People, Forms, Viva Engage; Partial: OneNote search/limited read, Power Automate indirect mail/Teams context only; Red: Power Automate flow control plane, Bookings, Viva Insights, Loop, Whiteboard, Visio, Sway, Power Apps, Copilot Studio) and enforce human-in-the-loop safety guardrails on M365 write actions.

## Capabilities

### New Capabilities

- `streamhub-image-generation`: Generates images through M365 Copilot FluxV4 StreamHub across both `/v1/images/generations` and chat completions (streaming and non-streaming), downloads Designer images with the proper Designer OAuth token, persists generated PNGs locally, and exposes clean URLs/metadata without bloating chat context.
- `streamhub-turn-resilience`: Keeps long-running reasoning, Work IQ multi-source, and cloud artifact/image turns alive through activity-aware first-token timeouts, non-lockout timeout classification, bounded SignalR `allowReconnect` replay, `turn1file*` SharePoint link resolution, and raw citation marker cleanup.
- `pi-m365-subagent-bridge`: Provides a repo-managed `pi` specialist subagent definition (`m365-worker`) grounded in verified M365 boundaries and write-safety guardrails, plus a lightweight `m365-image` `pi` extension that generates images via the local gateway and saves PNGs directly into the active project workspace.

### Modified Capabilities

<!-- None: the repository currently has no durable specs under openspec/specs/. -->

## Impact

- **Go Backend (`internal/chathub/`, `internal/web/`)**:
  - `internal/chathub/streamhub.go`, `internal/chathub/streamhub_test.go`, `internal/chathub/client.go`
  - `internal/web/images.go`, `internal/web/server.go`, `internal/web/account_health.go`, `internal/web/stream_error.go`, `internal/web/settings.go`
- **Web UI (`webapp/`)**:
  - `webapp/src/pages/Settings.tsx` (expose `firstTokenTimeoutSeconds` input; preserve commented-out unused flags) and rebuilt embedded SPA bundle under `internal/web/web/webapp/`.
- **Repo-Managed `pi` Integration (`integrations/pi/`)**:
  - `integrations/pi/agents/m365-worker.md`
  - `integrations/pi/extensions/m365-image.ts`
  - `integrations/pi/README.md` (with installation instructions into `~/.pi/agent/`).
- **Non-Goals / Deferred**:
  - Image editing (`m365_edit_image` / interactive Designer pixel editing) is deferred.
  - Power Automate Flow control-plane management and OneNote page writing are out of scope for M365 Copilot WS (confirmed unavailable in tenant session; handle externally from `pi` main agent if needed later).
  - External `workiq.svc.cloud.microsoft` REST code and unused feature flags remain commented out (not deleted).
