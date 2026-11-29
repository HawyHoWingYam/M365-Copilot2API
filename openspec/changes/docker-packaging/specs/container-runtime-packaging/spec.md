# Spec Delta

## Purpose

Provides a reproducible, self-contained, multi-architecture (`linux/amd64` and `linux/arm64`) Docker image and Docker Compose workflow for `M365-Copilot2API` on Windows and macOS, with working TLS roots, clean build-context isolation, unauthenticated container liveness checks, zero-config master-key bootstrap for colleagues, and seamless local data migration.

## ADDED Requirements

### Requirement: Multi-stage reproducible container image build
The `Dockerfile` SHALL compile the React SPA from `webapp/` in a Node build stage, compile a static `CGO_ENABLED=0` Linux server binary embedding the freshly built SPA in a Go build stage without hardcoding `GOARCH`, and package only the binary and minimal runtime OS packages into the final `alpine:3.20` stage running as a fixed non-root user (`UID/GID 1000:1000`).

#### Scenario: Runtime image includes TLS roots and timezone data
- **WHEN** the container starts and makes outbound HTTPS or WebSocket connections to Microsoft endpoints (`login.microsoftonline.com`, `substrate.office.com`, `designerapp.officeapps.live.com`)
- **THEN** TLS certificate verification SHALL succeed using the installed `ca-certificates` bundle
- **AND** configuring `TZ` (such as `Asia/Taipei` or `Asia/Hong_Kong`) SHALL apply local timezone offsets using installed `tzdata`

#### Scenario: Final image excludes build toolchains and supports version metadata
- **WHEN** the Docker image is built with optional `VERSION`, `COMMIT`, and `BUILD_TIME` build args
- **THEN** the final runtime image SHALL NOT contain Node.js, npm, or Go compiler binaries
- **AND** `/api/version` SHALL report the injected version metadata instead of default `"dev"` / `"unknown"` when build args are provided

### Requirement: Build context isolation via `.dockerignore`
The repository SHALL include a `.dockerignore` file excluding local credentials, runtime data, debug captures, version control metadata, and frontend `node_modules` from the Docker build context.

#### Scenario: Personal host data never enters the Docker image
- **WHEN** a developer builds the Docker image from a working tree containing `./data/`, `.env`, `sessions.json`, `conversations.json`, `docs/*.har`, or `docs/*.png`
- **THEN** none of those files SHALL be copied into the build stage or final image layers

### Requirement: Unauthenticated liveness probe and Docker HEALTHCHECK
The server SHALL expose `GET /healthz` without requiring admin session or API key authentication, returning HTTP `200` with `{"status":"ok"}` and no sensitive metadata, and the `Dockerfile` SHALL configure a `HEALTHCHECK` probing `/healthz`.

#### Scenario: Unauthenticated liveness check succeeds without leaking metadata
- **WHEN** an unauthenticated client sends `GET /healthz`
- **THEN** the server SHALL respond with HTTP `200`, `Content-Type: application/json`, and body `{"status":"ok"}`
- **AND** unauthenticated requests to `GET /api/health` SHALL remain rejected with HTTP `401` (or `503` if admin password is not configured)

#### Scenario: Unsupported HTTP methods on `/healthz` are rejected
- **WHEN** a client sends a non-GET request (such as `POST /healthz`)
- **THEN** the server SHALL respond with HTTP `405`

### Requirement: Zero-config per-install master key bootstrap in containers
When automatic master-key bootstrap is enabled (`M365_AUTO_MASTER_KEY=1`, enabled by default in the container image) and neither `M365_MASTER_KEY` nor `M365_TOKEN_ENCRYPTION_KEY` is explicitly configured in the environment, startup SHALL load an existing key from `<M365_DATA_DIR>/.master-key` (or `M365_MASTER_KEY_FILE`) or atomically create a new cryptographically random 32-byte hex key with mode `0600` and apply it as `M365_MASTER_KEY`.

#### Scenario: Fresh colleague container boots ready for Work IQ without manual key setup
- **WHEN** a user starts a fresh container via `docker compose up -d` with no `.env` file
- **THEN** startup SHALL generate `<M365_DATA_DIR>/.master-key` with `0600` permissions and configure `M365_MASTER_KEY` in-process
- **AND** Work IQ credential linking SHALL succeed without returning a missing-master-key error

#### Scenario: Container restart preserves decryption continuity
- **WHEN** a container using an auto-generated `/data/.master-key` is restarted or recreated against the same `/data` directory
- **THEN** startup SHALL reuse the persisted `/data/.master-key` without regenerating it
- **AND** previously saved M365 and Work IQ refresh tokens SHALL decrypt cleanly

#### Scenario: Migrated fallback-encrypted accounts decrypt seamlessly
- **WHEN** an `accounts.json` file originally saved without `M365_MASTER_KEY` (encrypted with the built-in fallback key) is copied into `/data` and the container boots with auto-generated `/data/.master-key`
- **THEN** existing account refresh tokens SHALL decrypt transparently without requiring re-authentication

#### Scenario: Explicit environment key takes precedence
- **WHEN** `M365_MASTER_KEY` or `M365_TOKEN_ENCRYPTION_KEY` is explicitly provided via environment variables
- **THEN** startup SHALL use the explicit key and SHALL NOT create or overwrite `<M365_DATA_DIR>/.master-key`

### Requirement: Windows and macOS Compose defaults, migration, and sharing documentation
`docker-compose.yml` SHALL start cleanly out of the box without pre-existing host secret files, default to Work IQ and long-turn/image-appropriate settings, expose `.env.example` for optional overrides, and be accompanied by concise Windows/macOS quickstart documentation covering fresh colleague onboarding (via Git repo build or Docker Hub/GHCR pull) and local-to-Docker data migration.

#### Scenario: Fresh `docker compose up -d` succeeds with no pre-created secret files
- **WHEN** a user runs `docker compose up -d` in a fresh clone without creating `./secrets/m365_admin_password` or `.env`
- **THEN** Docker Compose SHALL NOT mount a missing host file as a directory
- **AND** the container SHALL boot cleanly with `/data` mounted from `./data`, port `4141` bound to `127.0.0.1:4141` by default, Work IQ enabled (`M365_ENABLE_WORK_IQ=true`), `M365_STRICT_MODEL=1`, `M365_AUTO_CLEANUP=0`, and timeouts set to `300s` (chat), `180s` (first-token), and `240s` (image)
