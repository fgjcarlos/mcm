#!/usr/bin/env bash
# Issue #423: the production stack must keep Mosquitto persistence in a
# named volume so it survives container recreation and backup.sh
# --include-broker-data / restore.sh can cover it.
# Issue #444: the same applies to the MCM data volume (/var/lib/mcm holds
# mcm.db and the .bootstrap.json JWT secret), and the Compose model must
# declare mcm_data or backup.sh / restore.sh refuse to run against it.
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"

fail() { printf 'FAIL: %s\n' "$1" >&2; exit 1; }
pass() { printf 'PASS: %s\n' "$1"; }

# The production file refuses to load without these.
export MCM_IMAGE=mcm:prod MCM_AUTH_JWT_SECRET=x MCM_MOSQUITTO_PASSWORD=x

for file in docker-compose.yml docker-compose.prod.yml; do
    config="$(docker compose -f "$ROOT/$file" -p mcm config --format json)" \
        || fail "$file: docker compose config failed"
    jq -e '.services.mosquitto.volumes[]
           | select(.type == "volume" and .source == "mosquitto_data" and .target == "/mosquitto/data")' \
        <<<"$config" >/dev/null \
        || fail "$file: mosquitto does not mount the mosquitto_data named volume at /mosquitto/data"
    jq -e '.volumes.mosquitto_data' <<<"$config" >/dev/null \
        || fail "$file: top-level volumes does not declare mosquitto_data"
    jq -e '.services.mcm.volumes[]
           | select(.type == "volume" and .source == "mcm_data" and .target == "/var/lib/mcm")' \
        <<<"$config" >/dev/null \
        || fail "$file: mcm does not mount the mcm_data named volume at /var/lib/mcm"
    jq -e '.volumes.mcm_data' <<<"$config" >/dev/null \
        || fail "$file: top-level volumes does not declare mcm_data"
    pass "$file persists /mosquitto/data in mosquitto_data and /var/lib/mcm in mcm_data"
done
