#!/usr/bin/env bash
# Issue #423: the production stack must keep Mosquitto persistence in a
# named volume so it survives container recreation and backup.sh
# --include-broker-data / restore.sh can cover it.
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"

fail() { printf 'FAIL: %s\n' "$1" >&2; exit 1; }
pass() { printf 'PASS: %s\n' "$1"; }

for file in docker-compose.yml docker-compose.prod.yml; do
    config="$(docker compose -f "$ROOT/$file" -p mcm config --format json)" \
        || fail "$file: docker compose config failed"
    jq -e '.services.mosquitto.volumes[]
           | select(.type == "volume" and .source == "mosquitto_data" and .target == "/mosquitto/data")' \
        <<<"$config" >/dev/null \
        || fail "$file: mosquitto does not mount the mosquitto_data named volume at /mosquitto/data"
    jq -e '.volumes.mosquitto_data' <<<"$config" >/dev/null \
        || fail "$file: top-level volumes does not declare mosquitto_data"
    pass "$file persists /mosquitto/data in the mosquitto_data volume"
done
