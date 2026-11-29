# Docker Quickstart (Windows & macOS)

Run `M365-Copilot2API` in a self-contained Docker container on Windows (`amd64`) or macOS (`arm64` / `amd64`), with all runtime state isolated inside a single `./data` folder.

> **Privacy rule**: Never share your own `./data/` folder or `.env` file with colleagues. The Docker image itself contains zero credentials or personal runtime data (enforced by `.dockerignore`).

---

## 1. Quickstart for Colleagues (Fresh Setup)

### Option A: Build from Git Repo (No Go or Node Required)

Only Docker Desktop is needed—the multi-stage `Dockerfile` builds both the React web UI and Go gateway automatically.

```bash
git clone <repo-url>
cd M365-Copilot2API
docker compose up -d --build
```

### Option B: Run a Pre-Built Image from Docker Hub / GHCR

Create a folder with only a `docker-compose.yml` (replace `<image>` with the shared Docker Hub or GHCR tag, e.g. `youruser/m365-copilot2api:latest`):

```yaml
services:
  m365-copilot2api:
    image: <image>
    container_name: m365-copilot2api
    restart: unless-stopped
    ports:
      - "127.0.0.1:4141:4141"
    environment:
      TZ: Asia/Taipei
      M365_ENABLE_WORK_IQ: "true"
      M365_STRICT_MODEL: "1"
      M365_AUTO_CLEANUP: "0"
      M365_CHAT_TIMEOUT_SECONDS: "300"
      M365_FIRST_TOKEN_TIMEOUT_SECONDS: "180"
      M365_IMAGE_TIMEOUT_SECONDS: "240"
    volumes:
      - ./data:/data
```

Then start it:

```bash
docker compose pull
docker compose up -d
```

Or inside a cloned repo, override `M365_IMAGE` without building:

```bash
M365_IMAGE=<image> docker compose pull
M365_IMAGE=<image> docker compose up -d --no-build
```

---

## 2. First-Boot Initialization

1. Verify container health:
   ```bash
   docker compose ps
   curl http://127.0.0.1:4141/healthz
   # Expected: {"status":"ok"}
   ```
2. Open `http://127.0.0.1:4141` in your browser.
3. Log in with the default password `admin123` (you will be prompted to set a strong password of at least 12 characters).
4. Go to **Accounts** -> **Start PKCE Login**, sign in with your M365 account, copy the final callback URL (`code=...&state=...`), and paste it back into the console.
5. *(Optional)* If your tenant has Work IQ enabled, click **Link Work IQ** on your account. Because the container automatically bootstraps a per-install encryption key at `./data/.master-key`, Work IQ linking works out of the box with no manual `.env` edits.
6. Go to **API Keys** and create an API key for your OpenAI/Anthropic-compatible clients (`http://127.0.0.1:4141/v1`).

---

## 3. Sharing a Multi-Arch Image (Windows + Apple Silicon Mac)

To publish one image that runs natively on both Windows/Intel (`linux/amd64`) and Apple Silicon Macs (`linux/arm64`):

```bash
docker buildx create --name m365-builder --use --bootstrap
docker buildx build \
  --platform linux/amd64,linux/arm64 \
  --build-arg VERSION=1.0.0 \
  --build-arg COMMIT=$(git rev-parse --short HEAD) \
  --build-arg BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ) \
  -t <dockerhub-user>/m365-copilot2api:latest \
  --push .
```

For offline sharing without a registry (same CPU architecture):

```bash
docker compose build
docker save -o m365-copilot2api.tar m365-copilot2api:latest
# On colleague's machine:
docker load -i m365-copilot2api.tar
```

---

## 4. Migrating an Existing Local Host Installation into Docker

Copy (do not move) your existing host files into `./data/` so the original `~/.config/m365-copilot2api/` stays intact as a rollback backup.

### Windows (PowerShell)

```powershell
New-Item -ItemType Directory -Force -Path .\data | Out-Null
Copy-Item -Recurse -Force "$env:USERPROFILE\.config\m365-copilot2api\*" .\data\
if (Test-Path .\sessions.json) { Copy-Item -Force .\sessions.json .\data\sessions.json }
if (Test-Path .\conversations.json) { Copy-Item -Force .\conversations.json .\data\conversations.json }
```

### macOS / Linux (Bash)

```bash
mkdir -p ./data
cp -R "$HOME/.config/m365-copilot2api/." ./data/
[ -f ./sessions.json ] && cp ./sessions.json ./data/sessions.json
[ -f ./conversations.json ] && cp ./conversations.json ./data/conversations.json
```

Then stop your local host binary occupying port `4141` and start Docker:

```bash
docker compose up -d --build
```

Existing accounts originally encrypted without `M365_MASTER_KEY` decrypt transparently under the container's auto-generated `./data/.master-key` with no re-login required. If your host previously used a custom `M365_MASTER_KEY`, set that same value in `.env` (copy from `.env.example`) before starting the container.

---

## 5. Persistent Layout & Troubleshooting

All state lives inside `./data/` (mounted to `/data`):

- `accounts.json`, `api-keys.json`, `settings.json`, `settings.json.tones`, `admin-password.json`, `.master-key`
- `sessions.json`, `legacy-sessions.json`, `user-sessions.json`, `conversations.json`
- `stats.json`, `usage.jsonl`, `deployments.json`, `images/`

Common checks:

- **View logs**: `docker compose logs -f`
- **Port `4141` already in use**: stop any existing local `m365-copilot2api` process, or set `M365_PORT=4142` in `.env`.
- **IPv6 timeout to Microsoft endpoints**: set `M365_FORCE_IPV4=1` in `.env` and run `docker compose up -d`.
- **Optional config overrides**: copy `.env.example` to `.env` and adjust any value.
