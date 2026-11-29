# Proposal

## Why

The existing `Dockerfile` and `docker-compose.yml` cannot run `M365-Copilot2API` reliably in Docker on Windows or macOS: the runtime image omits `ca-certificates` (breaking all Microsoft HTTPS/WSS requests), sets `M365_SESSION_CACHE=/data/sessions.json` causing two stores with incompatible JSON schemas to overwrite each other, leaks multiple state files outside `/data`, lacks `.dockerignore` and an unauthenticated healthcheck endpoint, and fails Work IQ credential binding unless `M365_MASTER_KEY` is manually configured. Packaging `M365-Copilot2API` cleanly now enables seamless migration of the current local setup into Docker and zero-friction sharing with colleagues on Windows and macOS via either Git repo or Docker Hub/GHCR.

## What Changes

- Unify all persistent runtime stores (`accounts.json`, `api-keys.json`, `settings.json`, `admin-password.json`, `sessions.json`, `legacy-sessions.json`, `user-sessions.json`, `conversations.json`, `stats.json`, `usage.jsonl`, `deployments.json`, and `images/`) under `M365_DATA_DIR` with explicit per-store environment variable precedence and backward-compatible `~/.config/m365-copilot2api/` fallback.
- Resolve the `M365_SESSION_CACHE` collision by giving `sessionStore` its own path (`M365_LEGACY_SESSION_CACHE` / `legacy-sessions.json`) while keeping `M365_SESSION_CACHE` (`sessions.json`) exclusively for `sessionResolver`.
- Convert `cacheStats` from package-init initialization to lazy initialization so `M365_DATA_DIR` and `M365_STATS_FILE` are respected after startup env loading.
- Add an unauthenticated, metadata-free `GET /healthz` endpoint returning `{"status":"ok"}` for container liveness probes without exposing `/api/health` details.
- Replace the Go-only `Dockerfile` with a reproducible multi-stage build (`node:22-alpine` frontend build -> `golang:1.23-alpine` static Go build without hardcoded `GOARCH` -> `alpine:3.20` runtime with `ca-certificates`, `tzdata`, fixed non-root UID/GID `1000:1000`, `HEALTHCHECK`, and version `ldflags` args).
- Add an auto-bootstrap container entrypoint (or startup key file support) that persists a cryptographically random 32-byte key in `/data/.master-key` (`0600`) when neither `M365_MASTER_KEY` nor `M365_TOKEN_ENCRYPTION_KEY` is explicitly provided, enabling out-of-the-box Work IQ linking for colleagues while still honoring explicit env overrides and transparent fallback-key decryption for migrated accounts.
- Add `.dockerignore`, modernize `docker-compose.yml` (removing the mandatory `./secrets/m365_admin_password` bind-mount trap and updating defaults for Work IQ and long-turn/image timeouts), add `.env.example`, and add Windows/macOS quickstart + local migration + colleague sharing (Git repo & Docker Hub) documentation.
- Migrate the local Windows installation's existing state into the gitignored/dockerignored `./data/` directory (preserving the original `~/.config/m365-copilot2api/` as a backup) and verify the live Docker container on `http://127.0.0.1:4141`.

## Capabilities

### New Capabilities
- `unified-data-directory`: Single-volume runtime persistence under `M365_DATA_DIR` with collision-free session/legacy-session/conversation/stats storage and backward-compatible local fallbacks.
- `container-runtime-packaging`: Multi-stage Windows/macOS (`amd64`/`arm64`) Docker packaging with TLS roots, timezone data, build-context isolation, unauthenticated `/healthz` liveness probe, zero-config `/data/.master-key` bootstrap, modern Compose defaults, and local migration/distribution support.

### Modified Capabilities
<!-- None: no existing specs under openspec/specs/ are modified. -->

## Impact

- **Go backend**: `internal/config/config.go`, `internal/web/keys.go`, `internal/web/sessions.go`, `internal/web/session_resolver.go`, `internal/web/conversation_manager.go`, `internal/web/cache_stats.go`, `internal/web/conversations.go`, `internal/web/server.go`, plus unit tests verifying single-directory persistence, session-file separation, lazy stats loading, and `/healthz`.
- **Container & deployment assets**: `Dockerfile`, `.dockerignore`, `docker-compose.yml`, `.env.example`, container entrypoint script (if script-based) or Go master-key file bootstrap, and Docker quickstart/distribution documentation (`docs/docker-quickstart.md` and `README.md` link).
- **Local runtime cutover**: Copy existing `~/.config/m365-copilot2api/*`, `./sessions.json`, and `./conversations.json` into `./data/` (gitignored & dockerignored), stop the local Windows `m365-gateway.exe`, and start the verified Docker container on `127.0.0.1:4141`.
- **Out of scope**: Packaging `pi` inside the container, remote reverse-proxy CIDR trust (`M365_TRUSTED_PROXIES`), or automated CI publishing workflows to Docker Hub/GHCR (manual multi-arch buildx publish commands are documented instead).
