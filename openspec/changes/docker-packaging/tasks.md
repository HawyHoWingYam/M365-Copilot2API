# Tasks

## 1. Unified Data Directory & Session Store Separation

- [x] 1.1 Unify `M365_DATA_DIR` path resolution across `internal/config/config.go`, `internal/web/keys.go`, `internal/web/session_resolver.go`, `internal/web/sessions.go`, and `internal/web/conversation_manager.go` (splitting `sessionStore` onto `M365_LEGACY_SESSION_CACHE` / `legacy-sessions.json` so it no longer collides with `sessionResolver` on `M365_SESSION_CACHE` / `sessions.json`), and verify with unit tests in `internal/web/data_dir_test.go` covering `M365_DATA_DIR`-only, explicit per-store overrides, non-Docker fallback compatibility, and collision-free reload of both session stores.
- [x] 1.2 Convert `cacheStats` in `internal/web/cache_stats.go` (and its callers in `internal/web/conversations.go` and `internal/web/server.go`) to lazy initialization supporting `M365_STATS_FILE` -> `<M365_DATA_DIR>/stats.json` -> `~/.config/m365-copilot2api/stats.json`, and verify with unit tests in `internal/web/data_dir_test.go` that `RecordRequest` and `Reset` write exclusively inside `M365_DATA_DIR`.

## 2. Container Liveness Endpoint & Zero-Config Auto Master Key

- [x] 2.1 Add an unauthenticated `GET /healthz` handler in `internal/web/server.go` (allowlisted in `adminMiddleware`, returning `200 {"status":"ok"}` for `GET` and `405` for other methods while keeping `/api/health` admin-protected), and verify with unit tests covering `GET /healthz`, `POST /healthz`, and unauthenticated `GET /api/health`.
- [x] 2.2 Implement `auth.EnsureAutoMasterKey()` in `internal/auth/cache.go` and wire it in `cmd/server/main.go` right after `web.ApplyStartupSettingsEnv()` (creating/reusing `0600` `<M365_DATA_DIR>/.master-key` only when `M365_AUTO_MASTER_KEY` is truthy and no explicit `M365_MASTER_KEY`/`M365_TOKEN_ENCRYPTION_KEY` is set), and verify with unit tests in `internal/auth/cache_test.go` covering fresh key creation, restart persistence, Work IQ credential storage, transparent fallback-key account decryption, and explicit env override precedence.

## 3. Multi-Stage Docker Packaging, Compose, and Colleague Docs

- [x] 3.1 Add `.dockerignore` excluding `.git`, `node_modules`, `webapp/node_modules`, `internal/web/web/webapp`, `/data`, `/secrets`, `.env`, `.env.*`, `*.har`, `*.log`, `*.exe`, `*.bak*`, `docs/*.png`, `openspec`, `sessions.json`, `conversations.json`, and `tests/agents`, and verify the exclusion list covers all host runtime/credential paths.
- [x] 3.2 Update `Dockerfile` to a 3-stage build (`node:22-alpine` SPA build -> `golang:1.23-alpine` static Linux binary with optional `VERSION`/`COMMIT`/`BUILD_TIME` ldflags and no hardcoded `GOARCH` -> `alpine:3.20` runtime with `ca-certificates`, `tzdata`, fixed non-root UID/GID `1000:1000`, explicit `/data/*` ENV vars, `M365_AUTO_MASTER_KEY=1`, and `HEALTHCHECK` probing `/healthz`), and verify `docker compose build` succeeds cleanly.
- [x] 3.3 Update `docker-compose.yml` (removing the mandatory `./secrets/m365_admin_password` bind-mount, supporting `M365_IMAGE`, configurable bind address/port, `./data:/data`, Work IQ enabled, `M365_STRICT_MODEL=1`, `M365_AUTO_CLEANUP=0`, `300s`/`180s`/`240s` timeouts, and `TZ`), add `.env.example`, and verify `docker compose config` renders valid configuration with and without a `.env` file.
- [x] 3.4 Add `docs/docker-quickstart.md` (and link it from `README.md`) documenting Windows/macOS colleague quickstart via both Git repo build and Docker Hub/GHCR image pull, multi-arch `docker buildx` publishing, first-boot login/Work IQ linking, and local-to-Docker data migration, verifying all documented commands match the repo files.

## 4. End-to-End Verification & Local Windows Migration

- [x] 4.1 Run full Go verification (`go test ./...`, `go vet ./...`, `gofmt -l .`) and verify clean image hygiene (no `.env`, `accounts.json`, `.har`, or Node/Go toolchains present inside the built container image).
- [x] 4.2 Copy existing local host runtime state (`%USERPROFILE%\.config\m365-copilot2api/*`, `./sessions.json`, `./conversations.json`) into gitignored `./data/`, stop the local host `m365-gateway.exe`, start the Docker Compose stack on `127.0.0.1:4141`, and verify container `healthy` status, auto-generated `/data/.master-key`, zero unmarshal/TLS errors in `docker compose logs`, SPA availability, and a live Work IQ API call reusing the migrated account and API key.
