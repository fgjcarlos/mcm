#!/usr/bin/env bash
# backup.sh — online backup of the MCM + Mosquitto configuration (issue #295).
#
# Captures:
#   - MCM database + .bootstrap.json (the JWT secret). SQLite WAL
#     files are snapshotted via `sqlite3 .backup` for consistency —
#     no server downtime required.
#   - Mosquitto passwd, acl, the acl.<listener> files, mosquitto.conf and
#     dynamic-security.json (the users of the Dynamic Security plugin).
#   - Mosquitto certificates when present (config/certs/*).
#
# Skipped by default (override with --include-broker-data):
#   - Mosquitto persistence volume (can be rebuilt by replaying
#     retained messages).
#   - Mosquitto logs (regenerated on every restart).
#
# Output: a single .tgz archive containing:
#   mcm/
#     mcm.db
#     .bootstrap.json
#   mosquitto/
#     passwd
#     acl, acl.<listener>
#     mosquitto.conf
#     dynamic-security.json  (when present)
#     certs/                 (when present)
#   mosquitto-data/          (when --include-broker-data)
#   manifest.json
#
# Required: docker (compose v2), and an internet-pulling alpine:3.21
# image for the temporary SQLite + tar helper container. The container
# is `docker run --rm` so nothing persists on the host.

set -euo pipefail
# The archive contains credentials, the JWT bootstrap secret and may
# include TLS private keys; create it owner-only unless the caller
# explicitly changes its permissions afterwards (issue #295, S32).
umask 077

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib-backup.sh
source "${REPO_ROOT}/scripts/lib-backup.sh"

ALPINE_IMAGE="${MCM_BACKUP_ALPINE_IMAGE:-alpine:3.21}"
STAGING_DIR=""
BACKUP_FILE=""
TMP_ARCHIVE=""
OPERATOR="${MCM_BACKUP_OPERATOR:-$(id -un 2>/dev/null || echo unknown)}"
GIT_COMMIT="${MCM_BACKUP_GIT_COMMIT:-$(cd "$REPO_ROOT" && git rev-parse --short HEAD 2>/dev/null || echo unknown)}"
MCM_VERSION="${MCM_BACKUP_MCM_VERSION:-$(cd "$REPO_ROOT" && git describe --tags --always 2>/dev/null || echo unknown)}"
INCLUDE_BROKER_DATA=false
SKIP_MOSQUITTO=false

usage() {
    cat <<EOF
Usage: $0 [flags] <output.tar.gz>

Produces a recovery archive that restores.sh can load into an empty
deployment. Capture is online (no MCM downtime); the MCM server keeps
serving traffic while the backup runs.

Flags:
  --include-broker-data   Also backup mosquitto_data volume
                         (persistence; can be large).
  --skip-mosquitto        Skip the mosquitto_config backup (MCM only).
  --operator NAME         Operator tag for the manifest. Defaults to
                         the current unix username.
  --alpine-image IMAGE    Override the alpine image used by the
                         helper container. Default: $ALPINE_IMAGE
  --help                 Print this message and exit.

Environment:
  COMPOSE_FILE           Compose file(s) of the deployed stack, relative
                         to the repository root (e.g.
                         docker-compose.prod.yml). Default:
                         docker-compose.yml. A volume this model does
                         not declare fails the backup (issue #424).

Output:
  <output.tar.gz>        Path to the archive to write. Use '-' for
                         stdout (used by tests); progress then goes
                         to stderr.

The script writes to <output>.tgz-or-<output>.tar.gz depending on the
suffix you pass; the path is created if it does not exist.
EOF
}

# --- arg parsing -------------------------------------------------------------

while [ "$#" -gt 0 ]; do
    case "$1" in
        --include-broker-data)   INCLUDE_BROKER_DATA=true; shift ;;
        --skip-mosquitto)        SKIP_MOSQUITTO=true;  shift ;;
        --operator)              OPERATOR="$2"; shift 2 ;;
        --operator=*)            OPERATOR="${1#*=}"; shift ;;
        --alpine-image)          ALPINE_IMAGE="$2"; shift 2 ;;
        --alpine-image=*)        ALPINE_IMAGE="${1#*=}"; shift ;;
        --help|-h)               usage; exit 0 ;;
        --*)                     echo "backup.sh: unknown flag $1" >&2; usage >&2; exit 2 ;;
        *)
            if [ -z "$BACKUP_FILE" ]; then BACKUP_FILE="$1"; shift
            else echo "backup.sh: unexpected positional arg $1" >&2; usage >&2; exit 2
            fi
            ;;
    esac
done

if [ -z "$BACKUP_FILE" ]; then
    usage >&2
    exit 2
fi

# mv would move the temporary archive into a directory and report success.
if [ "$BACKUP_FILE" != "-" ] && [ -d "$BACKUP_FILE" ]; then
    echo "backup.sh: $BACKUP_FILE is a directory; pass the archive file path" >&2
    exit 2
fi

# With '-' stdout carries only the gzip archive: keep it on fd 3 and send
# all other output (progress, helper containers) to stderr (issue #402).
if [ "$BACKUP_FILE" = "-" ]; then
    exec 3>&1 1>&2
fi

# --- helpers ------------------------------------------------------------------

mcm_data_volume() {
    compose_volume_name "$REPO_ROOT" "mcm_data"
}

mosquitto_config_volume() {
    compose_volume_name "$REPO_ROOT" "mosquitto_config"
}

mosquitto_data_volume() {
    compose_volume_name "$REPO_ROOT" "mosquitto_data"
}

# create_tmp_staging creates a private staging dir. Cleanup is wired to
# trap so a failure mid-backup does not leak /tmp content.
create_tmp_staging() {
    STAGING_DIR="$(mktemp -d -t mcm-backup-XXXXXX)"
    trap 'rm -rf "$STAGING_DIR"; [ -z "$TMP_ARCHIVE" ] || rm -f "$TMP_ARCHIVE"' EXIT
}

# require_volume fails when the volume does not exist. `docker run -v` would
# create it, and the backup would then report success for an empty volume.
require_volume() {
    if ! docker volume inspect "$1" >/dev/null 2>&1; then
        echo "backup.sh: volume $1 does not exist; is COMPOSE_FILE / COMPOSE_PROJECT_NAME the deployed stack?" >&2
        exit 1
    fi
}

# backup_mcm_data uses sqlite3 .backup to produce a consistent
# copy of the live database. The driver in MCM holds a single
# connection (SetMaxOpenConns(1)) so the .backup grabs a brief
# exclusive lock and yields as soon as the copy is on disk. No server
# downtime required.
#
# The -wal/-shm sidecar files are deliberately NOT copied: the .backup
# output is a self-contained consistent snapshot, and a WAL/SHM from a
# different point in time written next to it can corrupt the restored
# database (issue #295, criterion "copia consistente").
#
# sqlite3 creates a database that is not there, so a missing or empty one
# has to be refused explicitly.
backup_mcm_data() {
    local volume="$1"
    docker run --rm \
        -v "${volume}:/data" \
        -v "${STAGING_DIR}/mcm:/backup" \
        "$ALPINE_IMAGE" \
        sh -c "
            set -e
            if [ ! -s /data/mcm.db ]; then
                echo 'backup.sh: no mcm.db in the MCM data volume; refusing to write an empty backup' >&2
                exit 1
            fi
            if ! command -v sqlite3 >/dev/null 2>&1; then
                apk add --no-cache sqlite >/dev/null 2>&1 || {
                    echo 'sqlite3 CLI not found and apk install failed' >&2
                    exit 1
                }
            fi
            sqlite3 /data/mcm.db \".timeout 5000\" '.backup /backup/mcm.db'
            if [ \"\$(sqlite3 /backup/mcm.db 'SELECT count(*) FROM sqlite_master;')\" -eq 0 ]; then
                echo 'backup.sh: mcm.db has an empty schema; refusing to write an empty backup' >&2
                exit 1
            fi
            if [ -f /data/.bootstrap.json ]; then
                cp /data/.bootstrap.json /backup/.bootstrap.json
            else
                echo 'no .bootstrap.json in volume (will be regenerated on first boot)'
            fi
            # The host user has to read the copies; the staging directory
            # itself is owner-only.
            chmod 0644 /backup/mcm.db /backup/.bootstrap.json 2>/dev/null || true
            echo 'sqlite3 .backup completed'
        "
}

# The volume content is streamed as a tar and extracted by the host user.
# Copying it through a bind mount would leave files of the service user in the
# staging directory: private keys the host user can neither read into the
# archive nor delete afterwards.

# backup_mosquitto_files copies the documented broker side of the captured
# config into the staging dir under mosquitto/. Other operator-added files in
# the volume are intentionally NOT copied — they are not part of the
# documented recovery set — but they are named, so nobody finds out during a
# recovery.
backup_mosquitto_files() {
    local volume="$1"
    docker run --rm \
        -v "${volume}:/data:ro" \
        "$ALPINE_IMAGE" \
        sh -c '
            cd /data
            find . -type f | sed "s|^\./||" \
                | grep -vE "^(passwd|acl|acl\.[^/]*|mosquitto\.conf|dynamic-security\.json|certs/.*|\.mcm-.*)$" \
                | sed "s|^|backup.sh: WARN not captured: |" >&2
            set --
            for f in passwd acl acl.* mosquitto.conf dynamic-security.json certs; do
                if [ -e "$f" ]; then set -- "$@" "$f"; fi
            done
            if [ "$#" -eq 0 ]; then
                echo "backup.sh: no broker configuration in the volume; pass --skip-mosquitto for an MCM-only backup" >&2
                exit 1
            fi
            tar cf - "$@"
        ' | tar xf - -C "${STAGING_DIR}/mosquitto"
}

# backup_mosquitto_data copies the broker persistence volume wholesale.
backup_mosquitto_data() {
    local volume="$1"
    mkdir -p "${STAGING_DIR}/mosquitto-data"
    docker run --rm \
        -v "${volume}:/data:ro" \
        "$ALPINE_IMAGE" \
        tar cf - -C /data . | tar xf - -C "${STAGING_DIR}/mosquitto-data"
}

# --- main ---------------------------------------------------------------------

create_tmp_staging
mkdir -p "${STAGING_DIR}/mcm" "${STAGING_DIR}/mosquitto"

echo "backup.sh: resolving volumes (COMPOSE_FILE=${COMPOSE_FILE:-docker-compose.yml}) …"
MCM_VOLUME="$(mcm_data_volume)"
require_volume "$MCM_VOLUME"
MOSQ_VOLUME="$(mosquitto_config_volume)"
if [ "$SKIP_MOSQUITTO" != true ]; then
    require_volume "$MOSQ_VOLUME"
fi
if [ "$INCLUDE_BROKER_DATA" = true ]; then
    MOSQ_DATA_VOLUME="$(mosquitto_data_volume)"
    require_volume "$MOSQ_DATA_VOLUME"
fi
echo "  MCM data volume      → $MCM_VOLUME"
echo "  Mosquitto config vol → $MOSQ_VOLUME"

echo "backup.sh: snapshotting SQLite (online, no downtime) …"
backup_mcm_data "$MCM_VOLUME"

if [ "$SKIP_MOSQUITTO" != true ]; then
    echo "backup.sh: collecting Mosquitto configuration …"
    backup_mosquitto_files "$MOSQ_VOLUME"
fi

if [ "$INCLUDE_BROKER_DATA" = true ]; then
    echo "backup.sh: collecting broker persistence (--include-broker-data) …"
    backup_mosquitto_data "$MOSQ_DATA_VOLUME"
fi

echo "backup.sh: writing manifest …"
# The manifest enumerates EVERY staged file (mcm.db, bootstrap,
# mosquitto config, certificates, broker persistence when included) so
# restore.sh can verify the integrity of the whole archive — not just
# the database (issue #295, criterion "incluir manifiesto …
# certificados y persistencia del broker cuando corresponda").
# A manifest cannot contain its own digest (that would be
# self-referential). It lists every payload file; the archive transport
# protects manifest.json itself. Enumerate the staging tree dynamically
# so optional certificates and broker persistence are covered too.
manifest_file_args=()
while IFS= read -r -d '' staged_file; do
    rel_label="${staged_file#"${STAGING_DIR}/"}"
    manifest_file_args+=(--file "$staged_file" --label "$rel_label")
done < <(find "$STAGING_DIR" -type f ! -name 'manifest.json' -print0 | sort -z)

write_manifest "$STAGING_DIR" \
    "operator=$OPERATOR" \
    "git_commit=$GIT_COMMIT" \
    "mcm_version=$MCM_VERSION" \
    "include_broker_data=$INCLUDE_BROKER_DATA" \
    "${manifest_file_args[@]}" \
    > /dev/null
# The same check the restore runs: an archive it would refuse is not a backup.
verify_manifest "$STAGING_DIR"

echo "backup.sh: packaging …"
if [ "$BACKUP_FILE" = "-" ]; then
    tar czf - --mode=go-rwx -C "$STAGING_DIR" . >&3
else
    out_dir="$(dirname "$BACKUP_FILE")"
    mkdir -p "$out_dir"
    # Package into a temporary file in the same directory and publish it
    # with an atomic rename, so a failed or interrupted tar never
    # truncates the previous good archive (issue #401).
    TMP_ARCHIVE="$(mktemp "${out_dir}/.$(basename "$BACKUP_FILE").XXXXXX")"
    tar czf "$TMP_ARCHIVE" --mode=go-rwx -C "$STAGING_DIR" .
    chmod 0600 "$TMP_ARCHIVE"
    mv -f "$TMP_ARCHIVE" "$BACKUP_FILE"
    TMP_ARCHIVE=""
    echo "backup.sh: wrote $BACKUP_FILE (mode 0600; contains secrets, store securely)"
fi
