#!/usr/bin/env bash
# End-to-end listener management test for issue #299.
#
# MCM owns the Docker Compose restart through DockerComposeRestartRunner.
# The Compose-related environment values are retained for operator context only;
# this script does not run Docker Compose itself.
set -euo pipefail

readonly GREEN='\033[0;32m'
readonly RED='\033[0;31m'
readonly YELLOW='\033[0;33m'
readonly RESET='\033[0m'

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "${REPO_ROOT}/scripts/lib-e2e-stack.sh"
use_e2e_stack listeners
MCM_BASE_URL="${MCM_BASE_URL:-http://127.0.0.1:${MCM_PORT}}"
MCM_E2E_LISTENER_PORT="${MCM_E2E_LISTENER_PORT:-1884}"
MCM_E2E_WS_PORT=9001
MCM_MOSQUITTO_COMPOSE_PATH="${MCM_MOSQUITTO_COMPOSE_PATH:-}"
MCM_MOSQUITTO_SERVICE="${MCM_MOSQUITTO_SERVICE:-mosquitto}"
MCM_MOSQUITTO_USERNAME="${MCM_MOSQUITTO_USERNAME:-admin}"
MCM_MOSQUITTO_PASSWORD="${MCM_MOSQUITTO_PASSWORD:-mcm-dev-broker-password}"
export MCM_MOSQUITTO_USERNAME MCM_MOSQUITTO_PASSWORD

if [[ -z "${MCM_AUTH_TOKEN:-}" ]]; then
    printf '%b\n' "${RED}✗ MCM_AUTH_TOKEN is required${RESET}" >&2
    exit 1
fi

TMP_FILES=()
cleanup() {
    local exit_code=$?
    local file
    for file in "${TMP_FILES[@]}"; do
        rm -f "$file"
    done
    exit "$exit_code"
}
trap cleanup EXIT

pass() {
    printf '%b\n' "${GREEN}✓ step $1: $2${RESET}"
}

fail() {
    printf '%b\n' "${RED}✗ $1${RESET}" >&2
    exit 1
}

skip() {
    printf '%b\n' "${YELLOW}SKIP: $1${RESET}"
}

response_file() {
    RESPONSE_FILE="$(mktemp)"
    TMP_FILES+=("$RESPONSE_FILE")
}

wait_for_ready() {
    local deadline=$((SECONDS + 30))
    while (( SECONDS < deadline )); do
        if curl -fsS "${MCM_BASE_URL}/readyz" >/dev/null; then
            pass 1 "wait_for_ready"
            return
        fi
        sleep 1
    done
    fail "MCM did not become ready at ${MCM_BASE_URL}/readyz within 30 seconds"
}

post_json() {
    local endpoint="$1"
    local payload="$2"
    local output="$3"
    curl -sS -o "$output" -w '%{http_code}' \
        -X POST "${MCM_BASE_URL}${endpoint}" \
        -H "Authorization: Bearer ${MCM_AUTH_TOKEN}" \
        -H 'Content-Type: application/json' \
        -d "$payload" || printf '000'
}

# post_json_mfa sends a request that needs a recent MFA proof. The proof is
# bound to the session that requested it, so the request runs as the
# operator scripts/mfa-step-up.sh created.
post_json_mfa() {
    local endpoint="$1"
    local payload="$2"
    local output="$3"
    curl -sS -o "$output" -w '%{http_code}' \
        -X POST "${MCM_BASE_URL}${endpoint}" \
        -H "Authorization: Bearer ${MFA_TOKEN}" \
        -H "X-MCM-MFA: ${MFA_PROOF}" \
        -H 'Content-Type: application/json' \
        -d "$payload" || printf '000'
}

preview() {
    local desired="$1"
    local output code
    response_file
    output="$RESPONSE_FILE"
    code="$(post_json '/api/v1/listeners/preview' "$(jq -cn --argjson specs "$desired" '{specs: $specs, confirm: false}')" "$output")"
    if [[ "$code" != '200' ]]; then
        fail "listener preview failed with HTTP ${code}: $(<"$output")"
    fi
    if [[ "$(jq -r '.needs_restart // false' "$output")" != 'true' ]]; then
        fail "listener preview did not require a restart: $(<"$output")"
    fi
    REVISION_ID="$(jq -r '.revision_id // empty' "$output")"
    if [[ -z "$REVISION_ID" ]]; then
        fail "listener preview did not return revision_id: $(<"$output")"
    fi
}

apply() {
    local output code
    response_file
    output="$RESPONSE_FILE"
    code="$(post_json_mfa '/api/v1/listeners/apply' "$(jq -cn --arg revision_id "$REVISION_ID" '{revision_id: $revision_id, confirm: true}')" "$output")"
    if [[ "$code" != '200' ]]; then
        fail "listener apply failed with HTTP ${code}: $(<"$output")"
    fi
}

listener_accepts_ws() {
    docker run --rm -i --network "${COMPOSE_PROJECT_NAME}_default" \
        -e MCM_E2E_WS_HOST="${COMPOSE_PROJECT_NAME}-mosquitto" \
        -e MCM_MOSQUITTO_USERNAME -e MCM_MOSQUITTO_PASSWORD \
        python:3.12-slim sh -ec 'python -m pip install --no-cache-dir paho-mqtt==2.1.0 >/dev/null && exec python3 -' \
        <<'PY' >/dev/null 2>&1
import os
import paho.mqtt.client as mqtt
client = mqtt.Client(transport="websockets")
client.username_pw_set(os.environ["MCM_MOSQUITTO_USERNAME"], os.environ["MCM_MOSQUITTO_PASSWORD"])
client.ws_set_options(path="/mqtt")
try:
    client.connect(os.environ["MCM_E2E_WS_HOST"], 9001, 5)
    client.disconnect()
except Exception:
    raise SystemExit(1)
PY
}

wait_for_ready

# Applying listeners requires a recent MFA proof. The helper creates a
# dedicated operator, enrolls TOTP for it and exchanges an unused time step
# for the proof; the bootstrap token keeps its plain use for everything else.
read -r MFA_TOKEN MFA_PROOF <<<"$("${REPO_ROOT}/scripts/mfa-step-up.sh" "$MCM_BASE_URL" "$MCM_AUTH_TOKEN")"
if [[ -z "$MFA_PROOF" ]]; then
    fail 'could not obtain a recent MFA proof'
fi
printf '%s\n' 'recent MFA proof acquired'
printf '%s\n' "Listener Compose context: path=${MCM_MOSQUITTO_COMPOSE_PATH:-not set}, service=${MCM_MOSQUITTO_SERVICE}"

# The stack already declares 9001, the port this test adds and removes, so the
# starting set leaves it out.
LISTENERS="$(curl -fsS -H "Authorization: Bearer ${MCM_AUTH_TOKEN}" "${MCM_BASE_URL}/api/v1/listeners" | jq -c '.specs // [] | map(select((.Port // .port) != 9001))')" \
    || fail 'could not fetch existing listener specs'
pass 2 'list listeners'

NEW_LISTENER="$(jq -cn --argjson port "$MCM_E2E_LISTENER_PORT" '{id: "e2e-tcp", port: $port, bind: "0.0.0.0", protocols: ["mqtt"]}')"
DESIRED="$(jq -c --argjson new "$NEW_LISTENER" '. + [$new]' <<<"$LISTENERS")"
preview "$DESIRED"
pass 3 'preview listener addition'
apply
pass 4 'apply listener addition'
sleep 5
pass 5 'wait for listener restart'

if [[ -z "$MCM_MOSQUITTO_COMPOSE_PATH" || ! -r "$MCM_MOSQUITTO_COMPOSE_PATH" ]] || \
    ! grep -Eq '9001:9001' "$MCM_MOSQUITTO_COMPOSE_PATH"; then
    fail 'WS listener port 9001 is not mapped by the configured Compose override'
fi
WS_LISTENER="$(jq -cn '{id: "e2e-ws", port: 9001, bind: "0.0.0.0", protocols: ["websockets"]}')"
WS_DESIRED="$(jq -c --argjson new "$WS_LISTENER" '. + [$new]' <<<"$DESIRED")"
preview "$WS_DESIRED"
pass 6 'preview ws listener addition'
apply
pass 7 'apply ws listener'
sleep 5
pass 8 'wait for ws listener restart'

# BEGIN broker network probe
listener_accepts_mqtt() {
    LISTENER_PROBE_MODE=none
    if command -v docker >/dev/null 2>&1; then
        LISTENER_PROBE_MODE=docker
        # Probe the broker over Compose's service network, not the published host
        # port. Suppress client output so no broker credentials can leak to logs.
        docker run --rm --network "${COMPOSE_PROJECT_NAME}_default" eclipse-mosquitto:2.0 \
            mosquitto_pub -h "${COMPOSE_PROJECT_NAME}-mosquitto" -p "$MCM_E2E_LISTENER_PORT" \
            -u "$MCM_MOSQUITTO_USERNAME" -P "$MCM_MOSQUITTO_PASSWORD" \
            -t 'mcm/listeners/e2e-probe' -m 'probe' >/dev/null 2>&1
        return $?
    fi
    if command -v nc >/dev/null 2>&1; then
        LISTENER_PROBE_MODE=nc
        nc -z 127.0.0.1 "$MCM_E2E_LISTENER_PORT" >/dev/null 2>&1
        return $?
    fi
    return 1
}
# END broker network probe

# The published host port is accepted by docker-proxy even when no listener is
# bound inside the broker, so a host-side check cannot prove that the applied
# listener is live. Probe the broker network instead.
acceptance_check=''
if command -v docker >/dev/null 2>&1; then
    if ! listener_accepts_mqtt; then
        fail "listener ${MCM_E2E_LISTENER_PORT} does not accept MQTT on the broker network"
    fi
    acceptance_check='listener accepts MQTT on the broker network'
elif command -v nc >/dev/null 2>&1; then
    # Host reachability only: without Docker this check cannot tell a bound
    # listener apart from a published but empty port.
    nc -zv 127.0.0.1 "$MCM_E2E_LISTENER_PORT" || fail "listener port ${MCM_E2E_LISTENER_PORT} is not open"
    acceptance_check='listener port is open (host reachability only)'
else
    skip 'neither Docker nor nc is available; listener acceptance check skipped'
fi
if [[ -n "$acceptance_check" ]]; then
    pass 9 "$acceptance_check"
fi

if command -v docker >/dev/null 2>&1; then
    TCP_EXPECTED_PAYLOAD="tcp-roundtrip-${$}-${RANDOM}-$(date +%s)"
    if ! TCP_ROUNDTRIP="$(docker run --rm --network "${COMPOSE_PROJECT_NAME}_default" \
        -e MCM_MOSQUITTO_USERNAME -e MCM_MOSQUITTO_PASSWORD \
        eclipse-mosquitto:2.0 sh -ec '
        topic="mcm/healthcheck"
        expected="$2"
        output=/tmp/mcm-listener-message
        mosquitto_sub -h mosquitto -p "$1" \
            -u "$MCM_MOSQUITTO_USERNAME" -P "$MCM_MOSQUITTO_PASSWORD" \
            -t "$topic" -q 1 -W 12 > "$output" 2>&1 &
        subscriber=$!
        sleep 1
        mosquitto_pub -h mosquitto -p "$1" \
            -u "$MCM_MOSQUITTO_USERNAME" -P "$MCM_MOSQUITTO_PASSWORD" \
            -t "$topic" -q 1 -m "$expected"
        wait "$subscriber" || true
        grep -Fxq "$expected" "$output" || {
            printf "Expected TCP payload was not observed; subscriber output follows:\\n"
            cat "$output"
            exit 1
        }
        printf "%s\\n" "$expected"
    ' sh "$MCM_E2E_LISTENER_PORT" "$TCP_EXPECTED_PAYLOAD" 2>&1)"; then
        TCP_DIAGNOSTIC="$TCP_ROUNDTRIP"
        TCP_DIAGNOSTIC="${TCP_DIAGNOSTIC//"$MCM_MOSQUITTO_USERNAME"/[redacted]}"
        TCP_DIAGNOSTIC="${TCP_DIAGNOSTIC//"$MCM_MOSQUITTO_PASSWORD"/[redacted]}"
        fail "TCP publish/subscribe round-trip through listener failed: ${TCP_DIAGNOSTIC:-no client diagnostics}"
    fi
    [[ "$TCP_ROUNDTRIP" == "$TCP_EXPECTED_PAYLOAD" ]] || fail 'TCP listener round-trip payload mismatch'
    pass 10 'TCP publish/subscribe round-trip'
else
    fail 'Docker is required for listener transport checks on the stack network'
fi

docker run --rm -i --network "${COMPOSE_PROJECT_NAME}_default" \
    -e MCM_E2E_WS_HOST="${COMPOSE_PROJECT_NAME}-mosquitto" \
    -e MCM_MOSQUITTO_USERNAME -e MCM_MOSQUITTO_PASSWORD \
    python:3.12-slim sh -ec 'python -m pip install --no-cache-dir paho-mqtt==2.1.0 >/dev/null && exec python3 -' \
    <<'PY' || fail 'WS publish/subscribe round-trip failed'
import os, threading, uuid
import paho.mqtt.client as mqtt

username = os.environ["MCM_MOSQUITTO_USERNAME"]
password = os.environ["MCM_MOSQUITTO_PASSWORD"]
topic = "mcm/healthcheck"
expected_payload = "ws-roundtrip-" + uuid.uuid4().hex
received = threading.Event()
connected = threading.Event()
subscribed = threading.Event()
actual = []
client = mqtt.Client(transport="websockets")
client.username_pw_set(username, password)
client.ws_set_options(path="/mqtt")

def on_connect(client, userdata, flags, reason_code, properties=None):
    if int(reason_code) == 0:
        connected.set()

def on_subscribe(client, userdata, mid, granted_qos, properties=None):
    subscribed.set()

def on_message(client, userdata, message):
    payload = message.payload.decode()
    if payload == expected_payload:
        actual.append(payload)
        received.set()

client.on_connect = on_connect
client.on_subscribe = on_subscribe
client.on_message = on_message
try:
    client.connect(os.environ["MCM_E2E_WS_HOST"], 9001, 10)
    client.loop_start()
    if not connected.wait(8):
        raise RuntimeError("WS connection was not established")
    client.subscribe(topic, qos=1)
    if not subscribed.wait(8):
        raise RuntimeError("WS subscription was not established")
    info = client.publish(topic, expected_payload, qos=1)
    if info.rc != mqtt.MQTT_ERR_SUCCESS:
        raise RuntimeError("WS publish was rejected")
    info.wait_for_publish(timeout=8)
    if not received.wait(8) or actual[0] != expected_payload:
        raise RuntimeError("WS payload was not received exactly")
finally:
    client.loop_stop()
    client.disconnect()
PY
pass 11 'WS publish/subscribe round-trip'

preview "$DESIRED"
pass 12 'preview ws listener removal'
apply
pass 13 'apply ws listener removal'
sleep 5
pass 14 'wait for ws listener removal restart'
if listener_accepts_ws; then
    fail 'WS listener port 9001 remained open after removal'
fi
pass 15 'WS listener port is closed after removal'
preview "$LISTENERS"
pass 16 'preview TCP listener removal'
apply
pass 17 'apply listener removal'
sleep 5
pass 18 'wait for listener removal restart'

# BEGIN listener removal check
listener_removed_check() {
    if [[ "$LISTENER_PROBE_MODE" == none ]]; then
        skip 'neither docker MQTT probe nor nc is available; listener port-closed check skipped'
        return 0
    fi
    if listener_accepts_mqtt; then
        fail "listener port ${MCM_E2E_LISTENER_PORT} remained open after removal"
    fi
    pass 19 'listener port is closed after removal'
}
# END listener removal check

if ! command -v docker >/dev/null 2>&1 && ! command -v nc >/dev/null 2>&1; then
    LISTENER_PROBE_MODE=none
else
    LISTENER_PROBE_MODE=''
fi
listener_removed_check

UNMAPPED_LISTENER="$(jq -cn '{port: 1885, bind: "0.0.0.0", protocols: ["mqtt"]}')"
UNMAPPED_DESIRED="$(jq -c --argjson new "$UNMAPPED_LISTENER" '. + [$new]' <<<"$LISTENERS")"
response_file
UNMAPPED_BODY="$RESPONSE_FILE"
UNMAPPED_CODE="$(post_json '/api/v1/listeners/preview' "$(jq -cn --argjson specs "$UNMAPPED_DESIRED" '{specs: $specs, confirm: false}')" "$UNMAPPED_BODY")"
if [[ "$UNMAPPED_CODE" != '409' ]] || ! grep -Eqi 'compose|unmapped' "$UNMAPPED_BODY"; then
    fail "unmapped listener preview expected HTTP 409 with compose/unmapped message; got HTTP ${UNMAPPED_CODE}: $(<"$UNMAPPED_BODY")"
fi
pass 20 'reject unmapped Compose port'
printf '%b\n' "${GREEN}✓ e2e-listeners: all steps passed${RESET}"
