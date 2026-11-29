# Tasks

## 1. StreamHub Turn Resilience & Link Cleanup

- [x] 1.1 Update `internal/chathub/streamhub.go` (and `internal/chathub/client.go` if shared) so upstream activity signals (`emitReasoning`, `Progress`/`Loading image`/`InternalSearchQuery`/`InternalLoaderMessage`, `GeneratedCode`, tool events) stop/reset `firstTokenTimer` while keeping silent-stream timeout intact, and verify with unit tests in `internal/chathub/streamhub_test.go` (`go test -count=1 ./internal/chathub`).
- [x] 1.2 Update `internal/web/account_health.go`, `internal/web/stream_error.go`, and `internal/web/server.go` so `chathub.ErrFirstTokenTimeout` returns HTTP 504 (`upstream_timeout`) and never applies a 429 rate-limit lockout on single-account pools, and verify with unit tests in `internal/web/` (`go test -count=1 -run TestFirstTokenTimeout ./internal/web`).
- [x] 1.3 Add bounded SignalR reconnect-replay (max 2 retries within remaining `ctx` deadline, `action: "subscribe"` without resending `chat_request`) and periodic 15s client `{"type":6}` keepalive pings in `internal/chathub/streamhub.go` when receiving `type: 7` with `allowReconnect: true`, and verify with mock WebSocket tests in `internal/chathub/streamhub_test.go` (`go test -count=1 ./internal/chathub`).
- [x] 1.4 Extend `chathub.Reference` / `parseReference` to retain `citationRefId`, rewrite symbolic `(turn1fileN)` Markdown links to `targetLink` (including a streaming fallback footer if links streamed prior to final references), and strip leaked `\uE200cite\uE202...\uE201` markers in StreamHub outputs, verified by unit tests in `internal/chathub/streamhub_test.go` and `internal/web/` (`go test -count=1 ./internal/chathub ./internal/web`).

## 2. StreamHub Image Generation & Unified Local Image Delivery

- [x] 2.1 Update `internal/chathub/streamhub.go` so `finalizeAndReturn` succeeds when `len(imageURLs(events)) > 0` even if `text == ""`, inspect/support enterprise StreamHub image event payloads (`GenerateGraphicArt`, `ImageReferenceUrls`, or adaptiveCard/reference image URLs), and verify with table-driven tests in `internal/chathub/streamhub_test.go` (`go test -count=1 ./internal/chathub`).
- [x] 2.2 Upgrade `internal/web/images.go` to route `/v1/images/generations` over StreamHub (`FeatureFlags.WorkIQ = true` when Work IQ is enabled) with image options enabled, persist downloaded images to `<dataDir>/images/` with bounded retention/TTL cleanup served by `/v1/images/files/<id>`, and verify with unit tests in `internal/web/` (`go test -count=1 -run TestImage ./internal/web`).
- [x] 2.3 Wire a shared `*Server` image materialization helper (using `s.designerAccessToken(acc)` for `designerapp.officeapps.live.com` URLs) into both streaming (`stream: true`) and non-streaming `/v1/chat/completions` handlers in `internal/web/server.go` so generated images emit clean local `/v1/images/files/<id>` URLs and `m365.images` metadata without inlining multi-megabyte base64 into chat history, and verify with streaming and non-streaming handler tests (`go test -count=1 ./internal/web`).

## 3. Settings UI Timeout Visibility

- [x] 3.1 Expose `firstTokenTimeoutSeconds` (15–600s) in `webapp/src/pages/Settings.tsx` alongside `chatTimeoutSeconds` while keeping the 7 previously commented-out unused feature flags commented out, rebuild the embedded SPA (`cd webapp && npx tsc --noEmit && npm run build`), and verify zero TypeScript/build errors.

## 4. `pi` Orchestrator Integration Assets

- [x] 4.1 Create `integrations/pi/agents/m365-worker.md` defining the specialist M365 subagent (covering verified Green/Partial/Red tenant boundaries, Outlook draft-only default and write-confirmation guardrails, and cloud `.xlsx`/`.pptx` OneDrive handoff) and verify frontmatter/formatting matches existing `~/.pi/agent/agents/*.md` conventions.
- [x] 4.2 Create `integrations/pi/extensions/m365-image.ts` registering `m365_generate_image` (`prompt`, `size`, `output_path`) against `/v1/images/generations` with workspace path-traversal validation, secret-safe gateway credential lookup, PNG disk output, and compact metadata return (zero base64 in tool output), and verify TypeScript syntax cleanly (`npx tsc --noEmit` or node/tsx type check).
- [x] 4.3 Create `integrations/pi/README.md` documenting non-destructive installation into `~/.pi/agent/` and model switching (`gpt-6.2-sol` -> `think-deeper` / `auto`), and verify documented file paths and commands match the created assets.

## 5. End-to-End Integration Verification & Deployment

- [x] 5.1 Run full Go verification (`gofmt -l internal && go vet ./... && M365_STRICT_MODEL=1 go test -count=1 ./...`), rebuild `m365-gateway.exe`, and restart the local hidden gateway on `127.0.0.1:4141`, verifying `GET http://127.0.0.1:4141/` returns HTTP 200.
- [x] 5.2 Run live end-to-end verification against `127.0.0.1:4141`: (a) `POST /v1/images/generations` returns a valid downloadable PNG, (b) streaming `/v1/chat/completions` image request returns a working `/v1/images/files/<id>` link, (c) cloud Excel/PPT generation rewrites `(turn1fileN)` to a real SharePoint URL and strips `\uE200cite` markers, and (d) `pi` with installed `m365-worker` + `m365-image` saves a generated image into a test workspace path.
