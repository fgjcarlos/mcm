#!/usr/bin/env bash
# Tests for scripts/backup.sh archive publication (issue #401).
#
# Run from the repo root:
#   bash scripts/tests/test-backup.sh
#
# No real docker is needed: a stub `docker` on PATH accepts every helper
# container, drops a fake mcm.db into the SQLite snapshot mount and streams a
# fake broker configuration (test-backup-roundtrip.sh uses real volumes). A
# wrapper `tar` on PATH delegates to the real tar, or, when
# FAKE_TAR_FAIL=1, writes a partial archive to its destination and fails
# (packaging interrupted after the destination was opened).

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
REAL_TAR="$(command -v tar)"

PASS=0
FAIL=0
WORK="$(mktemp -d -t mcm-test-backup-XXXXXX)"
trap 'rm -rf "$WORK"' EXIT

check() {
    local msg="$1"
    shift
    if "$@"; then
        PASS=$((PASS + 1))
    else
        FAIL=$((FAIL + 1))
        echo "FAIL: $msg" >&2
        echo "  --- stderr ---" >&2; sed 's/^/  /' "$WORK/err" >&2
    fi
}

mkdir -p "$WORK/bin"
cat > "$WORK/bin/docker" <<'STUB'
#!/usr/bin/env bash
# compose config declares FAKE_COMPOSE_VOLUMES (the dev model by default).
if [ "$1" = "compose" ] && [ "$2" = "config" ]; then
    echo "volumes:"
    for key in ${FAKE_COMPOSE_VOLUMES-mcm_data mosquitto_config mosquitto_data mosquitto_logs}; do
        printf '  %s:\n    name: stub_%s\n' "$key" "$key"
    done
fi
[ "$1" = "run" ] || exit 0
for arg in "$@"; do
    case "$arg" in
        *:/backup)
            echo "fake sqlite snapshot" > "${arg%:/backup}/mcm.db"
            # Real helper containers print progress on their stdout.
            echo "sqlite3 .backup completed"
            exit 0
            ;;
    esac
done
exec "$REAL_TAR" cf - -C "$FAKE_BROKER_CONFIG" .
STUB
cat > "$WORK/bin/tar" <<'STUB'
#!/usr/bin/env bash
if [ "${FAKE_TAR_FAIL:-}" = 1 ] && [ "$1" = czf ] && [ "$2" != - ]; then
    echo "partial" > "$2"
    echo "tar: write error" >&2
    exit 1
fi
exec "$REAL_TAR" "$@"
STUB
chmod +x "$WORK/bin/docker" "$WORK/bin/tar"
mkdir "$WORK/broker-config"
echo "listener 1883" > "$WORK/broker-config/mosquitto.conf"

# run_backup <output> [FAKE_TAR_FAIL]; sets RC, output in $WORK/out|err.
run_backup() {
    set +e
    PATH="$WORK/bin:$PATH" REAL_TAR="$REAL_TAR" FAKE_TAR_FAIL="${2:-}" \
        FAKE_BROKER_CONFIG="$WORK/broker-config" \
        MCM_BACKUP_GIT_COMMIT=test MCM_BACKUP_MCM_VERSION=test \
        bash "$REPO_ROOT/scripts/backup.sh" "$1" "${@:3}" > "$WORK/out" 2> "$WORK/err"
    RC=$?
    set -e
}

only_archive_in() { [ "$(ls -A "$1")" = "$2" ]; }

# Previous behaviour: a successful run creates the missing directory and
# writes an owner-only archive with a manifest.
run_backup "$WORK/fresh/mcm-data.tgz"
check "fresh backup exits 0 (got $RC)" [ "$RC" -eq 0 ]
check "fresh backup reports the archive" \
    grep -qF "backup.sh: wrote $WORK/fresh/mcm-data.tgz (mode 0600; contains secrets, store securely)" "$WORK/out"
check "fresh backup archive is mode 0600" [ "$(stat -c %a "$WORK/fresh/mcm-data.tgz")" = 600 ]
check "fresh backup archive holds the manifest" \
    bash -c "'$REAL_TAR' tzf '$WORK/fresh/mcm-data.tgz' | grep -qx './manifest.json'"
check "fresh backup leaves no temporary file" only_archive_in "$WORK/fresh" mcm-data.tgz

# Issue #401: an interrupted packaging keeps the previous archive intact
# and leaves no temporary file behind.
mkdir -p "$WORK/keep"
echo "previous good archive" > "$WORK/keep/mcm-data.tgz"
run_backup "$WORK/keep/mcm-data.tgz" 1
check "failed packaging exits non-zero (got $RC)" [ "$RC" -ne 0 ]
check "failed packaging reached the packaging step" grep -qF "backup.sh: packaging" "$WORK/out"
check "failed packaging surfaces the tar error" grep -qF "tar: write error" "$WORK/err"
check "failed packaging keeps the previous archive" \
    [ "$(cat "$WORK/keep/mcm-data.tgz")" = "previous good archive" ]
check "failed packaging leaves no temporary file" only_archive_in "$WORK/keep" mcm-data.tgz
check "failed packaging does not report a written archive" \
    bash -c "! grep -qF 'backup.sh: wrote' '$WORK/out'"

# A directory as output is rejected before any work, instead of the
# archive landing inside it under a hidden temporary name.
mkdir -p "$WORK/adir"
run_backup "$WORK/adir"
check "directory output exits 2 (got $RC)" [ "$RC" -eq 2 ]
check "directory output is reported" \
    grep -qxF "backup.sh: $WORK/adir is a directory; pass the archive file path" "$WORK/err"
check "directory output stays empty" [ -z "$(ls -A "$WORK/adir")" ]
check "directory output does not report a written archive" \
    bash -c "! grep -qF 'backup.sh: wrote' '$WORK/out'"

# Issue #402: '-' writes only the gzip archive to stdout; progress,
# including helper-container output, goes to stderr.
run_backup -
check "stdout backup exits 0 (got $RC)" [ "$RC" -eq 0 ]
check "stdout backup is a pure gzip stream" gzip -t "$WORK/out"
check "stdout backup archive holds the manifest" \
    bash -c "'$REAL_TAR' tzf '$WORK/out' | grep -qx './manifest.json'"
check "stdout backup reports progress on stderr" grep -qF "backup.sh: packaging" "$WORK/err"

# A successful run replaces the previous archive.
run_backup "$WORK/keep/mcm-data.tgz"
check "replacing backup exits 0 (got $RC)" [ "$RC" -eq 0 ]
check "replacing backup publishes the new archive" \
    bash -c "'$REAL_TAR' tzf '$WORK/keep/mcm-data.tgz' | grep -qx './mcm/mcm.db'"
check "replacing backup archive is mode 0600" [ "$(stat -c %a "$WORK/keep/mcm-data.tgz")" = 600 ]
check "replacing backup leaves no temporary file" only_archive_in "$WORK/keep" mcm-data.tgz

# Issue #424: a stack that does not declare mcm_data (the prod model)
# fails before anything is written, instead of backing up an unused volume.
mkdir -p "$WORK/prod"
COMPOSE_FILE=docker-compose.prod.yml FAKE_COMPOSE_VOLUMES="mosquitto_config mosquitto_logs mosquitto_data" \
    run_backup "$WORK/prod/mcm-data.tgz"
check "undeclared mcm_data exits 1 (got $RC)" [ "$RC" -eq 1 ]
check "undeclared mcm_data is reported" \
    grep -qxF "lib-backup: volume mcm_data is not declared in the Compose model (COMPOSE_FILE=docker-compose.prod.yml); refusing to continue" "$WORK/err"
check "undeclared mcm_data reports the Compose file in use" \
    grep -qxF "backup.sh: resolving volumes (COMPOSE_FILE=docker-compose.prod.yml) …" "$WORK/out"
check "undeclared mcm_data writes no archive" [ -z "$(ls -A "$WORK/prod")" ]

# --include-broker-data against a stack without mosquitto_data fails
# while resolving volumes, before any snapshot is taken.
FAKE_COMPOSE_VOLUMES="mcm_data mosquitto_config" run_backup "$WORK/prod/mcm-data.tgz" "" --include-broker-data
check "undeclared mosquitto_data exits 1 (got $RC)" [ "$RC" -eq 1 ]
check "undeclared mosquitto_data is reported" \
    grep -qxF "lib-backup: volume mosquitto_data is not declared in the Compose model (COMPOSE_FILE=docker-compose.yml); refusing to continue" "$WORK/err"
check "undeclared mosquitto_data takes no snapshot" bash -c "! grep -qF 'sqlite3 .backup completed' '$WORK/out'"
check "undeclared mosquitto_data writes no archive" [ -z "$(ls -A "$WORK/prod")" ]

echo "test-backup: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
