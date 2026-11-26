#!/usr/bin/env bash
# Offline end-to-end test for setup-macos-codex.sh.
# Uses a temporary HOME, local gateway binary, local Codex/OAuth protocol stubs,
# and an egress-blocking curl shim. Never performs real Microsoft OAuth or
# touches the caller's Codex/CC Switch state.
set -euo pipefail
umask 077

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
SETUP_SCRIPT="${ROOT_DIR}/scripts/setup-macos-codex.sh"

if [ "$(uname -s)" != "Darwin" ]; then
  echo "SKIP: macOS-only setup test" >&2
  exit 0
fi

require() { command -v "$1" >/dev/null 2>&1 || { echo "missing test dependency: $1" >&2; exit 1; }; }
if command -v go >/dev/null 2>&1; then
  GO_BIN="$(command -v go)"
elif [ -x /usr/local/go/bin/go ]; then
  GO_BIN=/usr/local/go/bin/go
else
  echo "missing test dependency: go" >&2
  exit 1
fi
require file
require curl
require shasum
require python3
REAL_CODEX="$(command -v codex 2>/dev/null || true)"
ORIGINAL_PATH="$PATH"
[ -n "$REAL_CODEX" ] || { echo "Codex CLI is required for the real-client E2E portion" >&2; exit 1; }

TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/m365 copilot setup e2e.XXXXXX")"
TEST_HOME="${TEST_ROOT}/home"
FAKE_BIN="${TEST_ROOT}/bin"
GATEWAY_BINARY="${TEST_ROOT}/gateway"
DATA_DIR="${TEST_ROOT}/data"
CODEX_HOME_DIR="${TEST_HOME}/.codex"
CAPTURE="${TEST_ROOT}/codex-capture"
REAL_CURL="$(command -v curl)"

free_port() {
  python3 - <<'PY'
import socket
s = socket.socket()
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
PY
}
PORT="$(free_port)"
BASE_URL="http://127.0.0.1:${PORT}"
MOCK_PORT="$(free_port)"
MOCK_BASE_URL="http://127.0.0.1:${MOCK_PORT}"
MOCK_CAPTURE="${TEST_ROOT}/codex-request.json"
RELEASE_PORT="$(free_port)"
RELEASE_HOME="${TEST_ROOT}/release-home"
RELEASE_DATA="${TEST_ROOT}/release-data"
RELEASE_APP="${TEST_ROOT}/release-app"

cleanup() {
  HOME="$TEST_HOME" CODEX_HOME="$CODEX_HOME_DIR" M365_SETUP_DATA_DIR="$DATA_DIR" \
    M365_SETUP_APP_DIR="${TEST_ROOT}/app" M365_SETUP_LISTEN="127.0.0.1:${PORT}" \
    "$SETUP_SCRIPT" stop >/dev/null 2>&1 || true
  HOME="$RELEASE_HOME" CODEX_HOME="${RELEASE_HOME}/.codex" M365_SETUP_DATA_DIR="$RELEASE_DATA" \
    M365_SETUP_APP_DIR="$RELEASE_APP" M365_SETUP_LISTEN="127.0.0.1:${RELEASE_PORT}" \
    "$SETUP_SCRIPT" stop --no-launchd >/dev/null 2>&1 || true
  [ -n "${MOCK_PID:-}" ] && kill "$MOCK_PID" 2>/dev/null || true
  [ -n "${OAUTH_PID:-}" ] && kill "$OAUTH_PID" 2>/dev/null || true
  [ -n "${CONFLICT_PID:-}" ] && kill "$CONFLICT_PID" 2>/dev/null || true
  rm -rf "$TEST_ROOT"
}
trap cleanup EXIT INT TERM

mkdir -p "$TEST_HOME" "$FAKE_BIN" "$CODEX_HOME_DIR" "${TEST_HOME}/.cc-switch"
printf 'model = "safe-sentinel"\n' > "${CODEX_HOME_DIR}/config.toml"
printf 'existing-cc-switch-state\n' > "${TEST_HOME}/.cc-switch/state"
CODEX_CONFIG_HASH="$(shasum -a 256 "${CODEX_HOME_DIR}/config.toml" | awk '{print $1}')"
CC_SWITCH_HASH="$(shasum -a 256 "${TEST_HOME}/.cc-switch/state" | awk '{print $1}')"

# Fake Codex verifies launcher arguments and provider-specific API key use.
cat > "${FAKE_BIN}/codex" <<'EOF_CODEX'
#!/usr/bin/env bash
set -euo pipefail
[ "${1:-}" = "--profile" ] || { echo "missing profile" >&2; exit 1; }
[ "${2:-}" = "m365-copilot" ] || { echo "wrong profile" >&2; exit 1; }
[ -n "${M365_API_KEY:-}" ] || { echo "missing provider key" >&2; exit 1; }
[ "${OPENAI_API_KEY:-}" = "preexisting-openai-key" ] || { echo "pre-existing OPENAI_API_KEY changed" >&2; exit 1; }
[ "${CODEX_HOME:-}" = "${EXPECTED_CODEX_HOME}" ] || { echo "wrong CODEX_HOME" >&2; exit 1; }
printf '%s\n' "profile=${2}" > "${CODEX_CAPTURE}"
printf '%s\n' "model=gpt-5.6-reasoning" >> "${CODEX_CAPTURE}"
printf '%s\n' "provider_key_present=yes" >> "${CODEX_CAPTURE}"
printf '%s\n' "openai_key_preserved=yes" >> "${CODEX_CAPTURE}"
EOF_CODEX

cat > "${FAKE_BIN}/curl" <<EOF_CURL
#!/usr/bin/env bash
set -euo pipefail
url=""
out=""
args=("\$@")
for ((i=0; i<\${#args[@]}; i++)); do
  arg="\${args[\$i]}"
  case "\$arg" in
    -o|--output) ((i+=1)); out="\${args[\$i]}" ;;
    http://*|https://*) url="\$arg" ;;
  esac
done
case "\$url" in
  https://github.com/*/releases/*/m365-copilot2api-darwin-*)
    asset="\${url##*/}"
    printf '%s\\n' "\$asset" >> "${TEST_ROOT}/release-assets-requested"
    [ -n "\$out" ] || { echo "release downloader did not specify output path" >&2; exit 96; }
    cp "${TEST_ROOT}/release-fixtures/\$asset" "\$out"
    exit 0 ;;
  https://github.com/*/releases/*/checksums.txt)
    printf '%s\\n' 'checksums.txt' >> "${TEST_ROOT}/release-assets-requested"
    [ -n "\$out" ] || { echo "release downloader did not specify checksum output path" >&2; exit 96; }
    if [ "\${M365_SETUP_BAD_CHECKSUM:-0}" = 1 ]; then
      asset="$(basename "${TEST_ROOT}/release-fixtures/m365-copilot2api-darwin-arm64")"
      [ -f "${TEST_ROOT}/release-fixtures/m365-copilot2api-darwin-amd64" ] && asset=m365-copilot2api-darwin-amd64
      printf '%064d  %s\\n' 0 "\$asset" > "\$out"
    else
      cp "${TEST_ROOT}/release-fixtures/checksums.txt" "\$out"
    fi
    exit 0 ;;
esac
for arg in "\${args[@]}"; do
  case "\$arg" in
    http://127.0.0.1:*|http://localhost:*) ;;
    http://*|https://*) echo "unexpected egress blocked: \$arg" >> "${TEST_ROOT}/egress-attempt"; exit 97 ;;
  esac
done
exec "${REAL_CURL}" "\$@"
EOF_CURL

cat > "${FAKE_BIN}/open" <<EOF_OPEN
#!/usr/bin/env bash
set -euo pipefail
case "\${1:-}" in
  http://127.0.0.1:*|http://localhost:*) printf '%s\\n' "\$1" >> "${TEST_ROOT}/opened-local-urls" ;;
  *) echo "unexpected browser URL: \${1:-}" >> "${TEST_ROOT}/egress-attempt"; exit 97 ;;
esac
EOF_OPEN
cat > "${FAKE_BIN}/launchctl" <<'EOF_LAUNCHCTL'
#!/usr/bin/env bash
set -euo pipefail
state="${TEST_LAUNCHD_STATE:?}"
case "${1:-}" in
  print)
    [ -f "$state" ] || exit 1
    pid="$(head -n 1 "$state")"
    kill -0 "$pid" 2>/dev/null
    ;;
  bootstrap)
    plist="${3:?missing launch agent plist}"
    python3 -I - "$plist" "$state" <<'PY'
import os, plistlib, subprocess, sys
plist_path, state_path = sys.argv[1:]
with open(plist_path, "rb") as f:
    plist = plistlib.load(f)
stdout = open(plist["StandardOutPath"], "ab", buffering=0)
stderr = open(plist["StandardErrorPath"], "ab", buffering=0)
proc = subprocess.Popen(plist["ProgramArguments"], cwd=plist["WorkingDirectory"],
                        stdin=subprocess.DEVNULL, stdout=stdout, stderr=stderr,
                        start_new_session=True, env=os.environ.copy())
with open(state_path, "w") as f:
    f.write(str(proc.pid)+"\n"+plist_path+"\n")
PY
    ;;
  kickstart) exit 0 ;;
  bootout)
    if [ -f "$state" ]; then
      pid="$(head -n 1 "$state")"
      recorded_plist="$(sed -n '2p' "$state")"
      if [ -z "${3:-}" ] || [ "$recorded_plist" = "$3" ]; then
        kill -TERM "$pid" 2>/dev/null || true
        for _ in $(seq 1 50); do
          kill -0 "$pid" 2>/dev/null || break
          sleep 0.1
        done
        kill -KILL "$pid" 2>/dev/null || true
        rm -f "$state"
      fi
    fi
    ;;
  *) echo "unexpected launchctl command: ${1:-}" >&2; exit 98 ;;
esac
EOF_LAUNCHCTL
chmod 700 "${FAKE_BIN}/codex" "${FAKE_BIN}/curl" "${FAKE_BIN}/open" "${FAKE_BIN}/launchctl"

printf '[e2e] build gateway and prepare local release fixture\n'
"$GO_BIN" build -o "$GATEWAY_BINARY" ./cmd/server
mkdir -p "${TEST_ROOT}/release-fixtures"
case "$(uname -m)" in
  arm64) RELEASE_ASSET=m365-copilot2api-darwin-arm64 ;;
  x86_64) RELEASE_ASSET=m365-copilot2api-darwin-amd64 ;;
  *) echo "unsupported test architecture: $(uname -m)" >&2; exit 1 ;;
esac
cp "$GATEWAY_BINARY" "${TEST_ROOT}/release-fixtures/${RELEASE_ASSET}"
shasum -a 256 "${TEST_ROOT}/release-fixtures/${RELEASE_ASSET}" \
  | sed "s#${TEST_ROOT}/release-fixtures/##" > "${TEST_ROOT}/release-fixtures/checksums.txt"

export HOME="$TEST_HOME"
export CODEX_HOME="$CODEX_HOME_DIR"
export PATH="${FAKE_BIN}:$(dirname "$REAL_CODEX"):${ORIGINAL_PATH}"
export TEST_LAUNCHD_STATE="${TEST_ROOT}/launchd-state"
export CODEX_CAPTURE="$CAPTURE"
export EXPECTED_CODEX_HOME="$CODEX_HOME_DIR"
export OPENAI_API_KEY='preexisting-openai-key'
export M365_SETUP_ADMIN_PASSWORD='offline-e2e-password-2026'
export M365_SETUP_DATA_DIR="$DATA_DIR"
export M365_SETUP_APP_DIR="${TEST_ROOT}/app"
export M365_SETUP_LISTEN="127.0.0.1:${PORT}"

fetch_models_with_local_key() {
  printf 'header = "Authorization: Bearer %s"\n' "$(cat "${DATA_DIR}/codex-api-key")" \
    | curl --config - --fail --silent "${BASE_URL}/v1/models"
}

printf '[e2e] release download and checksum verification\n'
M365_SETUP_RELEASE_REPO='offline/test' M365_SETUP_RELEASE_TAG='v-test' \
  M365_SETUP_ADMIN_PASSWORD='offline-e2e-password-2026' \
  M365_SETUP_DATA_DIR="$RELEASE_DATA" M365_SETUP_APP_DIR="$RELEASE_APP" \
  M365_SETUP_LISTEN="127.0.0.1:${RELEASE_PORT}" HOME="$RELEASE_HOME" CODEX_HOME="${RELEASE_HOME}/.codex" \
  "$SETUP_SCRIPT" install --no-launchd --skip-auth-wait --non-interactive >/dev/null
[ -f "${RELEASE_APP}/m365-copilot2api" ]
[ "$(shasum -a 256 "${RELEASE_APP}/m365-copilot2api" | awk '{print $1}')" = "$(shasum -a 256 "$GATEWAY_BINARY" | awk '{print $1}')" ]
grep -q "$RELEASE_ASSET" "${TEST_ROOT}/release-assets-requested"
HOME="$RELEASE_HOME" CODEX_HOME="${RELEASE_HOME}/.codex" M365_SETUP_DATA_DIR="$RELEASE_DATA" \
  M365_SETUP_APP_DIR="$RELEASE_APP" M365_SETUP_LISTEN="127.0.0.1:${RELEASE_PORT}" \
  "$SETUP_SCRIPT" stop --no-launchd >/dev/null

printf '[e2e] reject a bad checksum before installing\n'
if M365_SETUP_BAD_CHECKSUM=1 M365_SETUP_RELEASE_REPO='offline/test' M365_SETUP_RELEASE_TAG='v-test' \
  M365_SETUP_ADMIN_PASSWORD='offline-e2e-password-2026' \
  M365_SETUP_DATA_DIR="${TEST_ROOT}/bad-data" M365_SETUP_APP_DIR="${TEST_ROOT}/bad-app" \
  M365_SETUP_LISTEN="127.0.0.1:${RELEASE_PORT}" HOME="${TEST_ROOT}/bad-home" CODEX_HOME="${TEST_ROOT}/bad-home/.codex" \
  "$SETUP_SCRIPT" install --no-launchd --skip-auth-wait --non-interactive >/dev/null 2>&1; then
  echo 'bad checksum was accepted' >&2
  exit 1
fi
[ ! -e "${TEST_ROOT}/bad-app/m365-copilot2api" ]

printf '[e2e] first install using the generated LaunchAgent plist (offline shim)\n'
install_output="$("$SETUP_SCRIPT" install --binary "$GATEWAY_BINARY" --skip-auth-wait --non-interactive 2>&1)"
printf '%s\n' "$install_output"
[ ! -e "${TEST_ROOT}/egress-attempt" ] || { echo "unexpected external request attempted" >&2; exit 1; }

[ -x "${TEST_HOME}/.local/bin/codex-m365" ]
[ -f "${CODEX_HOME_DIR}/m365-copilot.config.toml" ]
[ -f "${CODEX_HOME_DIR}/m365-copilot-model-catalog.json" ]
[ -f "${DATA_DIR}/codex-api-key" ]
grep -q 'gpt-5.6-reasoning' "${CODEX_HOME_DIR}/m365-copilot.config.toml"
grep -q 'gpt-5.6-reasoning' "${CODEX_HOME_DIR}/m365-copilot-model-catalog.json"
[ "$(stat -f '%Lp' "${DATA_DIR}/codex-api-key")" = "600" ]
[ "$(stat -f '%Lp' "${DATA_DIR}/runtime.env")" = "600" ]
[ "$(stat -f '%Lp' "${DATA_DIR}/admin-password-bootstrap")" = "600" ]
API_KEY="$(cat "${DATA_DIR}/codex-api-key")"
! printf '%s' "$install_output" | grep -Fq "$API_KEY"
! grep -Fq "$API_KEY" "${CODEX_HOME_DIR}/m365-copilot.config.toml"
! grep -Fq "$API_KEY" "${DATA_DIR}/server.log"
! grep -Fq "$API_KEY" "${DATA_DIR}/server-error.log"
[ "$(shasum -a 256 "${CODEX_HOME_DIR}/config.toml" | awk '{print $1}')" = "$CODEX_CONFIG_HASH" ]
[ "$(shasum -a 256 "${TEST_HOME}/.cc-switch/state" | awk '{print $1}')" = "$CC_SWITCH_HASH" ]

printf '[e2e] authenticated model endpoint\n'
models="$(fetch_models_with_local_key)"
printf '%s' "$models" | grep -q 'gpt-5.6-reasoning'

printf '[e2e] real Codex profile parsing\n'
CODEX_HOME="$CODEX_HOME_DIR" "$REAL_CODEX" exec --profile m365-copilot --help >/dev/null

printf '[e2e] real Codex Responses request against a loopback mock\n'
python3 -I - "$MOCK_PORT" "$MOCK_CAPTURE" <<'PY' >"${TEST_ROOT}/mock-server.log" 2>&1 &
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
port, capture = int(sys.argv[1]), sys.argv[2]
class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, *_): pass
    def do_GET(self):
        body=json.dumps({"object":"list","data":[{"id":"gpt-5.6-reasoning"}]}).encode()
        self.send_response(200); self.send_header("Content-Type","application/json")
        self.send_header("Content-Length",str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_POST(self):
        request=json.loads(self.rfile.read(int(self.headers.get("Content-Length","0"))) or b"{}")
        with open(capture,"w") as f: json.dump({"path":self.path,"authorization":self.headers.get("Authorization"),"body":request},f)
        rid,mid="resp_e2e","msg_e2e"
        message={"id":mid,"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"OK","annotations":[]}]}
        response={"id":rid,"object":"response","created_at":1,"status":"completed","model":request.get("model","gpt-5.6-reasoning"),"output":[message],"parallel_tool_calls":False,"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}
        events=[
          {"type":"response.created","response":{**response,"status":"in_progress","output":[]}},
          {"type":"response.output_item.added","output_index":0,"item":{"id":mid,"type":"message","status":"in_progress","role":"assistant","content":[]}},
          {"type":"response.content_part.added","item_id":mid,"output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}},
          {"type":"response.output_text.delta","item_id":mid,"output_index":0,"content_index":0,"delta":"OK"},
          {"type":"response.output_text.done","item_id":mid,"output_index":0,"content_index":0,"text":"OK"},
          {"type":"response.content_part.done","item_id":mid,"output_index":0,"content_index":0,"part":{"type":"output_text","text":"OK","annotations":[]}},
          {"type":"response.output_item.done","output_index":0,"item":message},
          {"type":"response.completed","response":response}]
        self.send_response(200); self.send_header("Content-Type","text/event-stream")
        self.send_header("Cache-Control","no-cache"); self.send_header("Connection","close"); self.end_headers()
        for event in events:
            self.wfile.write(("event: "+event["type"]+"\ndata: "+json.dumps(event)+"\n\n").encode()); self.wfile.flush()
        self.wfile.write(b"data: [DONE]\n\n"); self.wfile.flush(); self.close_connection=True
HTTPServer(("127.0.0.1",port),Handler).serve_forever()
PY
MOCK_PID=$!
for _ in $(seq 1 50); do
  if curl --silent --output /dev/null --max-time 1 "${MOCK_BASE_URL}/v1/models"; then break; fi
  sleep 0.1
done
if ! env -u OPENAI_API_KEY CODEX_HOME="$CODEX_HOME_DIR" M365_API_KEY="$API_KEY" \
  "$REAL_CODEX" exec --profile m365-copilot --ephemeral --json --skip-git-repo-check \
  --sandbox read-only --color never -C "$TEST_ROOT" \
  -c "model_providers.m365-copilot2api.base_url=\"${MOCK_BASE_URL}/v1\"" \
  'Reply with exactly OK.' >"${TEST_ROOT}/codex-output.jsonl" 2>"${TEST_ROOT}/codex-error.log"; then
  cat "${TEST_ROOT}/codex-error.log" >&2
  cat "${TEST_ROOT}/codex-output.jsonl" >&2
  exit 1
fi
kill "$MOCK_PID" 2>/dev/null || true
MOCK_PID=""
[ -f "$MOCK_CAPTURE" ]
grep -q 'gpt-5.6-reasoning' "$MOCK_CAPTURE"
grep -q "Bearer ${API_KEY}" "$MOCK_CAPTURE"
grep -q 'OK' "${TEST_ROOT}/codex-output.jsonl"
[ ! -e "${TEST_ROOT}/egress-attempt" ] || { echo "unexpected external request attempted" >&2; exit 1; }

printf '[e2e] generated launcher isolates provider credentials\n'
OPENAI_API_KEY='preexisting-openai-key' EXPECTED_CODEX_HOME="$CODEX_HOME_DIR" \
  "${TEST_HOME}/.local/bin/codex-m365" --version
grep -q 'profile=m365-copilot' "$CAPTURE"
grep -q 'model=gpt-5.6-reasoning' "$CAPTURE"
grep -q 'provider_key_present=yes' "$CAPTURE"
grep -q 'openai_key_preserved=yes' "$CAPTURE"

printf '[e2e] missing API key is detected without creating an orphan\n'
mv "${DATA_DIR}/codex-api-key" "${TEST_ROOT}/saved-codex-api-key"
if "$SETUP_SCRIPT" install --binary "$GATEWAY_BINARY" --skip-auth-wait --non-interactive >/dev/null 2>&1; then
  echo 'setup silently created a replacement key after losing the old key' >&2
  exit 1
fi
mv "${TEST_ROOT}/saved-codex-api-key" "${DATA_DIR}/codex-api-key"
KEY_RECORDS="$(python3 -I - "${DATA_DIR}/api-keys.json" <<'PY'
import json,sys
with open(sys.argv[1]) as f: rows=json.load(f).get("keys",[])
print(sum(1 for row in rows if row.get("name")=="Codex CLI (local)"))
PY
)"
[ "$KEY_RECORDS" = "1" ]

printf '[e2e] port conflict refuses an unknown listener\n'
CONFLICT_PORT="$(free_port)"
python3 -I - "$CONFLICT_PORT" <<'PY' >"${TEST_ROOT}/conflict-server.log" 2>&1 &
import sys
from http.server import BaseHTTPRequestHandler,HTTPServer
class H(BaseHTTPRequestHandler):
    def log_message(self,*_): pass
    def do_GET(self):
        body=b"owned-by-test"
        self.send_response(200); self.send_header("Content-Length",str(len(body))); self.end_headers(); self.wfile.write(body)
HTTPServer(("127.0.0.1",int(sys.argv[1])),H).serve_forever()
PY
CONFLICT_PID=$!
for _ in $(seq 1 50); do
  if curl --silent --max-time 1 "http://127.0.0.1:${CONFLICT_PORT}/" >/dev/null; then break; fi
  sleep 0.1
done
if M365_SETUP_ADMIN_PASSWORD='offline-e2e-password-2026' \
  M365_SETUP_DATA_DIR="${TEST_ROOT}/conflict-data" M365_SETUP_APP_DIR="${TEST_ROOT}/conflict-app" \
  M365_SETUP_LISTEN="127.0.0.1:${CONFLICT_PORT}" HOME="${TEST_ROOT}/conflict-home" \
  CODEX_HOME="${TEST_ROOT}/conflict-home/.codex" \
  "$SETUP_SCRIPT" install --binary "$GATEWAY_BINARY" --no-launchd --skip-auth-wait --non-interactive >/dev/null 2>&1; then
  echo 'setup accepted a port owned by an unknown process' >&2
  exit 1
fi
[ "$(curl --fail --silent "http://127.0.0.1:${CONFLICT_PORT}/")" = 'owned-by-test' ]
kill "$CONFLICT_PID" 2>/dev/null || true
CONFLICT_PID=""

printf '[e2e] stop/start and idempotent install\n'
"$SETUP_SCRIPT" stop
"$SETUP_SCRIPT" start
curl --fail --silent "${BASE_URL}/" >/dev/null
"$SETUP_SCRIPT" install --binary "$GATEWAY_BINARY" --skip-auth-wait --non-interactive >/dev/null
fetch_models_with_local_key | grep -q 'gpt-5.6-reasoning'

printf '[e2e] PKCE callback and token exchange against loopback OAuth stub\n'
OAUTH_PORT="$(free_port)"
OAUTH_BASE_URL="http://127.0.0.1:${OAUTH_PORT}"
python3 -I - "$OAUTH_PORT" "${TEST_ROOT}/oauth-stub.log" <<'PY' >"${TEST_ROOT}/oauth-server.log" 2>&1 &
import base64, json, sys, time
from http.server import BaseHTTPRequestHandler, HTTPServer
port=int(sys.argv[1])
claims={"preferred_username":"e2e.user@example.invalid","name":"E2E User","oid":"e2e-oid","tid":"e2e-tenant","exp":int(time.time())+3600}
encoded=base64.urlsafe_b64encode(json.dumps(claims).encode()).decode().rstrip("=")
jwt="e30."+encoded+".offline-test-signature"
class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_): pass
    def do_POST(self):
        length=int(self.headers.get("Content-Length","0")); body=self.rfile.read(length).decode()
        with open(sys.argv[2],"w") as f: f.write(body)
        payload=json.dumps({"access_token":jwt,"refresh_token":"offline-refresh-token","id_token":jwt,"token_type":"Bearer","scope":"offline_access","expires_in":3600}).encode()
        self.send_response(200); self.send_header("Content-Type","application/json")
        self.send_header("Content-Length",str(len(payload))); self.end_headers(); self.wfile.write(payload)
HTTPServer(("127.0.0.1",port),Handler).serve_forever()
PY
OAUTH_PID=$!
printf "export M365_AUTHORIZE_ENDPOINT='%s/authorize'\nexport M365_TOKEN_ENDPOINT='%s/token'\n" \
  "$OAUTH_BASE_URL" "$OAUTH_BASE_URL" >> "${DATA_DIR}/runtime.env"
chmod 600 "${DATA_DIR}/runtime.env"
"$SETUP_SCRIPT" restart >/dev/null
for _ in $(seq 1 50); do
  if curl --silent --output /dev/null --max-time 1 "${BASE_URL}/"; then break; fi
  sleep 0.1
done
COOKIE_JAR="${TEST_ROOT}/oauth-cookies"
printf '{"password":"offline-e2e-password-2026"}' \
  | curl --fail --silent -c "$COOKIE_JAR" -b "$COOKIE_JAR" -H 'Content-Type: application/json' \
      -X POST --data-binary @- "${BASE_URL}/api/admin/login" >/dev/null
AUTH_START="$(curl --fail --silent "${BASE_URL}/api/auth/start")"
AUTH_STATE="$(printf '%s' "$AUTH_START" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["state"])')"
AUTH_URL="$(printf '%s' "$AUTH_START" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["url"])')"
case "$AUTH_URL" in "${OAUTH_BASE_URL}/authorize"*) ;; *) echo "OAuth authorization URL did not use local stub" >&2; exit 1 ;; esac
open "$AUTH_URL"
CALLBACK_URL="http://127.0.0.1:${PORT}/api/auth/callback?code=offline-test-code&state=${AUTH_STATE}"
curl --fail --silent --get --data-urlencode "url=${CALLBACK_URL}" "${BASE_URL}/api/auth/callback" >/dev/null
AUTH_STATUS="$(curl --fail --silent "${BASE_URL}/api/auth/status?state=${AUTH_STATE}")"
printf '%s' "$AUTH_STATUS" | grep -q 'authenticated'
HEALTH="$(curl --fail --silent -b "$COOKIE_JAR" "${BASE_URL}/api/health")"
printf '%s' "$HEALTH" | grep -q '"accountCount":1'
grep -q 'offline-test-code' "${TEST_ROOT}/oauth-stub.log"
! grep -Fq 'offline-refresh-token' "${DATA_DIR}/accounts.json"
! grep -Fq 'offline-test-code' "${DATA_DIR}/server.log"
! grep -Fq 'offline-test-code' "${DATA_DIR}/server-error.log"
kill "$OAUTH_PID" 2>/dev/null || true
OAUTH_PID=""
[ ! -e "${TEST_ROOT}/egress-attempt" ] || { echo "unexpected external request attempted" >&2; exit 1; }

printf '[e2e] pre-existing Codex and CC Switch state remains unchanged\n'
[ "$(shasum -a 256 "${CODEX_HOME_DIR}/config.toml" | awk '{print $1}')" = "$CODEX_CONFIG_HASH" ]
[ "$(shasum -a 256 "${TEST_HOME}/.cc-switch/state" | awk '{print $1}')" = "$CC_SWITCH_HASH" ]

printf '[e2e] uninstall preserves secrets and user-modified catalog\n'
printf '\n# user customization\n' >> "${CODEX_HOME_DIR}/m365-copilot-model-catalog.json"
"$SETUP_SCRIPT" uninstall --no-launchd >/dev/null 2>&1
[ -f "${DATA_DIR}/runtime.env" ]
[ -f "${DATA_DIR}/codex-api-key" ]
[ -f "${CODEX_HOME_DIR}/m365-copilot-model-catalog.json" ]
[ ! -e "${CODEX_HOME_DIR}/m365-copilot.config.toml" ]
[ ! -e "${TEST_HOME}/.local/bin/codex-m365" ]
[ ! -e "${TEST_ROOT}/app/run-gateway.sh" ]
[ "$(shasum -a 256 "${CODEX_HOME_DIR}/config.toml" | awk '{print $1}')" = "$CODEX_CONFIG_HASH" ]
[ "$(shasum -a 256 "${TEST_HOME}/.cc-switch/state" | awk '{print $1}')" = "$CC_SWITCH_HASH" ]

printf 'PASS: macOS Codex setup offline end-to-end test\n'
