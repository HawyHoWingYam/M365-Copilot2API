#!/usr/bin/env bash
# Install and configure a local M365 Copilot gateway for Codex CLI on macOS.
#
# This script deliberately leaves the user's existing Codex config and CC Switch
# database untouched. It creates an isolated Codex profile and a codex-m365
# launcher instead.
set -euo pipefail
umask 077

SCRIPT_NAME="$(basename "$0")"
REPO_DEFAULT="HEXUXIU/M365-Copilot2API"
LABEL="com.m365.copilot2api"

# User-overridable paths. Tests set HOME to a temporary directory.
APP_DIR="${M365_SETUP_APP_DIR:-${HOME}/.local/lib/m365-copilot2api}"
BIN_PATH="${M365_SETUP_BINARY_PATH:-${APP_DIR}/m365-copilot2api}"
DATA_DIR="${M365_SETUP_DATA_DIR:-${HOME}/.config/m365-copilot2api}"
CODEX_HOME_DIR="${CODEX_HOME:-${HOME}/.codex}"
LISTEN_ADDR="${M365_SETUP_LISTEN:-127.0.0.1:4141}"
RELEASE_REPO="${M365_SETUP_RELEASE_REPO:-${REPO_DEFAULT}}"
RELEASE_TAG="${M365_SETUP_RELEASE_TAG:-}"
USE_LAUNCHD=1
WAIT_FOR_AUTH=1
INTERACTIVE=1
LOCAL_BINARY=""

ENV_FILE="${DATA_DIR}/runtime.env"
ADMIN_PASSWORD_FILE="${DATA_DIR}/admin-password-bootstrap"
API_KEY_FILE="${DATA_DIR}/codex-api-key"
LOG_FILE="${DATA_DIR}/server.log"
ERR_FILE="${DATA_DIR}/server-error.log"
PID_FILE="${DATA_DIR}/server.pid"
WRAPPER_PATH="${APP_DIR}/run-gateway.sh"
WRAPPER_MARKER="${WRAPPER_PATH}.m365-setup"
PLIST_DIR="${HOME}/Library/LaunchAgents"
PLIST_PATH="${PLIST_DIR}/${LABEL}.plist"
CODEX_PROFILE_NAME="m365-copilot"
CODEX_PROFILE_PATH="${CODEX_HOME_DIR}/${CODEX_PROFILE_NAME}.config.toml"
CODEX_PROFILE_MARKER="${CODEX_PROFILE_PATH}.m365-setup"
CODEX_CATALOG_PATH="${CODEX_HOME_DIR}/m365-copilot-model-catalog.json"
CODEX_CATALOG_MARKER="${CODEX_CATALOG_PATH}.m365-setup"
CODEX_LAUNCHER="${HOME}/.local/bin/codex-m365"
CODEX_LAUNCHER_MARKER="${CODEX_LAUNCHER}.m365-setup"
PLIST_MARKER="${PLIST_PATH}.m365-setup"

BASE_URL="http://${LISTEN_ADDR}"

usage() {
  cat <<USAGE
Usage: ${SCRIPT_NAME} <command> [options]

Commands:
  install       Install/update the gateway and configure Codex (default)
  start         Start the installed gateway
  stop          Stop only this install's gateway
  restart       Restart only this install's gateway
  status        Show service and gateway status
  uninstall     Remove the service and launcher, preserving user data

Options for install:
  --binary PATH       Use a local gateway binary instead of downloading a release
  --release-tag TAG   Download a specific GitHub release tag (for example v0.7.3)
  --data-dir PATH     Store gateway data under PATH
  --codex-home PATH   Use PATH instead of CODEX_HOME for the isolated profile
  --listen ADDR       Loopback listen address (default: 127.0.0.1:4141)
  --no-launchd        Run directly instead of installing a LaunchAgent (tests)
  --skip-auth-wait    Do not wait for browser M365 authorization (tests)
  --non-interactive   Read M365_SETUP_ADMIN_PASSWORD from the environment
  --help              Show this help

The normal install opens the local admin console. The user must authorize
 their own M365 account in the browser; the script never receives their
 Microsoft password.
USAGE
}

log() { printf '[m365-setup] %s\n' "$*"; }
warn() { printf '[m365-setup] WARNING: %s\n' "$*" >&2; }
die() { printf '[m365-setup] ERROR: %s\n' "$*" >&2; exit 1; }

quote_sh() {
  # Quote a value for a POSIX shell file without evaluating it here.
  printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

parse_options() {
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --binary)
        [ "$#" -ge 2 ] || die "--binary requires a path"
        LOCAL_BINARY="$2"; shift 2 ;;
      --release-tag)
        [ "$#" -ge 2 ] || die "--release-tag requires a tag"
        RELEASE_TAG="$2"; shift 2 ;;
      --data-dir)
        [ "$#" -ge 2 ] || die "--data-dir requires a path"
        DATA_DIR="$2"; shift 2 ;;
      --codex-home)
        [ "$#" -ge 2 ] || die "--codex-home requires a path"
        CODEX_HOME_DIR="$2"; shift 2 ;;
      --listen)
        [ "$#" -ge 2 ] || die "--listen requires an address"
        LISTEN_ADDR="$2"; shift 2 ;;
      --no-launchd) USE_LAUNCHD=0; shift ;;
      --skip-auth-wait) WAIT_FOR_AUTH=0; shift ;;
      --non-interactive) INTERACTIVE=0; shift ;;
      --help|-h) usage; exit 0 ;;
      *) die "unknown option: $1 (use --help)" ;;
    esac
  done

  BASE_URL="http://${LISTEN_ADDR}"
  ENV_FILE="${DATA_DIR}/runtime.env"
  ADMIN_PASSWORD_FILE="${DATA_DIR}/admin-password-bootstrap"
  API_KEY_FILE="${DATA_DIR}/codex-api-key"
  LOG_FILE="${DATA_DIR}/server.log"
  ERR_FILE="${DATA_DIR}/server-error.log"
  PID_FILE="${DATA_DIR}/server.pid"
  CODEX_PROFILE_PATH="${CODEX_HOME_DIR}/${CODEX_PROFILE_NAME}.config.toml"
  CODEX_PROFILE_MARKER="${CODEX_PROFILE_PATH}.m365-setup"
  CODEX_CATALOG_PATH="${CODEX_HOME_DIR}/m365-copilot-model-catalog.json"
  CODEX_CATALOG_MARKER="${CODEX_CATALOG_PATH}.m365-setup"
  CODEX_LAUNCHER_MARKER="${CODEX_LAUNCHER}.m365-setup"
  PLIST_PATH="${PLIST_DIR}/${LABEL}.plist"
  PLIST_MARKER="${PLIST_PATH}.m365-setup"
}

check_platform() {
  [ "$(uname -s)" = "Darwin" ] || die "this setup script supports macOS only"
  require_command curl
  require_command shasum
  require_command openssl
  require_command sed
  require_command awk
  require_command mktemp
  if [ "$USE_LAUNCHD" -eq 1 ]; then
    require_command launchctl
  fi
}

architecture() {
  local machine
  machine="$(uname -m)"
  if [ "$machine" = "arm64" ]; then
    printf 'arm64\n'
    return
  fi
  if [ "$machine" = "x86_64" ]; then
    printf 'amd64\n'
    return
  fi
  # Rosetta can report x86_64 on Apple Silicon. Prefer the hardware flag when
  # available, but never guess a release asset for an unknown architecture.
  if command -v sysctl >/dev/null 2>&1 && [ "$(sysctl -in hw.optional.arm64 2>/dev/null || true)" = "1" ]; then
    printf 'arm64\n'
    return
  fi
  die "unsupported macOS architecture: ${machine}"
}

verify_binary_arch() {
  local path="$1" arch="$2" description
  [ -f "$path" ] || die "gateway binary not found: $path"
  description="$(file "$path" 2>/dev/null || true)"
  case "$arch" in
    arm64) printf '%s' "$description" | grep -q 'arm64' || die "binary is not arm64: $path" ;;
    amd64) printf '%s' "$description" | grep -Eq 'x86_64|x86-64' || die "binary is not Intel x86_64: $path" ;;
  esac
}

download_release_binary() {
  local arch="$1" asset="m365-copilot2api-darwin-${arch}" base_url tmp expected actual
  tmp="$(mktemp -d "${TMPDIR:-/tmp}/m365-copilot2api.XXXXXX")"
  trap 'rm -rf "${tmp:-}"' RETURN
  if [ -n "$RELEASE_TAG" ]; then
    base_url="https://github.com/${RELEASE_REPO}/releases/download/${RELEASE_TAG}"
  else
    base_url="https://github.com/${RELEASE_REPO}/releases/latest/download"
  fi
  log "downloading official ${asset} release asset"
  curl --fail --location --silent --show-error --retry 3 "${base_url}/${asset}" -o "${tmp}/${asset}"
  curl --fail --location --silent --show-error --retry 3 "${base_url}/checksums.txt" -o "${tmp}/checksums.txt"
  expected="$(awk -v name="$asset" '$2 == name || $2 == "./" name {print $1; exit}' "${tmp}/checksums.txt")"
  [ -n "$expected" ] || die "checksums.txt does not contain ${asset}"
  actual="$(shasum -a 256 "${tmp}/${asset}" | awk '{print $1}')"
  [ "$expected" = "$actual" ] || die "SHA-256 verification failed for ${asset}"
  verify_binary_arch "${tmp}/${asset}" "$arch"
  mkdir -p "$APP_DIR"
  chmod 700 "$APP_DIR"
  install -m 700 "${tmp}/${asset}" "${BIN_PATH}.tmp.$$"
  mv "${BIN_PATH}.tmp.$$" "$BIN_PATH"
  trap - RETURN
  rm -rf "$tmp"
}

install_local_binary() {
  local arch="$1"
  verify_binary_arch "$LOCAL_BINARY" "$arch"
  mkdir -p "$APP_DIR"
  chmod 700 "$APP_DIR"
  install -m 700 "$LOCAL_BINARY" "${BIN_PATH}.tmp.$$"
  mv "${BIN_PATH}.tmp.$$" "$BIN_PATH"
}

load_master_key() {
  local line
  mkdir -p "$DATA_DIR"
  chmod 700 "$DATA_DIR"
  if [ -f "$ENV_FILE" ]; then
    line="$(sed -n "s/^export M365_MASTER_KEY='\(.*\)'$/\1/p" "$ENV_FILE" | head -n 1)"
    if [ -n "$line" ]; then
      M365_MASTER_KEY="$line"
      return
    fi
  fi
  if [ -f "${DATA_DIR}/accounts.json" ]; then
    die "existing account data found but ${ENV_FILE} has no master key; restore the original key before continuing"
  fi
  M365_MASTER_KEY="$(openssl rand -hex 32)"
}

write_runtime_env() {
  local admin_password="${1:-}"
  local tmp="${ENV_FILE}.tmp.$$"
  umask 077
  if [ -n "$admin_password" ]; then
    printf '%s\n' "$admin_password" > "${ADMIN_PASSWORD_FILE}.tmp.$$"
    chmod 600 "${ADMIN_PASSWORD_FILE}.tmp.$$"
    mv "${ADMIN_PASSWORD_FILE}.tmp.$$" "$ADMIN_PASSWORD_FILE"
  fi
  {
    printf 'export M365_LISTEN=%s\n' "$(quote_sh "$LISTEN_ADDR")"
    printf 'export M365_DATA_DIR=%s\n' "$(quote_sh "$DATA_DIR")"
    printf 'export M365_CONFIG=%s\n' "$(quote_sh "${DATA_DIR}/accounts.json")"
    printf 'export M365_TOKEN_CACHE=%s\n' "$(quote_sh "${DATA_DIR}/token-cache.json")"
    printf 'export M365_SESSION_CACHE=%s\n' "$(quote_sh "${DATA_DIR}/sessions.json")"
    printf 'export M365_USER_SESSION_CACHE=%s\n' "$(quote_sh "${DATA_DIR}/user-sessions.json")"
    printf 'export M365_CONVERSATION_CACHE=%s\n' "$(quote_sh "${DATA_DIR}/conversations.json")"
    printf 'export M365_USAGE_LOG=%s\n' "$(quote_sh "${DATA_DIR}/usage.jsonl")"
    printf 'export M365_API_KEYS=%s\n' "$(quote_sh "${DATA_DIR}/api-keys.json")"
    printf 'export M365_MASTER_KEY=%s\n' "$(quote_sh "$M365_MASTER_KEY")"
    printf 'export M365_ADMIN_PASSWORD_BOOTSTRAP_FILE=%s\n' "$(quote_sh "$ADMIN_PASSWORD_FILE")"
    printf 'export M365_REQUIRE_STRONG_ADMIN_PASSWORD=1\n'
  } > "$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$ENV_FILE"
}

read_admin_password() {
  if [ -n "${M365_SETUP_ADMIN_PASSWORD:-}" ]; then
    ADMIN_PASSWORD="$M365_SETUP_ADMIN_PASSWORD"
  elif [ "$INTERACTIVE" -eq 1 ]; then
    printf 'Choose a local gateway admin password (12+ characters): ' >&2
    IFS= read -r -s ADMIN_PASSWORD
    printf '\n' >&2
  else
    die "non-interactive setup requires M365_SETUP_ADMIN_PASSWORD"
  fi
  [ "${#ADMIN_PASSWORD}" -ge 12 ] || die "admin password must contain at least 12 characters"
  case "$ADMIN_PASSWORD" in
    *$'\\n'*|*$'\\r'*|*$'\\t'*) die "admin password must not contain line breaks or tabs" ;;
  esac
  [ "$ADMIN_PASSWORD" != "admin123" ] || die "admin123 is not allowed"
}

load_admin_password() {
  if [ -f "$ADMIN_PASSWORD_FILE" ] && [ ! -f "${DATA_DIR}/admin-password.json" ]; then
    ADMIN_PASSWORD="$(cat "$ADMIN_PASSWORD_FILE")"
    [ "${#ADMIN_PASSWORD}" -ge 12 ] || die "stored admin password file is malformed"
    return 0
  fi
  if [ -f "${DATA_DIR}/admin-password.json" ]; then
    if [ -n "${M365_SETUP_ADMIN_PASSWORD:-}" ]; then
      ADMIN_PASSWORD="$M365_SETUP_ADMIN_PASSWORD"
    elif [ "$INTERACTIVE" -eq 1 ]; then
      printf 'Enter the existing gateway admin password: ' >&2
      IFS= read -r -s ADMIN_PASSWORD
      printf '\n' >&2
    else
      die "existing admin password was changed; rerun interactively or set M365_SETUP_ADMIN_PASSWORD"
    fi
    [ -n "$ADMIN_PASSWORD" ] || die "administrator password cannot be empty"
    return 0
  fi
  read_admin_password
}

write_wrapper() {
  mkdir -p "$APP_DIR"
  chmod 700 "$APP_DIR"
  if [ -e "$WRAPPER_PATH" ] && ! file_matches_marker "$WRAPPER_PATH" "${WRAPPER_PATH}.m365-setup"; then
    die "refusing to overwrite an existing or modified runtime wrapper: ${WRAPPER_PATH}"
  fi
  cat > "${WRAPPER_PATH}.tmp.$$" <<EOF_WRAPPER
#!/usr/bin/env bash
# managed by m365-copilot2api setup
set -euo pipefail
ENV_FILE=$(quote_sh "$ENV_FILE")
BIN_PATH=$(quote_sh "$BIN_PATH")
# Ignore caller-provided M365_* settings; this install uses only its private env.
while IFS= read -r variable; do
  case "\$variable" in M365_*) unset "\$variable" ;; esac
done < <(/usr/bin/env | /usr/bin/sed -n 's/=.*//p')
[ -r "\$ENV_FILE" ] || { echo "runtime environment is missing: \$ENV_FILE" >&2; exit 1; }
. "\$ENV_FILE"
exec "\$BIN_PATH"
EOF_WRAPPER
  chmod 700 "${WRAPPER_PATH}.tmp.$$"
  mv "${WRAPPER_PATH}.tmp.$$" "$WRAPPER_PATH"
  write_marker "$WRAPPER_PATH" "$WRAPPER_MARKER"
}

file_matches_marker() {
  local path="$1" marker="$2" expected actual
  [ -f "$path" ] && [ -f "$marker" ] || return 1
  expected="$(cat "$marker")"
  actual="$(shasum -a 256 "$path" | awk '{print $1}')"
  [ -n "$expected" ] && [ "$actual" = "$expected" ]
}

write_marker() {
  local path="$1" marker="$2" tmp="${2}.tmp.$$"
  shasum -a 256 "$path" | awk '{print $1}' > "$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$marker"
}

remove_managed_file() {
  local path="$1" marker="$2" label="$3"
  [ -e "$path" ] || { rm -f "$marker"; return 0; }
  if file_matches_marker "$path" "$marker"; then
    rm -f "$path" "$marker"
    log "removed managed ${label}"
  else
    warn "preserving ${label}; it was changed or is not owned by this setup"
  fi
}

write_plist() {
  mkdir -p "$PLIST_DIR"
  if [ -e "$PLIST_PATH" ] && ! file_matches_marker "$PLIST_PATH" "$PLIST_MARKER"; then
    die "refusing to overwrite an existing or modified LaunchAgent: ${PLIST_PATH}"
  fi
  cat > "${PLIST_PATH}.tmp.$$" <<EOF_PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!-- managed by m365-copilot2api setup -->
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>${LABEL}</string>
  <key>ProgramArguments</key>
  <array><string>${WRAPPER_PATH}</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>WorkingDirectory</key><string>${APP_DIR}</string>
  <key>StandardOutPath</key><string>${LOG_FILE}</string>
  <key>StandardErrorPath</key><string>${ERR_FILE}</string>
</dict>
</plist>
EOF_PLIST
  chmod 600 "${PLIST_PATH}.tmp.$$"
  mv "${PLIST_PATH}.tmp.$$" "$PLIST_PATH"
  write_marker "$PLIST_PATH" "$PLIST_MARKER"
}

pid_is_ours() {
  local pid="$1" command_line
  [ -n "$pid" ] || return 1
  kill -0 "$pid" 2>/dev/null || return 1
  command_line="$(ps -p "$pid" -o command= 2>/dev/null || true)"
  printf '%s' "$command_line" | grep -Fq "$BIN_PATH"
}

wait_for_exit() {
  local pid="$1" i
  for i in $(seq 1 50); do
    if ! kill -0 "$pid" 2>/dev/null; then return 0; fi
    sleep 0.1
done
  return 1
}

port_is_busy() {
  local port
  port="${LISTEN_ADDR##*:}"
  if command -v lsof >/dev/null 2>&1 && lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then
    return 0
  fi
  return 1
}

start_direct() {
  local old_pid=""
  if [ -f "$PID_FILE" ]; then old_pid="$(cat "$PID_FILE" 2>/dev/null || true)"; fi
  if [ -n "$old_pid" ] && pid_is_ours "$old_pid"; then
    return 0
  fi
  rm -f "$PID_FILE"
  if port_is_busy; then die "port ${LISTEN_ADDR} is already in use by an unknown process; refusing to stop or reuse it"; fi
  : > "$LOG_FILE"
  : > "$ERR_FILE"
  chmod 600 "$LOG_FILE" "$ERR_FILE"
  (cd "$APP_DIR"; nohup "$WRAPPER_PATH" >>"$LOG_FILE" 2>>"$ERR_FILE" </dev/null & echo $! > "$PID_FILE")
  sleep 0.2
}

start_launchd() {
  local domain="gui/$(id -u)"
  write_plist
  if launchctl print "${domain}/${LABEL}" >/dev/null 2>&1; then
    launchctl kickstart -k "${domain}/${LABEL}" >/dev/null 2>&1 || true
    return 0
  fi
  if port_is_busy; then die "port ${LISTEN_ADDR} is already in use by an unknown process; refusing to stop or reuse it"; fi
  launchctl bootstrap "$domain" "$PLIST_PATH"
  launchctl kickstart -k "${domain}/${LABEL}" >/dev/null 2>&1 || true
}

start_service() {
  [ -x "$WRAPPER_PATH" ] || die "not installed; run install first"
  if [ "$USE_LAUNCHD" -eq 1 ]; then
    start_launchd
  else
    start_direct
  fi
}

stop_direct() {
  local pid=""
  [ -f "$PID_FILE" ] && pid="$(cat "$PID_FILE" 2>/dev/null || true)"
  [ -n "$pid" ] || return 0
  if ! pid_is_ours "$pid"; then
    warn "refusing to stop PID ${pid}: it is not this install's gateway"
    rm -f "$PID_FILE"
    return 0
  fi
  kill -TERM "$pid" 2>/dev/null || true
  if ! wait_for_exit "$pid"; then
    kill -KILL "$pid" 2>/dev/null || true
  fi
  rm -f "$PID_FILE"
}

stop_launchd() {
  launchctl bootout "gui/$(id -u)" "$PLIST_PATH" >/dev/null 2>&1 || true
}

stop_service() {
  if [ "$USE_LAUNCHD" -eq 1 ]; then stop_launchd; else stop_direct; fi
}

wait_for_http() {
  local i status
  for i in $(seq 1 100); do
    status="$(curl --silent --output /dev/null --write-out '%{http_code}' --max-time 2 "${BASE_URL}/" 2>/dev/null || true)"
    if [ "$status" = "200" ]; then
      return 0
    fi
    sleep 0.2
  done
  warn "gateway did not become ready; recent errors:"
  tail -n 30 "$ERR_FILE" 2>/dev/null || true
  return 1
}

account_count() {
  local cookie_file="$1"
  curl --fail --silent --max-time 5 -c "$cookie_file" -b "$cookie_file" "${BASE_URL}/api/health" 2>/dev/null \
    | sed -n 's/.*"accountCount":\([0-9][0-9]*\).*/\1/p'
}

login_admin() {
  local cookie_file="$1" response
  response="$(printf '{"password":"%s"}' "$(printf '%s' "$ADMIN_PASSWORD" | sed 's/\\/\\\\/g; s/"/\\"/g')" \
    | curl --fail --silent --show-error --max-time 10 -c "$cookie_file" -b "$cookie_file" \
      -H 'Content-Type: application/json' -X POST --data-binary @- \
      "${BASE_URL}/api/admin/login" 2>&1)" || die "admin login failed; check the password and ${ERR_FILE}"
  printf '%s' "$response" | grep -q 'authenticated' || die "admin login returned an unexpected response"
}

create_api_key() {
  local cookie_file="$1" response key
  response="$(curl --fail --silent --show-error --max-time 10 -c "$cookie_file" -b "$cookie_file" \
    -H 'Content-Type: application/json' -X POST \
    --data '{"name":"Codex CLI (local)"}' "${BASE_URL}/api/admin/keys" 2>&1)" \
    || die "could not create an API key"
  key="$(printf '%s' "$response" | sed -n 's/.*"key":"\([^"]*\)".*/\1/p')"
  case "$key" in
    m365_*) ;;
    *) die "gateway did not return an API key" ;;
  esac
  umask 077
  printf '%s\n' "$key" > "${API_KEY_FILE}.tmp.$$"
  chmod 600 "${API_KEY_FILE}.tmp.$$"
  mv "${API_KEY_FILE}.tmp.$$" "$API_KEY_FILE"
}

wait_for_account() {
  local cookie_file="$1" i count
  [ "$WAIT_FOR_AUTH" -eq 1 ] || return 0
  log "opening ${BASE_URL}; authorize your own M365 account in the browser"
  if command -v open >/dev/null 2>&1; then
    open "$BASE_URL" >/dev/null 2>&1 || warn "could not open the browser; visit ${BASE_URL} manually"
  else
    warn "open command is unavailable; visit ${BASE_URL} manually"
  fi
  log "in the console: Accounts -> Start authorization -> finish Microsoft sign-in"
  log "waiting up to 10 minutes for an authorized M365 account"
  for i in $(seq 1 300); do
    count="$(account_count "$cookie_file" || true)"
    if [ -n "$count" ] && [ "$count" -gt 0 ] 2>/dev/null; then
      log "M365 account authorization detected"
      return 0
    fi
    sleep 2
  done
  die "timed out waiting for M365 authorization; rerun after completing the browser flow"
}

verify_models() {
  local body
  [ -f "$API_KEY_FILE" ] || die "API key file is missing"
  body="$(printf 'header = "Authorization: Bearer %s"\n' "$(cat "$API_KEY_FILE")" \
    | curl --config - --fail --silent --show-error --max-time 10 "${BASE_URL}/v1/models")" \
    || die "gateway model catalog request failed"
  printf '%s' "$body" | grep -q 'gpt-5.6-reasoning' \
    || die "gateway catalog does not contain gpt-5.6-reasoning"
}

write_catalog() {
  mkdir -p "$CODEX_HOME_DIR"
  if [ -e "$CODEX_CATALOG_PATH" ] && ! file_matches_marker "$CODEX_CATALOG_PATH" "$CODEX_CATALOG_MARKER"; then
    die "refusing to overwrite an existing or modified Codex catalog: ${CODEX_CATALOG_PATH}"
  fi
  cat > "${CODEX_CATALOG_PATH}.tmp.$$" <<'EOF_CATALOG'
{
  "models": [
    {
      "additional_speed_tiers": [],
      "auto_compact_token_limit": 115000,
      "availability_nux": null,
      "base_instructions": "You are Codex, a coding agent. You and the user share the same workspace and collaborate to achieve the user's goals.",
      "context_window": 128000,
      "default_reasoning_level": "medium",
      "default_reasoning_summary": "none",
      "description": "M365 Copilot gateway reasoning model.",
      "display_name": "GPT-5.6 Reasoning",
      "effective_context_window_percent": 95,
      "experimental_supported_tools": [],
      "input_modalities": ["text", "image"],
      "max_context_window": 128000,
      "priority": 1001,
      "service_tiers": [],
      "shell_type": "shell_command",
      "slug": "gpt-5.6-reasoning",
      "support_verbosity": false,
      "supported_in_api": true,
      "supported_reasoning_levels": [
        {"description":"Disable additional reasoning","effort":"none"},
        {"description":"Fast responses with minimal reasoning","effort":"minimal"},
        {"description":"Fast responses with lighter reasoning","effort":"low"},
        {"description":"Balances speed and reasoning depth for everyday tasks","effort":"medium"},
        {"description":"Greater reasoning depth for complex problems","effort":"high"},
        {"description":"Extra high reasoning depth for complex problems","effort":"xhigh"}
      ],
      "supports_image_detail_original": false,
      "supports_parallel_tool_calls": false,
      "supports_reasoning_summaries": true,
      "supports_search_tool": false,
      "truncation_policy": {"limit":10000,"mode":"bytes"},
      "upgrade": null,
      "visibility": "list"
    }
  ]
}
EOF_CATALOG
  chmod 600 "${CODEX_CATALOG_PATH}.tmp.$$"
  mv "${CODEX_CATALOG_PATH}.tmp.$$" "$CODEX_CATALOG_PATH"
  write_marker "$CODEX_CATALOG_PATH" "$CODEX_CATALOG_MARKER"
}

write_codex_profile() {
  local key_file="$API_KEY_FILE"
  mkdir -p "$CODEX_HOME_DIR" "$(dirname "$CODEX_LAUNCHER")"
  if [ -e "$CODEX_PROFILE_PATH" ] && ! file_matches_marker "$CODEX_PROFILE_PATH" "$CODEX_PROFILE_MARKER"; then
    die "refusing to overwrite an existing or modified Codex profile: ${CODEX_PROFILE_PATH}"
  fi
  if [ -e "$CODEX_LAUNCHER" ] && ! file_matches_marker "$CODEX_LAUNCHER" "$CODEX_LAUNCHER_MARKER"; then
    die "refusing to overwrite an existing or modified launcher: ${CODEX_LAUNCHER}"
  fi
  {
    printf '# managed by m365-copilot2api setup\n'
    cat <<EOF_PROFILE
model_provider = "m365-copilot2api"
model = "gpt-5.6-reasoning"
model_reasoning_effort = "medium"
model_catalog_json = $(quote_sh "$CODEX_CATALOG_PATH")

[model_providers.m365-copilot2api]
name = "M365 Copilot (local)"
base_url = $(quote_sh "${BASE_URL}/v1")
env_key = "M365_API_KEY"
wire_api = "responses"
requires_openai_auth = false
EOF_PROFILE
  } > "${CODEX_PROFILE_PATH}.tmp.$$"
  chmod 600 "${CODEX_PROFILE_PATH}.tmp.$$"
  mv "${CODEX_PROFILE_PATH}.tmp.$$" "$CODEX_PROFILE_PATH"
  write_marker "$CODEX_PROFILE_PATH" "$CODEX_PROFILE_MARKER"
  cat > "${CODEX_LAUNCHER}.tmp.$$" <<EOF_LAUNCHER
#!/usr/bin/env bash
# managed by m365-copilot2api setup
set -euo pipefail
KEY_FILE=$(quote_sh "$key_file")
CODEX_BIN=$(quote_sh "${CODEX_BIN:-}")
CODEX_HOME_PATH=$(quote_sh "$CODEX_HOME_DIR")
[ -r "\$KEY_FILE" ] || { echo "M365 API key is missing: \$KEY_FILE" >&2; exit 1; }
[ -n "\$CODEX_BIN" ] || { echo "Codex CLI was not found when setup ran" >&2; exit 1; }
export CODEX_HOME="\$CODEX_HOME_PATH"
export M365_API_KEY="\$(cat "\$KEY_FILE")"
exec "\$CODEX_BIN" --profile ${CODEX_PROFILE_NAME} "\$@"
EOF_LAUNCHER
  chmod 700 "${CODEX_LAUNCHER}.tmp.$$"
  mv "${CODEX_LAUNCHER}.tmp.$$" "$CODEX_LAUNCHER"
  write_marker "$CODEX_LAUNCHER" "$CODEX_LAUNCHER_MARKER"
}

find_codex() {
  CODEX_BIN="$(command -v codex 2>/dev/null || true)"
  if [ -z "$CODEX_BIN" ]; then
    warn "Codex CLI was not found. Install it from https://developers.openai.com/codex/"
    warn "After installing Codex, rerun this script to create the launcher."
    return 1
  fi
  return 0
}

install_gateway() {
  local arch="$1"
  if [ -n "$LOCAL_BINARY" ]; then
    install_local_binary "$arch"
  else
    download_release_binary "$arch"
  fi
  write_wrapper
}

install_command() {
  local arch cookie_file count
  check_platform
  case "$LISTEN_ADDR" in
    127.0.0.1:*|localhost:*) ;;
    *) die "M365_SETUP_LISTEN must bind to loopback (127.0.0.1 or localhost)" ;;
  esac
  arch="$(architecture)"
  mkdir -p "$DATA_DIR" "$APP_DIR"
  chmod 700 "$DATA_DIR" "$APP_DIR"
  load_master_key

  if [ -n "$LOCAL_BINARY" ] || [ ! -x "$BIN_PATH" ]; then
    install_gateway "$arch"
  else
    verify_binary_arch "$BIN_PATH" "$arch"
    write_wrapper
  fi

  find_codex || true
  if [ -f "$API_KEY_FILE" ]; then
    [ -f "$ENV_FILE" ] || die "runtime.env with the original master key is missing; refusing to reuse token data"
    start_service
    wait_for_http || die "gateway failed to start"
    verify_models
    if [ -n "${CODEX_BIN:-}" ]; then
      write_catalog
      write_codex_profile
    fi
    log "existing installation is ready; preserved gateway data and API key"
    log "launch Codex with: ${CODEX_LAUNCHER}"
    return
  fi

  load_admin_password
  write_runtime_env "$ADMIN_PASSWORD"
  start_service
  wait_for_http || die "gateway failed to start"

  cookie_file="$(mktemp "${TMPDIR:-/tmp}/m365-copilot2api-cookie.XXXXXX")"
  chmod 600 "$cookie_file"
  trap 'rm -f "${cookie_file:-}"' RETURN
  login_admin "$cookie_file"
  if [ -f "${DATA_DIR}/api-keys.json" ] && ! [ -f "$API_KEY_FILE" ]; then
    if curl --fail --silent --max-time 5 -b "$cookie_file" "${BASE_URL}/api/admin/keys" \
        | grep -q 'Codex CLI (local)'; then
      die "a prior Codex key exists but its secret file is missing; revoke that key in the gateway console before rerunning setup"
    fi
  fi
  count="$(account_count "$cookie_file" || true)"
  if [ -z "$count" ] || [ "$count" -eq 0 ] 2>/dev/null; then
    wait_for_account "$cookie_file"
  fi
  create_api_key "$cookie_file"
  verify_models
  if [ -n "${CODEX_BIN:-}" ]; then
    write_catalog
    write_codex_profile
  fi
  trap - RETURN
  rm -f "$cookie_file"
  # Keep the local bootstrap password in its mode-0600 file: the gateway can
  # use M365_ADMIN_PASSWORD_BOOTSTRAP_FILE to load the persisted administrator secret.
  log "installed gateway at ${BIN_PATH}"
  log "local data: ${DATA_DIR}"
  log "gateway: ${BASE_URL}"
  if [ -n "${CODEX_BIN:-}" ]; then
    log "launch Codex with: ${CODEX_LAUNCHER}"
    log "default model: gpt-5.6-reasoning"
  else
    warn "Codex profile was not written because Codex CLI is not installed"
  fi
  log "CC Switch is optional; configure it through its UI and do not share this API key"
}

status_command() {
  local count
  if [ "$USE_LAUNCHD" -eq 1 ]; then
    if launchctl print "gui/$(id -u)/${LABEL}" >/dev/null 2>&1; then
      log "LaunchAgent loaded: ${PLIST_PATH}"
    else
      log "LaunchAgent not loaded"
    fi
  else
    if [ -f "$PID_FILE" ] && pid_is_ours "$(cat "$PID_FILE")"; then
      log "gateway process running: PID $(cat "$PID_FILE")"
    else
      log "gateway process not running"
    fi
  fi
  if [ -f "$API_KEY_FILE" ] && printf 'header = "Authorization: Bearer %s"\n' "$(cat "$API_KEY_FILE")" \
      | curl --config - --fail --silent --max-time 5 "${BASE_URL}/v1/models" >/dev/null 2>&1; then
    log "gateway reachable at ${BASE_URL}; API key accepted"
  elif curl --silent --output /dev/null --write-out '%{http_code}' --max-time 5 "${BASE_URL}/" 2>/dev/null | grep -q '^200$'; then
    log "gateway reachable at ${BASE_URL}"
  else
    log "gateway is not reachable at ${BASE_URL}"
  fi
}

uninstall_command() {
  check_platform
  stop_service
  remove_managed_file "$PLIST_PATH" "$PLIST_MARKER" "LaunchAgent"
  remove_managed_file "$WRAPPER_PATH" "$WRAPPER_MARKER" "runtime wrapper"
  remove_managed_file "$CODEX_LAUNCHER" "$CODEX_LAUNCHER_MARKER" "Codex launcher"
  remove_managed_file "$CODEX_PROFILE_PATH" "$CODEX_PROFILE_MARKER" "Codex profile"
  remove_managed_file "$CODEX_CATALOG_PATH" "$CODEX_CATALOG_MARKER" "Codex model catalog"
  log "preserved data and secrets at ${DATA_DIR}; remove that directory manually only if desired"
}

main() {
  local command="${1:-install}"
  if [ "$command" = "--help" ] || [ "$command" = "-h" ]; then usage; exit 0; fi
  shift || true
  parse_options "$@"
  case "$command" in
    install) install_command ;;
    start) check_platform; start_service; wait_for_http >/dev/null; log "gateway started at ${BASE_URL}" ;;
    stop) check_platform; stop_service; log "gateway stopped" ;;
    restart) check_platform; stop_service; start_service; wait_for_http >/dev/null; log "gateway restarted at ${BASE_URL}" ;;
    status) check_platform; status_command ;;
    uninstall) uninstall_command ;;
    *) usage; die "unknown command: ${command}" ;;
  esac
}

main "$@"
