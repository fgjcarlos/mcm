#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
PRODUCTION_SCRIPT="$SCRIPT_DIR/e2e-listeners.sh"

fail() { printf 'FAIL: %s\n' "$1" >&2; exit 1; }

assert_assembly() {
    local assignment_name="$1"
    local appended_var="$2"
    local assignment output

    assignment="$(grep "^${assignment_name}=" "$PRODUCTION_SCRIPT")" \
        || { printf 'FAIL: could not find production assignment %s\n' "$assignment_name" >&2; return 1; }

    LISTENERS='[]'
    NEW_LISTENER='{"id":"e2e-tcp","port":2883,"bind":"0.0.0.0","protocols":["mqtt"]}'
    UNMAPPED_LISTENER='{"port":1885,"bind":"0.0.0.0","protocols":["mqtt"]}'
    eval "$assignment"
    output="${!assignment_name}"
    jq -e --argjson expected "${!appended_var}" \
        'length == 1 and .[0] == $expected and (.[0] | type) == "object"' \
        <<<"$output" >/dev/null || {
        printf 'FAIL: %s did not append the expected object to an empty list: %s\n' "$assignment_name" "$output" >&2
        return 1
    }

    LISTENERS='[{"port":1883,"bind":"127.0.0.1","protocols":["mqtt"]}]'
    eval "$assignment"
    output="${!assignment_name}"
    jq -e --argjson expected "${!appended_var}" \
        'length == 2 and .[0] == {"port":1883,"bind":"127.0.0.1","protocols":["mqtt"]} and .[1] == $expected and (.[1] | type) == "object"' \
        <<<"$output" >/dev/null || {
        printf 'FAIL: %s did not preserve the existing list and append the expected object: %s\n' "$assignment_name" "$output" >&2
        return 1
    }

    printf 'PASS: %s handles empty and nonempty listener arrays\n' "$assignment_name"
}

assert_assembly DESIRED NEW_LISTENER
assert_assembly UNMAPPED_DESIRED UNMAPPED_LISTENER
grep -Fq '{id: "e2e-tcp", port: $port, bind: "0.0.0.0", protocols: ["mqtt"]}' "$PRODUCTION_SCRIPT" \
    || fail 'TCP listener tuple is missing its stable ID or uses the wrong port, bind, or protocol'

# The production E2E must configure WS, exercise both transports, and clean up
# both listeners without exposing credentials in its output.
grep -Fq 'WS_LISTENER="$(jq -cn' "$PRODUCTION_SCRIPT" \
    && grep -Fq 'id: "e2e-ws", port: 9001, bind: "0.0.0.0", protocols: ["websockets"]' "$PRODUCTION_SCRIPT" \
    || fail 'WS listener tuple is missing its stable ID or uses the wrong backend protocol'
grep -Fq 'ws_set_options(path="/mqtt")' "$PRODUCTION_SCRIPT" || fail 'WS client does not use the /mqtt endpoint'
grep -Fq 'mqtt.Client(transport="websockets")' "$PRODUCTION_SCRIPT" || fail 'WS round-trip does not use paho WebSockets transport'
grep -Fq 'topic="mcm/healthcheck"' "$PRODUCTION_SCRIPT" || fail 'TCP round-trip does not use the exact authorized healthcheck topic'
grep -Fq 'topic = "mcm/healthcheck"' "$PRODUCTION_SCRIPT" || fail 'WS round-trip does not use the exact authorized healthcheck topic'
grep -Fq 'TCP_EXPECTED_PAYLOAD=' "$PRODUCTION_SCRIPT" || fail 'TCP round-trip payload is not unique'
grep -Fq 'expected_payload = "ws-roundtrip-" + uuid.uuid4().hex' "$PRODUCTION_SCRIPT" || fail 'WS round-trip payload is not unique'
grep -Fq 'grep -Fxq "$expected" "$output"' "$PRODUCTION_SCRIPT" || fail 'TCP subscriber does not wait for the exact expected payload'
grep -Fq 'if payload == expected_payload:' "$PRODUCTION_SCRIPT" || fail 'WS message handler does not ignore unrelated payloads'
grep -Fq -- '-t "$topic" -q 1 -W 12' "$PRODUCTION_SCRIPT" || fail 'TCP round-trip does not use QoS 1 and a bounded observation window'
grep -Fq 'actual[0] != expected_payload' "$PRODUCTION_SCRIPT" || fail 'WS round-trip does not verify payload equality'
grep -Fq 'listener_accepts_ws' "$PRODUCTION_SCRIPT" || fail 'WS listener removal probe is missing'
grep -Fq 'MCM_MOSQUITTO_USERNAME' "$PRODUCTION_SCRIPT" || fail 'TCP/WS publishes do not use broker credentials'
grep -Fq 'apply ws listener removal' "$PRODUCTION_SCRIPT" || fail 'WS cleanup apply step is missing'
grep -Fq 'apply listener removal' "$PRODUCTION_SCRIPT" || fail 'TCP cleanup apply step is missing'

# Both Python heredoc containers need Docker's stdin attachment; otherwise
# python3 - receives EOF and neither probe body executes.
awk '
    /docker run --rm/ { command = $0; active = 1; next }
    active {
        command = command " " $0
        if ($0 ~ /(python:3[.]12-slim|eclipse-mosquitto:2[.]0)/) {
            if ($0 ~ /python:3[.]12-slim/) {
                count++
                if (command !~ /(^|[[:space:]])-i([[:space:]]|$)/) {
                    printf "FAIL: Python docker heredoc call %d does not attach stdin with -i\n", count > "/dev/stderr"
                    failed = 1
                }
            }
            active = 0
        }
    }
    END {
        if (count != 2) { printf "FAIL: expected two Python heredoc docker calls, found %d\n", count > "/dev/stderr"; failed = 1 }
        if (failed) exit 1
    }
' "$PRODUCTION_SCRIPT" || fail 'Python heredoc calls must both attach stdin'
printf 'PASS: listener E2E configures, verifies, and removes TCP and WS listeners\n'

# The listener acceptance check must probe the broker network. The published
# host port accepts connections through docker-proxy even when no listener is
# bound inside the broker, so a host-only check cannot prove that the applied
# listener is live.
STEP9_BLOCK="$(awk '/^# END broker network probe/{capture=1} /pass 10 /{capture=0} capture' "$PRODUCTION_SCRIPT")"
[[ -n "$STEP9_BLOCK" ]] || fail 'could not extract the listener acceptance check'
grep -Fq 'listener_accepts_mqtt' <<<"$STEP9_BLOCK" \
    || fail 'listener acceptance check does not probe the broker network'
grep -Fq 'host reachability only' <<<"$STEP9_BLOCK" \
    || fail 'host-only fallback probe is not labelled as reachability-only'
PROBE_DEF_LINE="$(grep -n '^listener_accepts_mqtt() {' "$PRODUCTION_SCRIPT" | head -1 | cut -d: -f1)"
STEP9_LINE="$(grep -n 'pass 9 ' "$PRODUCTION_SCRIPT" | head -1 | cut -d: -f1)"
[[ -n "$PROBE_DEF_LINE" && -n "$STEP9_LINE" && "$PROBE_DEF_LINE" -lt "$STEP9_LINE" ]] \
    || fail 'the broker-network probe is not defined before the acceptance check uses it'
printf 'PASS: listener acceptance check probes the broker network, not only the published host port\n'

# Exercise the production listener-data hooks through Vitest without the live API or Compose.
VITEST_OUTPUT="$(cd "$SCRIPT_DIR/../frontend" && npx vitest run --reporter=verbose \
    "src/features/broker-config/__fixtures__/listenerValidation.fixture.test.ts" \
    "src/features/broker-config/listenerValidation.test.ts" \
    "src/features/broker-config/ListenersPanel.test.tsx" 2>&1)" \
    || fail 'listener validation Vitest regression tests failed'
for expected in \
    'accepts a well-formed listener' \
    'reports duplicate listener tuples' \
    'maps compose host-port conflicts to listener IDs' \
    'listenerValidation.fixture.test.ts' \
    'listenerValidation.test.ts' \
    'ListenersPanel.test.tsx'; do
    grep -Fq "$expected" <<<"$VITEST_OUTPUT" || fail "Vitest output omitted expected result: $expected"
done
printf 'PASS: production listener validation and panel tests pass through Vitest\n'

# Load the production probe functions without running the live API flow.
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
awk '
    /^# BEGIN broker network probe/ { capture=1; next }
    /^# END broker network probe/ { capture=0; next }
    /^# BEGIN listener removal check/ { capture=1; next }
    /^# END listener removal check/ { capture=0; next }
    capture
' "$PRODUCTION_SCRIPT" > "$TMP_DIR/probe-functions.sh"
[[ -s "$TMP_DIR/probe-functions.sh" ]] || fail 'listener removal probe functions are missing'
# shellcheck source=/dev/null
pass() { printf 'PASS: step %s: %s\n' "$1" "$2"; }
skip() { printf 'SKIP: %s\n' "$1"; }
export MCM_MOSQUITTO_USERNAME=admin MCM_MOSQUITTO_PASSWORD=test-password
export COMPOSE_PROJECT_NAME=mcm-e2e-listeners
source "$TMP_DIR/probe-functions.sh"

command -v nc >/dev/null 2>&1 || { printf 'FAIL: nc is required for the offline TCP fixture\n' >&2; exit 1; }
TEST_PORT=$((20000 + ($$ % 20000)))
cat > "$TMP_DIR/tcp-server.py" <<'PY'
import socket, sys, time
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", int(sys.argv[1])))
s.listen(1)
s.settimeout(0.2)
while True:
    try:
        conn, _ = s.accept()
        conn.close()
    except socket.timeout:
        pass
PY
cat > "$TMP_DIR/docker" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == *'--network mcm-e2e-listeners_default eclipse-mosquitto:2.0 mosquitto_pub -h mcm-e2e-listeners-mosquitto'* ]] || exit 125
[[ "$*" == *"-p $MCM_E2E_LISTENER_PORT"* ]] || exit 125
nc -z 127.0.0.1 "$FAKE_LISTENER_PORT"
SH
chmod +x "$TMP_DIR/docker"

python3 "$TMP_DIR/tcp-server.py" "$TEST_PORT" &
SERVER_PID=$!
trap 'kill "$SERVER_PID" 2>/dev/null || true; /bin/rm -rf "$TMP_DIR"' EXIT
sleep 0.2
export PATH="$TMP_DIR:/usr/bin:/bin"
export FAKE_LISTENER_PORT="$TEST_PORT" MCM_E2E_LISTENER_PORT=1884
LISTENER_PROBE_MODE=''
listener_accepts_mqtt || fail 'probe did not recognize a real MQTT-listener fixture'
[[ "$LISTENER_PROBE_MODE" == docker ]] || fail 'probe did not prefer the containerized MQTT check'
printf 'PASS: probe recognizes a live listener through the broker network\n'
if ( listener_removed_check ) > "$TMP_DIR/listener-present.out" 2>&1; then
    fail 'listener removal check did not fail E2E when a real listener remained'
fi
grep -Fq 'listener port 1884 remained open after removal' "$TMP_DIR/listener-present.out" \
    || fail 'listener removal check did not preserve the step-19 failure'
printf 'PASS: step 19 fails when a real listener remains\n'

kill "$SERVER_PID" 2>/dev/null || true
wait "$SERVER_PID" 2>/dev/null || true
SERVER_PID=''
if listener_accepts_mqtt; then
    fail 'probe treated a published-but-empty port as a real MQTT listener'
fi
[[ "$LISTENER_PROBE_MODE" == docker ]] || fail 'empty-port probe did not use the MQTT mechanism'
printf 'PASS: probe rejects a published-but-empty port\n'
if ! ( listener_removed_check ) > "$TMP_DIR/no-listener.out" 2>&1; then
    fail 'listener removal check failed E2E although no listener was listening'
fi

mkdir "$TMP_DIR/no-tools"
PATH="$TMP_DIR/no-tools"; export PATH
LISTENER_PROBE_MODE=''
if listener_accepts_mqtt; then fail 'probe unexpectedly succeeded without any probe mechanism'; fi
[[ "$LISTENER_PROBE_MODE" == none ]] || fail 'probe did not report unavailable mechanisms'
output="$(listener_removed_check)"
[[ "$output" == *'SKIP:'* ]] || fail 'step 19 did not skip cleanly without nc or Docker'
printf 'PASS: step 19 skips when neither probe mechanism is available\n'
