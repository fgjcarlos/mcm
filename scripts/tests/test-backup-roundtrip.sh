#!/usr/bin/env bash
# Round trip of scripts/backup.sh and scripts/restore.sh with real Docker
# volumes: what goes into the archive must come back, or the scripts must fail.
#
# Run from the repo root:
#   bash scripts/tests/test-backup-roundtrip.sh
#
# It needs a Docker daemon. No service is started, and every volume has a name
# of its own that is removed at the end, so a deployed stack is not touched.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
IMAGE="${MCM_BACKUP_ALPINE_IMAGE:-alpine:3.21}"
ID="mcm-roundtrip-$$-$(date +%s)"
WORK="$(mktemp -d -t mcm-test-roundtrip-XXXXXX)"
PASS=0
FAIL=0

cleanup() {
    docker volume ls -q --filter "name=^${ID}" | xargs -r docker volume rm -f > /dev/null
    rm -rf "$WORK"
}
trap cleanup EXIT

check() {
    local msg="$1"
    shift
    if "$@"; then
        PASS=$((PASS + 1))
    else
        FAIL=$((FAIL + 1))
        echo "FAIL: $msg" >&2
        sed 's/^/  /' "$WORK/log" >&2
    fi
}

# The volumes carry explicit names: guessing <project>_<key> is wrong here.
write_model() {
    cat > "$WORK/$1.yml" <<YAML
name: ${ID}-$1
services:
  mcm:
    image: $IMAGE
    volumes: [mcm_data:/a, mosquitto_config:/b, mosquitto_data:/c]
volumes:
  mcm_data: {name: ${ID}-$1-db}
  mosquitto_config: {name: ${ID}-$1-conf}
  mosquitto_data: {name: ${ID}-$1-broker}
YAML
}

# run <model> <script> <args>...; sets RC, output in $WORK/log.
run() {
    local model="$1" script="$2"
    shift 2
    RC=0
    TMPDIR="$WORK/tmp" COMPOSE_FILE="$WORK/$model.yml" \
        bash "$REPO_ROOT/scripts/$script" "$@" > "$WORK/log" 2>&1 || RC=$?
}

# in_volume <volume suffix> <shell script>
in_volume() {
    docker run --rm -v "${ID}-$1:/data" "$IMAGE" sh -ec "cd /data; $2"
}

listing() {
    in_volume "$1" 'find . -type f ! -name "mcm.db*" -exec sha256sum {} + | sort -k2; find . -type l -exec readlink {} +'
}

mkdir "$WORK/tmp"
for model in src dst empty; do write_model "$model"; done

in_volume src-db '
    apk add --no-cache sqlite > /dev/null
    sqlite3 mcm.db "PRAGMA journal_mode=WAL; CREATE TABLE t(v); INSERT INTO t VALUES (42);" > /dev/null
    echo jwt-secret > .bootstrap.json
    chmod 600 mcm.db .bootstrap.json; chown -R 100:101 .'
in_volume src-conf '
    for f in passwd acl acl.tls-listener dynamic-security.json mosquitto.conf; do echo "content of $f" > $f; done
    mkdir -p certs/edge/revisions/r1
    echo private-key > certs/edge/revisions/r1/server.key
    ln -s revisions/r1 certs/edge/active
    chmod -R go-rwx .; chown -R 100:101 .'
in_volume src-broker 'echo retained > mosquitto.db; chmod 600 mosquitto.db; chown -R 1883:1883 .'
EXPECTED_CONF="$(listing src-conf)"

run src backup.sh --include-broker-data "$WORK/full.tgz"
check "backup exits 0 (got $RC)" [ "$RC" -eq 0 ]
check "backup leaves no staging copy of the secrets" [ -z "$(ls -A "$WORK/tmp")" ]

if [ -f "$WORK/full.tgz" ]; then
    # A journal of an apply interrupted before the restore would make MCM
    # replace the restored files at its next start.
    in_volume dst-conf 'mkdir .mcm-recovery; echo "{}" > .mcm-recovery/journal.json'
    run dst restore.sh --confirm --overwrite "$WORK/full.tgz"
    check "restore exits 0 (got $RC)" [ "$RC" -eq 0 ]
    check "restore leaves no staging copy of the secrets" [ -z "$(ls -A "$WORK/tmp")" ]
    check "the broker configuration comes back whole" [ "$(listing dst-conf)" = "$EXPECTED_CONF" ]
    check "the bootstrap secret comes back" [ "$(in_volume dst-db 'cat .bootstrap.json')" = jwt-secret ]
    check "the database comes back" \
        [ "$(in_volume dst-db 'apk add --no-cache sqlite > /dev/null; sqlite3 mcm.db "SELECT v FROM t"')" = 42 ]
    check "the broker persistence comes back" [ "$(in_volume dst-broker 'cat mosquitto.db')" = retained ]
    check "every restored file belongs to the service user" \
        [ -z "$(in_volume dst-conf 'find . -mindepth 1 ! -user 100')$(in_volume dst-broker 'find . -mindepth 1 ! -user 100')" ]
fi

# A file outside the recovery set is reported, not dropped in silence.
in_volume src-conf 'mkdir conf.d; echo "log_type all" > conf.d/extra.conf'
run src backup.sh "$WORK/extra.tgz"
check "a file that is not captured is reported" grep -q "not captured: conf.d/extra.conf" "$WORK/log"

# Missing data is an error, never an empty archive.
run empty backup.sh "$WORK/none.tgz"
check "missing volumes fail the backup (got $RC)" [ "$RC" -ne 0 ]
check "missing volumes write no archive" [ ! -e "$WORK/none.tgz" ]
check "missing volumes are not created" [ -z "$(docker volume ls -q --filter "name=^${ID}-empty")" ]

in_volume empty-db 'true'
in_volume empty-conf 'echo x > mosquitto.conf'
run empty backup.sh "$WORK/none.tgz"
check "a volume without mcm.db fails the backup (got $RC)" [ "$RC" -ne 0 ]
check "a volume without mcm.db writes no archive" [ ! -e "$WORK/none.tgz" ]
check "the backup does not create a database" [ -z "$(in_volume empty-db 'ls -A')" ]

echo "test-backup-roundtrip: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
