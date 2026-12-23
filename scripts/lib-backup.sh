#!/usr/bin/env bash
# lib-backup.sh — shared helpers for backup.sh / restore.sh (issue #295).
#
# Conventions:
#   - Pure bash helpers; does NOT touch docker directly except for the
#     compose_volume_name resolver which wraps `docker compose config`.
#   - All functions are idempotent and re-entrant.
#   - All paths are taken from $REPO_ROOT or set explicitly via env vars
#     (never hard-coded).
#
# Sourced by backup.sh / restore.sh. Also sourced by the unit tests at
# scripts/tests/test-lib-backup.sh.

# Avoid double-sourcing.
if [ -n "${LIB_BACKUP_LOADED:-}" ]; then
    return 0
fi
LIB_BACKUP_LOADED=1

# Bail out on errors / unset vars / failed pipes in anything that sources us.
# Individual helper functions still avoid `set -e` internally so callers can
# inspect failure paths explicitly.

# ---
# compose_volume_name <repo-root> <volume-key>
#
# Prints the real name of the volume a Compose file declares under a key
# (e.g. "mcm_data"). The name comes from the resolved Compose model, so the
# project name, an override file and an explicit `name:` are all honoured.
#
# Compose loads the file(s) named by $COMPOSE_FILE (relative paths are
# taken from <repo-root>), else docker-compose.yml. A key the loaded model
# does not declare fails (return 1) so callers stop before writing into a
# volume the deployed stack never reads (issue #424).
compose_volume_name() {
    local repo_root="${1:-$(pwd)}" volume_key="${2:?compose_volume_name requires volume key}"
    local model name
    if ! model="$(cd "$repo_root" && docker compose config 2>/dev/null)"; then
        echo "lib-backup: cannot read the Compose model (COMPOSE_FILE=${COMPOSE_FILE:-docker-compose.yml})" >&2
        return 1
    fi
    name="$(awk -v key="${volume_key}:" '
        /^[^ ]/ { volumes = ($1 == "volumes:") }
        volumes && /^  [^ ]/ { current = $1 }
        volumes && current == key && /^    name: / { gsub(/"/, "", $2); print $2; exit }
    ' <<< "$model")"
    if [ -z "$name" ]; then
        echo "lib-backup: volume ${volume_key} is not declared in the Compose model (COMPOSE_FILE=${COMPOSE_FILE:-docker-compose.yml}); refusing to continue" >&2
        return 1
    fi
    printf '%s\n' "$name"
}

# ---
# sha256_file <path>
#
# Returns the hex SHA-256 digest of `path`. Empty path or missing file
# produces empty output (do not call with both unset).
sha256_file() {
    local f="${1:?sha256_file requires path}"
    if [ ! -f "$f" ]; then
        echo "lib-backup: sha256_file: missing $f" >&2
        return 1
    fi
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$f" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$f" | awk '{print $1}'
    else
        echo "lib-backup: sha256_file: no sha256sum or shasum available" >&2
        return 1
    fi
}

# ---
# normalize_archive_target_dir <path>
#
# Strip a single trailing slash so volume mount paths canonicalize
# uniformly (Docker occasionally reports them either way).
normalize_archive_target_dir() {
    local p="${1:-}"
    # Strip exactly one trailing slash, but never the root.
    if [ -z "$p" ]; then
        printf '%s\n' ""
        return 0
    fi
    p="${p%/}"
    if [ -z "$p" ]; then
        printf '%s\n' "/"
        return 0
    fi
    printf '%s\n' "$p"
}

# ---
# write_manifest <staging-dir> <key=value>... --file <path> --label <relpath>
#                       [--file <path> --label <relpath>]...
#
# Walks the staging directory, writes each labeled file's sha256 to
# `manifest.json`. Manifest shape:
#   {
#     "created_at": "...",
#     "operator": "...",
#     "mcm_version": "...",
#     "git_commit": "...",
#     "project_name": "...",
#     "files": { "<relpath>": { "size": N, "sha256": "..." }, ... }
#   }
#
# Writes the manifest to <staging>/manifest.json. The function also
# prints the manifest path to stdout for backward-compat with the test
# that expects a path.
write_manifest() {
    local staging="$1"
    shift

    local created_at
    created_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

    local entries_json=""
    local key_value_pairs=""
    while [ "$#" -gt 0 ]; do
        case "$1" in
            --file)
                local fpath="$2"
                shift 3
                local label="$1"
                shift
                local sha size rel
                rel="$(normalize_archive_target_dir "$label")"
                sha="$(sha256_file "$fpath")"
                size="$(stat -c %s "$fpath" 2>/dev/null || wc -c < "$fpath")"
                if [ -n "$entries_json" ]; then entries_json="$entries_json, "; fi
                entries_json="${entries_json}\"$rel\": {\"sha256\": \"$sha\", \"size\": $size}"
                ;;
            --*=*|*=*)
                if [ -n "$key_value_pairs" ]; then key_value_pairs="$key_value_pairs, "; fi
                # Strip leading "--" if present.
                local kv="${1#--}"
                key_value_pairs="${key_value_pairs}\"${kv%%=*}\": \"${kv#*=}\""
                shift
                ;;
            *)
                shift
                ;;
        esac
    done

    local manifest_path="${staging}/manifest.json"
    {
        printf '{\n'
        printf '  "created_at": "%s",\n' "$created_at"
        if [ -n "$key_value_pairs" ]; then
            printf '  %s,\n' "$key_value_pairs"
        fi
        printf '  "files": { %s }\n' "$entries_json"
        printf '}\n'
    } > "$manifest_path"
    printf '%s\n' "$manifest_path"
}

# ---
# parse_manifest <manifest.json>
#
# Returns the raw JSON. Empty file returns empty string (with a warning
# to stderr) so callers can detect a malformed archive.
parse_manifest() {
    local manifest_path="${1:?parse_manifest requires path}"
    if [ ! -f "$manifest_path" ]; then
        echo "lib-backup: parse_manifest: missing $manifest_path" >&2
        return 1
    fi
    cat "$manifest_path"
}

# ---
# verify_manifest <staging-dir>
#
# Checks the staged files against <staging-dir>/manifest.json, in both
# directions: every listed file must match its sha256 and every staged file
# must be listed. A manifest without entries is damaged, not "0 files verified".
verify_manifest() {
    local staging="$1" manifest="$1/manifest.json"
    if [ ! -f "$manifest" ]; then
        echo "lib-backup: manifest.json not found in archive" >&2
        return 1
    fi

    local entry label sha actual listed="" count=0 failed=""
    while IFS= read -r entry; do
        [ -n "$entry" ] || continue
        label="${entry#\"}"; label="${label%%\"*}"
        sha="${entry%\"}"; sha="${sha##*\"}"
        actual="$(sha256_file "$staging/$label" 2>/dev/null || echo MISSING)"
        [ "$actual" = "$sha" ] || failed+="  - $label (expected $sha, got $actual)"$'\n'
        listed+="$label"$'\n'
        count=$((count + 1))
    done <<< "$(tr -d '\n' < "$manifest" | grep -oE '"[^"]+": *\{ *"sha256": *"[0-9a-f]{64}"' || true)"

    if [ "$count" -eq 0 ]; then
        echo "lib-backup: manifest.json lists no files; the archive is damaged" >&2
        return 1
    fi

    # Older archives can hold SQLite sidecars, which the restore ignores.
    while IFS= read -r label; do
        case "$label" in "" | mcm/mcm.db-wal | mcm/mcm.db-shm) continue ;; esac
        grep -qxF -- "$label" <<< "$listed" || failed+="  - $label (not listed in the manifest)"$'\n'
    done <<< "$(cd "$staging" && find . -type f ! -path ./manifest.json | sed 's|^\./||')"

    if [ -n "$failed" ]; then
        printf 'lib-backup: manifest verification failed for:\n%s' "$failed" >&2
        return 1
    fi
    echo "lib-backup: manifest verified ($count files)"
}
