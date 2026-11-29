# Design

## Context

See `proposal.md` for motivation and empirical probe evidence.

Live probing against the user's enterprise Microsoft 365 Copilot Premium tenant over FluxV4 StreamHub (`wss://substrate.office.com/m365Copilot/StreamHub/{oid}@{tid}`, `agent=work`, `scenario=officeweb`) established the exact runtime behavior and constraints:

1. **Work IQ & Cloud Tools on StreamHub**:
   - Server-side tools for Outlook (read + direct Draft creation), Teams, Calendar, OneDrive/SharePoint read/write, cloud Code Interpreter (`openpyxl` -> `.xlsx`, `skills://slides` + `python-pptx` -> `.pptx`, automatically saved to OneDrive), Planner/To Do, Microsoft Lists (`createListItem`), Power BI (DAX read), People, Forms, Viva Engage, and OneNote (file-domain search/limited read) are already auto-attached on StreamHub without manual `connectedFederatedConnections`.
   - Power Automate flow control plane, OneNote page writes, Bookings, Viva Insights, Loop, Whiteboard, Visio, Sway, Power Apps, and Copilot Studio are not exposed in the session.
2. **Exact Root Causes Found in Gateway Code**:
   - `internal/chathub/streamhub.go`:
     - `firstTokenTimer` only cancels on non-whitespace answer text (`emitDelta`), causing 40s aborts during reasoning, multi-service Work IQ searches, PPT generation, and image generation (`"Loading image"`).
     - `finalizeAndReturn` checks `if text == "" { return Result{}, ErrEmptyCompletion }` **before** checking `images := imageURLs(events)`, discarding completed image-only turns (observed `completion_ms=67240, streamed_text=0, events=15`).
     - SignalR `type: 7` with `"allowReconnect": true` (observed around 120s on heavy image/PPT runs) immediately returns an error instead of reconnecting and replaying the topic subscription.
     - Raw `\uE200cite\uE202...\uE201` markers and symbolic `(turn1fileN)` links are not rewritten using `references[*].citationRefId` -> `targetLink`.
   - `internal/web/images.go`:
     - `imageGenerations` builds `chathub.Request` without `FeatureFlags.WorkIQ`, routing enterprise Premium accounts through legacy `Chathub` which stalls ~135s and closes with `websocket: close 1000`.
     - `generatedImages` stores images only in an ephemeral 15-minute in-memory map (`map[string]generatedImage`).
   - `internal/web/server.go` & `internal/web/account_health.go`:
     - Streaming chat (`stream: true`) never inspects `res.Images`.
     - Non-streaming chat (`server.go:4012`) downloads Designer URLs using `acc.AccessToken` instead of `s.designerAccessToken(acc)`.
     - `ErrFirstTokenTimeout` triggers `MarkFailure` / 429 cooldown logic that locks out a single-account gateway for 30s.

## Goals / Non-Goals

**Goals:**
- Deliver rock-solid image generation over StreamHub for enterprise Premium accounts across both `/v1/images/generations` and chat completions (streaming and non-streaming).
- Eliminate spurious timeouts, 429 single-account lockouts, 120s reconnect drops, raw `\uE200cite` artifacts, and broken `(turn1fileN)` links on StreamHub turns.
- Provide a clean, self-contained `pi` integration (`m365-worker` subagent + `m365-image` extension) so a stronger main model in `pi` orchestrates local work and delegates M365/image jobs cleanly.

**Non-Goals:**
- Implementing interactive image editing (`m365_edit_image` or Designer pixel-mask tools like Erase/SAM/Upscale, which return `403 ErrorDisallowedAADUser` on enterprise AAD accounts).
- Implementing `ConfirmationCard` -> `ResumeInvokeAction` silent auto-approval (write safety requires explicit user confirmation; Outlook drafts already work without confirmation cards).
- Deleting previously commented-out external Work IQ REST code or the 7 commented-out unused feature flags (they MUST remain commented out).
- Automating Power Automate Flow control-plane calls through M365 Copilot WS.

## Architecture Overview

```text
+----------------------------------------------------------------------+
|  pi Main Brain (e.g. GPT 6.2 Astra / Claude in project repo)         |
|  * Local code/git/bash/NetSuite MCP/skills                           |
+------------------+---------------------------------+-----------------+
                   | delegate M365 task              | call tool
                   | (m365-worker subagent)          | m365_generate_image
                   v                                 v
+----------------------------------+  +--------------------------------+
|  POST /v1/chat/completions       |  |  POST /v1/images/generations   |
|  (StreamHub Work IQ)             |  |  (StreamHub when WorkIQ=true)  |
+------------------+---------------+  +----------------+---------------+
                   |                                   |
                   +-----------------+-----------------+
                                     v
+----------------------------------------------------------------------+
|  M365-Copilot2API StreamHub Engine (internal/chathub/streamhub.go)   |
|  * Activity-aware firstTokenTimer (resets/stops on reasoning,        |
|    Progress/"Loading image", GeneratedCode, tool events)             |
|  * Bounded reconnect-replay on SignalR type:7 allowReconnect:true    |
|  * Image-only success when len(Images) > 0                           |
|  * Resolve (turn1fileN) -> targetLink & strip \uE200cite...\uE201    |
+----------------------------------+-----------------------------------+
                                   |
                                   v
+----------------------------------------------------------------------+
|  Local Image Store & Designer Downloader (internal/web/images.go)    |
|  * Uses designerAccessToken for designerapp.officeapps.live.com      |
|  * Also supports inline/other HTTPS image hosts if returned          |
|  * Persists PNGs under <dataDir>/images/ (bounded LRU/TTL cleanup)   |
|  * Serves GET /v1/images/files/<id>                                  |
+----------------------------------------------------------------------+
```

## Decisions

### Decision 1: Route `/v1/images/generations` via StreamHub when Work IQ is enabled
- **Choice**: In `internal/web/images.go`, pass `FeatureFlags: s.featureFlagsWithWorkIQ(s.settings.get().EnableWorkIQ)` (and include `flux_v3_image_gen_*` image options alongside `enterprise_flux_image` if needed while keeping `enterprise_flux_work` intact) so enterprise Premium accounts use FluxV4 StreamHub instead of legacy `Chathub`.
- **Rationale**: Legacy `Chathub` timed out and closed with `close 1000` after 135s on the user's enterprise Premium account, while StreamHub triggered `"Loading image"` within 4 seconds and completed in ~67s.
- **Alternative Considered**: Keep `/v1/images/generations` on legacy `Chathub` and try debugging legacy optionsSets. Rejected because Microsoft has actively migrated enterprise `officeweb` Premium traffic to FluxV4 StreamHub.

### Decision 2: Unified Local Image Persistence + Designer Token Helper for Chat & Images API
- **Choice**: Extract a shared helper on `*Server` (e.g. `materializeGeneratedImages(ctx, r, acc, urls []string)`) used by `/v1/images/generations`, streaming chat (`stream: true`), and non-streaming chat (`stream: false`).
  - For `designerapp.officeapps.live.com` URLs, fetch bytes with `s.designerAccessToken(acc)` (and verify whether Teams `asyncgw` or other hosts need `acc.AccessToken` or direct fetch).
  - Persist bytes to `<dataDir>/images/<uuid>.<ext>` (with metadata index or filename + mtime pruning capped at e.g. 200 files / 24h TTL) and return local URL `http://<host>/v1/images/files/<uuid>`.
  - In streaming chat, if `len(res.Images) > 0`, materialize images before closing the stream, emit Markdown links (`![generated image](http://.../v1/images/files/<id>)`) in a final content delta, and include `m365.images` in the finish chunk.
  - In non-streaming chat, return the local `/v1/images/files/<id>` URL in `image_url` (and Markdown link if text was empty) rather than raw base64 or an unauthenticated Designer URL.
- **Rationale**: Solves both the streaming image drop and the non-streaming wrong-token 401 bug with one code path, prevents multi-megabyte base64 from blowing up coding-agent context windows, and survives gateway restarts.
- **Alternative Considered**: Inline `data:image/png;base64,...` in chat completions. Rejected because terminal clients (`pi`, Codex, Claude Code) either drop inline images or carry megabytes of base64 into subsequent turns.

### Decision 3: Activity-Aware First-Token Timeout + Non-Lockout Classification
- **Choice**:
  - Add a helper `markUpstreamActivity()` inside `streamhub.go` (and `client.go`) called on `emitDelta`, `emitReasoning`, `Progress` / `InternalSearchQuery` / `InternalLoaderMessage` / `GeneratedCode`, and `Loading image` updates. When upstream activity is observed, stop `firstTokenTimer` (or reset it to a generous stall guard bounded by `ctx` / `chatTimeoutSeconds`), because the stream is provably alive and working.
  - In `internal/web/account_health.go` / `server.go`, map `chathub.ErrFirstTokenTimeout` to HTTP `504 Gateway Timeout` (`upstream_timeout`) and do **not** apply a 429 rate-limit cooldown to the account (especially when only 1 account is configured).
- **Rationale**: Live logs showed `firstTokenTimeoutSeconds=40` killing active PPT/image/Work IQ turns at exactly 40.00s and triggering a 30s single-account 429 lockout that failed all subsequent requests immediately.
- **Alternative Considered**: Simply raise default `firstTokenTimeoutSeconds` to 300s. Rejected as insufficient on its own because truly dead connections should still fail within ~45–60s when zero frames arrive, while active reasoning/image/code-interpreter turns should be allowed up to `chatTimeoutSeconds`.

### Decision 4: Bounded SignalR `allowReconnect: true` Replay on StreamHub
- **Choice**: When StreamHub receives `{"type":7, ...}` with `"allowReconnect": true` before `sawTerminal || sawChatResponse` and the request context still has >15s remaining (up to max 2 reconnect attempts):
  - Close the dead socket, dial a fresh StreamHub WS URL for the same `ConversationID`/`SessionID`, perform SignalR handshake + `streamHubOpenChannelFrame()`, send `streamHubSubscribeFrame(req.ConversationID, false)` (`action: "subscribe"`, NOT `"create"`, and do NOT resend `chat_request`), and resume reading the topic stream.
  - Also send periodic client SignalR keepalive pings (`{"type":6}\x1e`) every 15s while waiting so idle proxies do not sever the socket.
- **Rationale**: Observed live at ~120s on heavy image/PPT turns (`{"type":7,"error":"Connection closed with an error.","allowReconnect":true}`). `streamHubExtraVariants` already negotiates `feature.IsReconnectReplayEnabled`.
- **Alternative Considered**: Fail immediately and ask client to retry. Rejected because retrying sends a brand-new user turn, duplicating generation work and wasting another 60–120s.

### Decision 5: Symbolic Artifact Link Resolution (`turn1fileN`) & Citation Marker Cleanup
- **Choice**:
  - Extend `chathub.Reference` to capture `CitationRefID string` (`citationRefId` from raw reference JSON in `parseReference`).
  - Add a post-processing pass on finalized assistant text (and streaming delta flush / citation resolution):
    1. Replace Markdown link targets `(turn\d+file\d+)` (or matching `CitationRefID`) with the corresponding `ref.TargetLink` when non-empty.
    2. Run `StripCitationMarkers` on StreamHub text so raw `\uE200cite\uE202...\uE201` tokens never leak to OpenAI clients.
- **Rationale**: Verified in `xray_excel_events.json` Event 17 and `xray_pptx.json`: upstream explicitly provides `references[k].citationRefId == "turn1file2"` paired with `references[k].targetLink == "https://...-my.sharepoint.com/..."`.
- **Alternative Considered**: Leave `(turn1file2)` untouched and expect clients to inspect `m365.citations`. Rejected because OpenAI clients like `pi` only show `choices[0].message.content` to the LLM/user and ignore custom `m365` fields.

### Decision 6: `pi` Integration Packaged in Repo (`integrations/pi/`)
- **Choice**: Store canonical `integrations/pi/agents/m365-worker.md`, `integrations/pi/extensions/m365-image.ts`, and `integrations/pi/README.md` inside the repository, with copy/sync instructions (and optional helper command) to install into `~/.pi/agent/`.
  - `m365-image.ts` reads gateway URL (`M365_GATEWAY_URL`, default `http://127.0.0.1:4141`) and API key (`M365_GATEWAY_API_KEY` or auto-read from `~/.config/magpie/providers.json` in memory), calls `POST /v1/images/generations` with `response_format: "b64_json"`, validates `output_path` stays within the current working directory (unless explicitly allowed), writes bytes to disk, and returns compact JSON `{ saved_path, bytes, format, width, height, elapsed_sec }`.
- **Rationale**: Respects `openspec` repo-local boundaries, keeps the integration version-controlled, and ensures `m365_generate_image` works identically regardless of whether the main `pi` model is GPT 6.2 Astra, Claude, or `gpt-6.2-sol`.
- **Alternative Considered**: Build a standalone MCP server process for image generation. Rejected because `pi` already loads lightweight TypeScript extensions natively in-process with zero daemon/lifecycle overhead.

## Risks / Trade-offs

- **[Risk] StreamHub image event payload structure differs slightly from legacy `Chathub` `GenerateGraphicArt` frames** -> **Mitigation**: Capture and inspect the exact `Loading image` + completion frames during Phase 1 implementation (once `ErrEmptyCompletion` guard is relaxed) and add a table-driven unit test in `internal/chathub/streamhub_test.go` covering the real enterprise frame shape before finalizing `imageURLs` extraction.
- **[Risk] StreamHub `allowReconnect` replay might not re-deliver frames if the server already dropped the in-flight topic state** -> **Mitigation**: Cap reconnects at 2 attempts within the existing `chatTimeoutSeconds` context and fall back cleanly to returning whatever partial/image state or structured error occurred.
- **[Risk] Streaming mode emits `(turn1fileN)` before the final `references` frame arrives** -> **Mitigation**: On StreamHub, `references` arrive in the same update frame (observed in Event 17) or right before completion; apply rewrite immediately when `references` are already populated, and if an unresolved `turn1fileN` link was streamed before references arrived, append a clean "Resolved download links:" footer delta before `[DONE]` so links are never broken in streaming clients either.
- **[Risk] Over-eager writes by `m365-worker` subagent (sending email or modifying Lists/Planner)** -> **Mitigation**: Bake explicit read-first / draft-only / confirm-before-write rules into `integrations/pi/agents/m365-worker.md`.
- **[Risk] Local persisted images accumulate disk space over time** -> **Mitigation**: Enforce bounded file count (e.g. 200 files) and TTL pruning (24h) on every write in `<dataDir>/images/`.

## Migration Plan

1. Implement backend fixes in `internal/chathub/` and `internal/web/` with unit tests (`go test -count=1 ./internal/chathub ./internal/web`).
2. Add `firstTokenTimeoutSeconds` to `webapp/src/pages/Settings.tsx` (preserving the 7 commented-out unused flags) and rebuild embedded SPA (`cd webapp && npx tsc --noEmit && npm run build`).
3. Add `integrations/pi/` assets (`m365-worker.md`, `m365-image.ts`, `README.md`).
4. Rebuild `m365-gateway.exe`, restart hidden on `127.0.0.1:4141`, and run live verification:
   - `POST /v1/images/generations` -> valid PNG bytes & dimensions.
   - Streaming & non-streaming chat image generation -> local `/v1/images/files/<id>` URL returns HTTP 200 PNG.
   - Cloud Excel/PPT generation -> clickable SharePoint URL replaces `(turn1fileN)`.
   - `pi` end-to-end check with `m365-worker` and `m365_generate_image` saving a PNG into a test path.
5. Rollback: previous `m365-gateway.exe` backup remains in `%LOCALAPPDATA%\m365-copilot2api\magpie-local\`, and `git revert` cleanly restores prior behavior.
