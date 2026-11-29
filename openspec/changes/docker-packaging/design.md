# Design

## Context

See `proposal.md` for motivation and scope. `M365-Copilot2API` is a single Go HTTP/WebSocket gateway (`cmd/server`) that embeds its React SPA via `//go:embed all:web` (`internal/web/security_http.go`). Today, runtime stores resolve paths inconsistently across `M365_DATA_DIR`, store-specific env vars, relative paths (`conversations.json`, `sessions.json`), `os.TempDir()`, and `os.UserHomeDir()/.config/m365-copilot2api/`. Notably, `openSessionStore()` (`internal/web/sessions.go`) and `openSessionResolver()` (`internal/web/session_resolver.go`) both read `M365_SESSION_CACHE` while writing incompatible JSON shapes (`map[string]conversation` vs `[]sessionBinding`), and `cacheStats` (`internal/web/cache_stats.go`) initializes at package init time directly against `os.UserHomeDir()`.

In addition, the existing `Dockerfile` omits `ca-certificates` and `tzdata`, lacks `.dockerignore` and `HEALTHCHECK`, hardcodes a Go-only build relying on pre-committed `internal/web/web/webapp/` artifacts, and `docker-compose.yml` bind-mounts a missing `./secrets/m365_admin_password` file while omitting `M365_MASTER_KEY` (which `internal/auth/cache.go` strictly requires for Work IQ credentials).

Target users run Docker Desktop on Windows (`amd64`) and macOS (`arm64` / `amd64`), including both migrating an existing local Windows installation and sharing a clean image/compose setup with colleagues.

## Goals / Non-Goals

**Goals:**
- Guarantee 100% of persistent state resides inside `M365_DATA_DIR` (`/data` in Docker) with zero cross-store file collisions and full backward compatibility when `M365_DATA_DIR` is unset.
- Produce a clean, reproducible multi-stage (`node:22-alpine` -> `golang:1.23-alpine` -> `alpine:3.20`) container image supporting `linux/amd64` and `linux/arm64`, with working TLS roots, timezone support, and an unauthenticated `/healthz` liveness probe.
- Enable zero-config colleague onboarding (`docker compose up -d` works with no `.env` or secret files required, including Work IQ linking) via an opt-in Go-native auto master-key bootstrap (`M365_AUTO_MASTER_KEY=1` in the container image).
- Ensure `.dockerignore` and `.gitignore` prevent any host credentials or runtime data from leaking into images or Git commits.
- Provide a safe, reversible cutover from the existing local Windows host binary to Docker on `127.0.0.1:4141`.

**Non-Goals:**
- Packaging `pi` or external agent CLIs inside the container.
- Adding remote reverse-proxy CIDR trust (`M365_TRUSTED_PROXIES`) or public base-URL overrides for internet-exposed multi-tenant servers.
- Adding automated GitHub Actions registry publishing pipelines (manual `docker buildx` publish commands for Docker Hub/GHCR are documented instead).

## Decisions

### 1. Unified `M365_DATA_DIR` precedence and session-store separation
- **Decision**: Standardize path resolution across all stores to:
  1. Explicit store-specific env var (if non-empty)
  2. `filepath.Join(M365_DATA_DIR, <filename>)` (if `M365_DATA_DIR` is non-empty)
  3. Existing local fallback path (unchanged when `M365_DATA_DIR` is empty)
  Concrete store mapping:
  - `internal/config/config.go`: `M365_CONFIG` -> `<M365_DATA_DIR>/accounts.json` -> `~/.config/m365-copilot2api/accounts.json`
  - `internal/web/keys.go`: `M365_API_KEYS` -> `<M365_DATA_DIR>/api-keys.json` -> `~/.config/m365-copilot2api/api-keys.json`
  - `internal/web/session_resolver.go`: `M365_SESSION_CACHE` -> `<M365_DATA_DIR>/sessions.json` -> `sessions.json`
  - `internal/web/sessions.go` (`sessionStore`): `M365_LEGACY_SESSION_CACHE` -> `<M365_DATA_DIR>/legacy-sessions.json` -> `filepath.Join(os.TempDir(), "m365-copilot2api-sessions.json")`
  - `internal/web/sessions.go` (`userSessionStore`): `M365_USER_SESSION_CACHE` -> `<M365_DATA_DIR>/user-sessions.json` -> `filepath.Join(os.TempDir(), "m365-copilot2api-user-sessions.json")`
  - `internal/web/conversation_manager.go`: `M365_CONVERSATION_CACHE` -> `<M365_DATA_DIR>/conversations.json` -> `conversations.json`
  - `internal/web/cache_stats.go`: `M365_STATS_FILE` -> `<M365_DATA_DIR>/stats.json` -> `~/.config/m365-copilot2api/stats.json`
- **Rationale**: Eliminates the `/data/sessions.json` JSON schema collision without breaking any existing tests that set `M365_SESSION_CACHE` for `sessionResolver` (all existing tests expect `sessionResolver` to own `M365_SESSION_CACHE`), while keeping non-Docker installs backward-compatible.
- **Alternative considered**: Removing `sessionStore` altogether. Rejected because `s.sessions` is still wired into `/api/conversations` and legacy session fallback paths; separating its storage file is surgical and zero-risk.

### 2. Lazy initialization for `cacheStats`
- **Decision**: Replace package-level `var cacheStats = openCacheStats()` in `internal/web/cache_stats.go` with a lazy accessor (`getCacheStats()` backed by a mutex-guarded singleton + a test reset hook) invoked by `conversations.go` and `server.go`.
- **Rationale**: `var cacheStats = openCacheStats()` executes during Go package `init()`, before `cmd/server/main.go` calls `web.ApplyStartupSettingsEnv()` or tests call `t.Setenv("M365_DATA_DIR", ...)`. Lazy initialization guarantees runtime env vars are always respected and makes unit testing clean.

### 3. Pure-Go auto master-key bootstrap (`M365_AUTO_MASTER_KEY=1`) instead of a shell entrypoint
- **Decision**: Add `auth.EnsureAutoMasterKey()` in `internal/auth/cache.go` called from `cmd/server/main.go` right after `web.ApplyStartupSettingsEnv()` and before `web.NewServer()`.
  - Triggered only when `M365_AUTO_MASTER_KEY` is truthy (`1`/`true`/`yes`/`on`, set in `Dockerfile` ENV) AND both `M365_MASTER_KEY` and `M365_TOKEN_ENCRYPTION_KEY` are empty.
  - Resolves key file path from `M365_MASTER_KEY_FILE`, else `filepath.Join(M365_DATA_DIR, ".master-key")` (fallback `~/.config/m365-copilot2api/.master-key`).
  - If the file exists and contains a non-empty trimmed key, loads it into `os.Setenv("M365_MASTER_KEY", key)`.
  - Otherwise generates 32 random bytes (`crypto/rand`), hex-encodes them (64 chars), writes the file atomically with `0o600` (using `O_CREATE|O_EXCL` or temp+rename under `0o700` dir), and exports `M365_MASTER_KEY` in-process.
- **Rationale**:
  - Avoids Windows CRLF line-ending breakage common with shell entrypoint scripts checked out on Windows Git.
  - Keeps the Go binary directly as PID 1 (`ENTRYPOINT ["/app/m365-copilot2api"]`) so `SIGTERM` graceful shutdown works without shell signal-forwarding wrappers.
  - Fully unit-testable via `go test ./...` while keeping default non-Docker host behavior and existing `cache_test.go` tests untouched.
  - Existing `decryptRefreshToken` (`internal/auth/cache.go:171-177`) already supports transparent fallback-key decryption when a new master key is introduced, so migrated `accounts.json` files work immediately without re-login.
- **Alternative considered**: A `/bin/sh` `docker-entrypoint.sh` using `od`/`urandom`. Rejected due to Windows CRLF footguns, signal handling overhead, and inability to cover with `go test`.

### 4. Multi-stage `Dockerfile` (Node + Go + Alpine), `.dockerignore`, and `GET /healthz`
- **Decision**:
  - **Stage 1 (`node:22-alpine`)**: `COPY webapp/package.json webapp/package-lock.json ./`, `RUN npm ci`, `COPY webapp/ ./`, `RUN npm run build` (writes to `/src/internal/web/web/webapp` per `webapp/vite.config.ts`).
  - **Stage 2 (`golang:1.23-alpine`)**: `go mod download`, `COPY . .`, `COPY --from=web-build /src/internal/web/web/webapp ./internal/web/web/webapp`, static build `CGO_ENABLED=0 GOOS=linux go build -trimpath` (no hardcoded `GOARCH` so `docker build` / `buildx` targets host or requested arch natively), injecting optional `ARG VERSION=dev COMMIT=unknown BUILD_TIME=unknown` via `-ldflags`.
  - **Stage 3 (`alpine:3.20`)**: `apk add --no-cache ca-certificates tzdata`, fixed `m365` group/user with UID/GID `1000:1000`, `WORKDIR /app`, `VOLUME ["/data"]`, explicit `ENV` defaults pointing every path into `/data` (which also shields migrated Windows `settings.json` from injecting host paths via `ApplyStartupSettingsEnv`), `ENV M365_AUTO_MASTER_KEY=1`, and `HEALTHCHECK` calling `wget -qO- http://127.0.0.1:4141/healthz >/dev/null 2>&1 || exit 1`.
  - **`.dockerignore`**: Excludes `.git`, `node_modules`, `webapp/node_modules`, `internal/web/web/webapp`, `/data`, `/secrets`, `.env`, `.env.*` (keeping `.env.example` irrelevant to image), `*.har`, `*.log`, `*.exe`, `*.bak*`, `docs/*.png`, `openspec`, `sessions.json`, `conversations.json`, `tests/agents`.
  - **`GET /healthz`**: Registered on the mux in `internal/web/server.go` and allowlisted in `adminMiddleware` (only exact path `/healthz`). Rejects non-GET with `405`; returns `200` with `{"status":"ok"}`. `/api/health` remains admin-authenticated.
- **Rationale**: Final runtime image remains ~25–30 MB while guaranteeing frontend assets can never go stale, TLS roots work immediately, and health probes neither fail auth nor leak internal state.

### 5. `docker-compose.yml`, `.env.example`, and colleague sharing ergonomics
- **Decision**:
  - Update `docker-compose.yml` to support both local builds (`build: .`) and pre-built registry images (`image: ${M365_IMAGE:-m365-copilot2api:latest}`), bind `${M365_BIND_ADDR:-127.0.0.1}:${M365_PORT:-4141}:4141`, mount only `./data:/data`, remove the broken `./secrets/m365_admin_password` mount, and default to Work IQ (`M365_ENABLE_WORK_IQ=true`), `M365_STRICT_MODEL=1`, `M365_AUTO_CLEANUP=0`, `M365_CHAT_TIMEOUT_SECONDS=300`, `M365_FIRST_TOKEN_TIMEOUT_SECONDS=180`, `M365_IMAGE_TIMEOUT_SECONDS=240`, `TZ=${TZ:-Asia/Taipei}`.
  - Add `.env.example` documenting all optional overrides (`M365_IMAGE`, `M365_PORT`, `M365_MASTER_KEY`, `M365_ADMIN_PASSWORD`, `TZ`, timeouts, `M365_FORCE_IPV4`).
  - Add `docs/docker-quickstart.md` (linked from `README.md`) covering:
    1. Colleague quickstart on Windows & macOS via Git repo (`docker compose up -d --build`) OR Docker Hub/GHCR (`docker compose up -d` with `M365_IMAGE=...`).
    2. First-boot admin password change + M365 / Work IQ login flow.
    3. Publishing a multi-arch (`linux/amd64,linux/arm64`) image with `docker buildx`.
    4. Migrating an existing local host installation into `./data/`.

## Risks / Trade-offs

- **[`.master-key` co-located with `accounts.json` in `/data`]** -> Anyone copying the full `./data/` folder gets both encrypted tokens and key. Acceptable for local desktop single-user Docker Desktop installs and strictly stronger than the public hardcoded fallback key; power users can override via `M365_MASTER_KEY` in `.env` so `.master-key` is never created.
- **[First `docker build` requires npm registry access]** -> `node:22-alpine` runs `npm ci` once per `webapp/package-lock.json` change. Mitigated by Docker layer caching (subsequent Go-only rebuilds reuse the cached `web-build` layer) and pre-built multi-arch Docker Hub/GHCR images for colleagues.
- **[Windows migrated `settings.json` may contain host-specific paths or `listenAddress: "127.0.0.1:4141"`]** -> Explicit `ENV` variables in `Dockerfile`/`docker-compose.yml` (`M365_LISTEN=0.0.0.0:4141`, `M365_CONFIG`, `M365_TOKEN_CACHE`, `M365_SESSION_CACHE`, etc.) take precedence over `settings.json` in `ApplyStartupSettingsEnv()`, preventing host paths from breaking the container.
- **[Port `4141` conflict during local cutover]** -> The currently running host `m365-gateway.exe` binds `127.0.0.1:4141`. Mitigated by copying data first, stopping the host process cleanly, then starting Docker Compose and verifying health/login before retiring the host binary.

## Migration Plan

1. Copy (do not move) existing local host files into `./data/`:
   - From `%USERPROFILE%\.config\m365-copilot2api\`: `accounts.json`, `admin-password.json`, `api-keys.json`, `settings.json`, `settings.json.tones`, `stats.json`, `usage.jsonl`, and `images/`.
   - From repo root: `sessions.json` and `conversations.json`.
2. Verify `./data/` is ignored by `git status` and excluded from `docker build`.
3. Stop the running local `m365-gateway.exe` on port `4141`.
4. Start the container with `docker compose up -d --build`.
5. Verify:
   - Container status becomes `healthy` (`GET http://127.0.0.1:4141/healthz` -> `200 {"status":"ok"}`).
   - `/data/.master-key` is auto-generated with `0600` permissions.
   - Admin SPA loads on `http://127.0.0.1:4141`, migrated accounts and API keys are intact, and a live API call (including Work IQ) succeeds over HTTPS/WSS.
6. **Rollback**: Run `docker compose down` and restart the local host `m365-gateway.exe`; original files in `%USERPROFILE%\.config\m365-copilot2api\` remain completely untouched.
