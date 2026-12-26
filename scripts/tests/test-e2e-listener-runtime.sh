#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
DOCKERFILE="$ROOT/Dockerfile"
WORKFLOW="$ROOT/.github/workflows/ci.yml"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

fail() {
    printf 'FAIL: %s\n' "$1" >&2
    exit 1
}

pass() {
    printf 'PASS: %s\n' "$1"
}

LISTENER_SCRIPT="$ROOT/scripts/e2e-listeners.sh"
awk '
    /^MCM_MOSQUITTO_USERNAME=/ { username = NR }
    /^MCM_MOSQUITTO_PASSWORD=/ { password = NR }
    /^export MCM_MOSQUITTO_USERNAME MCM_MOSQUITTO_PASSWORD$/ { exported = NR }
    END { if (!(username && password && exported > username && exported > password)) exit 1 }
' "$LISTENER_SCRIPT" || fail 'broker credentials are not exported after their defaults are assigned'
grep -Fq -- '-e MCM_MOSQUITTO_USERNAME -e MCM_MOSQUITTO_PASSWORD' "$LISTENER_SCRIPT" \
    || fail 'Python containers do not receive broker credentials through environment variables'
grep -Fq 'protocols: ["websockets"]' "$LISTENER_SCRIPT" \
    || fail 'WS listener does not use the backend websockets protocol vocabulary'
grep -Fq 'docker run --rm --network "${COMPOSE_PROJECT_NAME}_default"' "$LISTENER_SCRIPT" \
    || fail 'WS round-trip is not run on the stack network'
grep -Fq 'python:3.12-slim' "$LISTENER_SCRIPT" \
    || fail 'WS round-trip does not use a Python-capable image'
grep -Fq 'paho-mqtt==2.1.0' "$LISTENER_SCRIPT" \
    || fail 'WS round-trip does not install pinned paho-mqtt in-container'
grep -Fq 'pip install --no-cache-dir paho-mqtt==2.1.0' "$LISTENER_SCRIPT" \
    || fail 'WS round-trip does not install paho-mqtt inside its ephemeral container'
if grep -Eq 'pip3 install|MCM_E2E_PAHO_MQTT_INSTALLED' "$LISTENER_SCRIPT"; then
    fail 'WS round-trip retains the unused host-side paho installation/export'
fi
grep -Fq 'WS publish/subscribe round-trip failed' "$LISTENER_SCRIPT" \
    || fail 'WS round-trip expected failure message is missing'
grep -Fq 'topic="mcm/healthcheck"' "$LISTENER_SCRIPT" \
    || fail 'TCP round-trip does not publish and subscribe on the exact authorized topic'
grep -Fq 'topic = "mcm/healthcheck"' "$LISTENER_SCRIPT" \
    || fail 'WS round-trip does not publish and subscribe on the exact authorized topic'
grep -Fq 'grep -Fxq "$expected" "$output"' "$LISTENER_SCRIPT" \
    || fail 'TCP round-trip can accept an unrelated healthcheck payload'
grep -Fq 'if payload == expected_payload:' "$LISTENER_SCRIPT" \
    || fail 'WS message handler can accept an unrelated healthcheck payload'
grep -Fq -- '-t "$topic" -q 1 -W 12' "$LISTENER_SCRIPT" \
    || fail 'TCP probe does not use QoS 1 with a bounded wait'
grep -Fq 'TCP_DIAGNOSTIC="${TCP_DIAGNOSTIC//"$MCM_MOSQUITTO_PASSWORD"/[redacted]}"' "$LISTENER_SCRIPT" \
    || fail 'TCP diagnostics do not redact the broker password'
awk '
    /^[[:space:]]*pass [0-9]+ / {
        step = $2 + 0
        if (step != count + 1) {
            printf "FAIL: pass markers are not a unique sequence at step %d (expected %d)\n", step, count + 1 > "/dev/stderr"
            exit 1
        }
        count++
    }
    END { if (count == 0) exit 1 }
' "$LISTENER_SCRIPT" || fail 'pass markers are not one clear unique sequence'
pass 'listener WS runtime and deterministic step assertions'

# The Compose plugin belongs only in the dev stage; prod stays minimal.
awk '/^FROM prod AS dev$/{dev=1} dev && /docker-cli-compose/{found=1} END{if (!found) exit 1}' "$DOCKERFILE" \
    || fail 'dev stage does not install docker-cli-compose with docker-cli'
if awk '/^FROM alpine:3.21 AS prod$/{prod=1} /^FROM prod AS dev$/{exit} prod && /docker-cli-compose/{found=1} END{exit !found}' "$DOCKERFILE"; then
    fail 'production stage includes the Compose plugin'
fi
pass 'Compose plugin is dev-only'

# The listener job must load the image built by the image job, not rebuild it.
listener_job="$(awk '/^  e2e-listeners:/{job=1} job{print}' "$WORKFLOW")"
[[ "$listener_job" == *'needs: image'* ]] || fail 'listener job no longer depends on image'
[[ "$listener_job" == *'name: mcm-dev-image'* ]] || fail 'listener job does not download the shared image artifact'
[[ "$listener_job" == *'docker load -i /tmp/mcm-dev/mcm-dev.tar'* ]] || fail 'listener job does not load the shared image artifact'
[[ "$listener_job" != *'docker build'* ]] || fail 'listener job rebuilds the dev image'
[[ "$listener_job" == *'use_e2e_stack listeners /tmp/docker-compose.e2e.yml'*'docker compose up --no-build -d'* ]] || fail 'listener stack does not use --no-build and the e2e project'
[[ "$listener_job" == *'docker run --rm --entrypoint docker mcm:dev compose version'* ]] || fail 'isolated Compose plugin preflight is missing'
pass 'listener job reuses the image artifact and uses the e2e project without rebuilding'

# Extract the actual override heredoc and require the minimal standalone model.
awk '
    /cat > \/tmp\/docker-compose.e2e.yml <<EOF/ {capture=1; next}
    capture && /^[[:space:]]*EOF$/ {exit}
    capture {print substr($0, 11)}
' "$WORKFLOW" > "$TMP_DIR/docker-compose.e2e.yml"
[[ -s "$TMP_DIR/docker-compose.e2e.yml" ]] || fail 'could not extract listener override heredoc'
grep -Eq '^  mosquitto:$' "$TMP_DIR/docker-compose.e2e.yml" || fail 'override lacks mosquitto service'
grep -Eq '^    image: eclipse-mosquitto:2\.0$' "$TMP_DIR/docker-compose.e2e.yml" || fail 'override mosquitto image does not match base'
grep -Eq '^  mcm:$' "$TMP_DIR/docker-compose.e2e.yml" || fail 'override lacks mcm service'
grep -Eq '^    image: mcm:dev$' "$TMP_DIR/docker-compose.e2e.yml" || fail 'override mcm image does not match base'
for port in 1883 9001 1884; do
    grep -Eq "^[[:space:]]*- \"${port}:${port}\"$" "$TMP_DIR/docker-compose.e2e.yml" || fail "override is missing port ${port}"
done
grep -Fq 'MCM_MOSQUITTO_COMPOSE_PATH: /tmp/docker-compose.e2e.yml' "$TMP_DIR/docker-compose.e2e.yml" || fail 'override lost the compose path environment'
grep -Fq '/tmp/docker-compose.e2e.yml:/tmp/docker-compose.e2e.yml:ro' "$TMP_DIR/docker-compose.e2e.yml" || fail 'override lost its read-only self-mount'
pass 'standalone override has expected services, images, environment, mount, and ports'

if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
    docker compose -f "$TMP_DIR/docker-compose.e2e.yml" -p mcm config --quiet \
        || fail 'standalone listener override fails Compose config validation'
    pass 'standalone override passes daemon-free Compose config validation'
else
    printf 'SKIP: docker Compose plugin unavailable; standalone config validation not run\n'
fi
