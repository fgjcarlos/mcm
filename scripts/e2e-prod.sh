#!/usr/bin/env bash
# End-to-end test of docker-compose.prod.yml, the stack docs/production.md
# tells operators to run.
#
#   1. It refuses to start without secrets, and runs without the Docker
#      socket, without root in MCM and without publishing plaintext MQTT.
#   2. A user and an ACL rule reach the broker through a reload.
#   3. A certificate and a TLS listener reach it through a restart, and a
#      client connects on the published port. MCM keeps its own listener.
#   4. A listener the broker rejects is rolled back and the broker recovers.
#   5. Accounts, certificates and retained messages survive recreating the
#      containers, and scripts/backup.sh captures the stack.
#
# Needs the production image: docker build --target prod -t mcm:prod .
# It uses its own Compose project, so it never touches another stack. Set
# MCM_PUBLISH_PORT, MCM_BROKER_TLS_PORT or MCM_SUBNET if the defaults are
# taken on this host.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"
# shellcheck source=lib-e2e-admin.sh
source scripts/lib-e2e-admin.sh

for tool in docker curl jq openssl; do
    command -v "$tool" >/dev/null || { echo "Required tool is unavailable: $tool" >&2; exit 2; }
done
if [ -f .env ]; then
    echo "Refusing to run: .env exists in repo root. Remove it before running the e2e prod test." >&2
    exit 1
fi

export COMPOSE_FILE="$REPO_ROOT/docker-compose.prod.yml"
export COMPOSE_PROJECT_NAME=mcm-e2e-prod
export MCM_IMAGE="${MCM_IMAGE:-mcm:prod}"
export MCM_PUBLISH_PORT="${MCM_PUBLISH_PORT:-8080}"
export MCM_BROKER_TLS_PORT="${MCM_BROKER_TLS_PORT:-8883}"
HOST_URL="http://127.0.0.1:${MCM_PUBLISH_PORT}"
WORK="$(mktemp -d)"
TOPIC="prod/test/allowed"

step() { echo "--- e2e-prod: $* ---"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

cleanup() {
    local exit_code=$?
    if [ "$exit_code" -ne 0 ]; then
        docker compose logs --no-color --tail 60 >&2 || true
    fi
    step "tearing down (exit=$exit_code)"
    docker compose down -v --remove-orphans >/dev/null 2>&1 || true
    rm -rf "$WORK"
    exit "$exit_code"
}

step 'refuses to start without secrets'
for name in MCM_AUTH_JWT_SECRET MCM_MOSQUITTO_PASSWORD MCM_IMAGE; do
    if (
        export MCM_AUTH_JWT_SECRET=x MCM_MOSQUITTO_PASSWORD=x
        unset "$name"
        docker compose config >/dev/null 2>&1
    ); then
        fail "Compose accepted the stack without $name"
    fi
done

MCM_AUTH_JWT_SECRET="$(openssl rand -hex 32)"
MCM_MOSQUITTO_PASSWORD="$(openssl rand -hex 32)"
export MCM_AUTH_JWT_SECRET MCM_MOSQUITTO_PASSWORD
e2e_admin_provisioning
trap cleanup EXIT

wait_ready() {
    for _ in $(seq 1 90); do
        curl -fsS "$HOST_URL/readyz" >/dev/null 2>&1 && return
        sleep 1
    done
    fail 'MCM did not become ready'
}

# api METHOD PATH EXPECTED_CODE [BODY_FILE] leaves the response in $WORK/out.
AUTH_TOKEN="" MFA_PROOF=""
api() {
    local code
    code="$(curl -sS -o "$WORK/out" -w '%{http_code}' -X "$1" "$HOST_URL$2" \
        -H "Authorization: Bearer $AUTH_TOKEN" -H "X-MCM-MFA: $MFA_PROOF" \
        -H 'Content-Type: application/json' ${4:+--data-binary "@$4"})"
    [ "$code" = "$3" ] || fail "$1 $2 answered $code instead of $3: $(cat "$WORK/out")"
}

sign_in() {
    AUTH_TOKEN="$(curl -fsS "$HOST_URL/api/v1/auth/login" -H 'Content-Type: application/json' \
        -d "{\"username\":\"admin\",\"password\":\"$MCM_BOOTSTRAP_ADMIN_PASSWORD\"}" | jq -r '.token // empty')"
    [ -n "$AUTH_TOKEN" ] || fail 'the administrator could not sign in'
}

# mqtt ARGS... runs a Mosquitto client on the host network, over TLS.
mqtt() {
    local client="$1"
    shift
    docker run --rm --network host -v "$WORK/tls:/tls:ro" eclipse-mosquitto:2.0 \
        "$client" -h 127.0.0.1 -p "$MCM_BROKER_TLS_PORT" --cafile /tls/ca.crt \
        -u prod-user -P "$USER_PASSWORD" "$@"
}

step 'up'
docker compose up -d --no-build --quiet-pull
wait_ready

step 'runs unprivileged and publishes no plaintext listener'
[ "$(docker compose exec -T mcm id -u)" = 100 ] || fail 'MCM does not run as its own user'
broker_uid="$(docker compose exec -T mosquitto sh -c 'stat -c %u /proc/1')"
[ "$broker_uid" = 100 ] || fail "the broker container runs as uid $broker_uid"
case "$(docker compose config)" in *docker.sock*) fail 'the stack mounts the Docker socket' ;; esac
[ -z "$(docker compose port mosquitto 1883 2>/dev/null | grep -v ':0$')" ] || fail 'plaintext MQTT is published'
case "$(docker compose port mcm 8080)" in 127.0.0.1:*) ;; *) fail 'MCM is published outside the loopback interface' ;; esac

step 'a user and an ACL rule reach the broker through a reload'
sign_in
read -r AUTH_TOKEN MFA_PROOF <<<"$(scripts/mfa-step-up.sh "$HOST_URL" "$AUTH_TOKEN")"
echo '{"username":"prod-user"}' > "$WORK/body"
api POST /api/v1/mqtt-users 201 "$WORK/body"
USER_PASSWORD="$(jq -r '.password // empty' "$WORK/out")"
echo "{\"principal\":\"prod-user\",\"topic_filter\":\"$TOPIC\",\"permission\":\"readwrite\"}" > "$WORK/body"
api POST /api/v1/acls 201 "$WORK/body"
api POST /api/v1/deployments/preview 200
jq '{revision_id}' "$WORK/out" > "$WORK/body"
api POST /api/v1/deployments/apply 200 "$WORK/body"
[ "$(jq -r .status "$WORK/out")" = active_verified ] || fail "deployment not verified: $(cat "$WORK/out")"

step 'a certificate and a TLS listener reach it through a restart'
mkdir -m 755 "$WORK/tls"
openssl req -x509 -newkey rsa:2048 -nodes -days 30 -keyout "$WORK/ca.key" -out "$WORK/tls/ca.crt" -subj '/CN=e2e-ca' \
    -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign' 2>/dev/null
openssl req -newkey rsa:2048 -nodes -keyout "$WORK/server.key" -out "$WORK/server.csr" -subj '/CN=mosquitto' 2>/dev/null
printf 'subjectAltName=DNS:mosquitto,IP:127.0.0.1\nextendedKeyUsage=serverAuth\n' > "$WORK/server.ext"
openssl x509 -req -in "$WORK/server.csr" -CA "$WORK/tls/ca.crt" -CAkey "$WORK/ca.key" -CAcreateserial \
    -days 30 -extfile "$WORK/server.ext" -out "$WORK/server.crt" 2>/dev/null
chmod 644 "$WORK/tls/ca.crt"
jq -n --rawfile ca "$WORK/tls/ca.crt" --rawfile cert "$WORK/server.crt" --rawfile key "$WORK/server.key" \
    '{ca_cert_pem: $ca, server_cert_pem: $cert, server_key_pem: $key, require_ca: true}' > "$WORK/body"
api POST /api/v1/broker/certificates/profiles/public/revisions 201 "$WORK/body"
jq '{profile: "public", revision_id}' "$WORK/out" > "$WORK/body"
api POST /api/v1/broker/certificates/apply 200 "$WORK/body"

# apply_listeners EXPECTED_CODE applies the listeners in $WORK/specs.
apply_listeners() {
    jq '{specs: .}' "$WORK/specs" > "$WORK/body"
    api POST /api/v1/listeners/preview 200 "$WORK/body"
    jq '{revision_id, confirm: true}' "$WORK/out" > "$WORK/body"
    api POST /api/v1/listeners/apply "$1" "$WORK/body"
}

api GET /api/v1/listeners 200
jq '.specs' "$WORK/out" > "$WORK/current"
[ "$(jq -c 'map(.Port)' "$WORK/current")" = '[1883]' ] || fail "MCM does not show its own listener: $(cat "$WORK/out")"
jq '. + [{ID: "tls", Port: 8883, Bind: "0.0.0.0", Protocols: ["mqtt"], tls_profile: "public"}]' "$WORK/current" > "$WORK/specs"
apply_listeners 200
wait_ready
mqtt mosquitto_pub -t "$TOPIC" -q 1 -r -m prod-verified || fail 'the client could not publish over TLS'
[ "$(mqtt mosquitto_sub -t "$TOPIC" -C 1 -W 15)" = prod-verified ] || fail 'the message did not arrive over TLS'

step 'a listener the broker rejects is rolled back'
cp "$WORK/specs" "$WORK/good"
jq '. + [{ID: "bad", Port: 8885, Bind: "0.0.0.0", Protocols: ["mqtt"], Options: {no_such_option: "1"}}]' "$WORK/good" > "$WORK/specs"
apply_listeners 502
for attempt in $(seq 1 15); do
    [ "$(mqtt mosquitto_sub -t "$TOPIC" -C 1 -W 5 2>/dev/null || true)" != prod-verified ] || break
    [ "$attempt" -lt 15 ] || fail 'the broker did not recover after the rejected listener'
    sleep 1
done

[ "$(docker inspect -f '{{.RestartCount}}' "$(docker compose ps -q mcm)")" = 0 ] || fail 'MCM was restarted along the way'

step 'a deployment writes a broker password changed only in the environment'
MCM_MOSQUITTO_PASSWORD="$(openssl rand -hex 32)"
docker compose up -d --no-build
curl -fsS --retry 60 --retry-delay 1 --retry-all-errors "$HOST_URL/livez" >/dev/null || fail 'MCM did not start'
if curl -fsS "$HOST_URL/readyz" >/dev/null 2>&1; then fail 'the broker already accepts the new password'; fi
api POST /api/v1/deployments/preview 200
[ "$(jq -r .has_changes "$WORK/out")" = true ] || fail 'the preview does not show the new password'
jq '{revision_id}' "$WORK/out" > "$WORK/body"
api POST /api/v1/deployments/apply 200 "$WORK/body"
[ "$(jq -r .status "$WORK/out")" = active_verified ] || fail "password change not verified: $(cat "$WORK/out")"
wait_ready

step 'the state survives recreating the containers'
docker compose up -d --no-build --force-recreate
wait_ready
sign_in
[ "$(mqtt mosquitto_sub -t "$TOPIC" -C 1 -W 15)" = prod-verified ] || fail 'the retained message, the user or the certificate was lost'

step 'the backup captures the stack'
bash scripts/backup.sh "$WORK/backup.tgz" > "$WORK/backup.log" 2>&1 || fail "backup failed: $(cat "$WORK/backup.log")"
tar -tzf "$WORK/backup.tgz" > "$WORK/files"
for file in mcm.db passwd acl mosquitto.conf server.key; do
    grep -q "/$file\$" "$WORK/files" || fail "the backup misses $file: $(cat "$WORK/files")"
done

step 'all checks passed'
