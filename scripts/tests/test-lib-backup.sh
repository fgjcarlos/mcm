#!/usr/bin/env bash
# Unit tests for scripts/lib-backup.sh.
#
# Run from the repo root:
#   bash scripts/tests/test-lib-backup.sh
#
# Convention: lib-backup.sh is sourced, each test is a function named
# test_*. assert_* helpers report pass/fail. Exit code is non-zero on the
# first failure (or at the end with the summary).
#
# These tests do NOT require docker — they exercise the pure helpers
# (sha256, manifest writer/parser) and stub the docker binary for
# compose_volume_name.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=../lib-backup.sh
source "${REPO_ROOT}/scripts/lib-backup.sh"

PASS=0
FAIL=0

# --- minimal assert helpers -------------------------------------------------

assert_eq() {
    local expected="$1" actual="$2" msg="${3:-}"
    if [ "$expected" = "$actual" ]; then
        PASS=$((PASS + 1))
    else
        FAIL=$((FAIL + 1))
        echo "FAIL: $msg" >&2
        echo "  expected: $expected" >&2
        echo "  actual:   $actual" >&2
    fi
}

assert_true() {
    local actual="$1" msg="${2:-}"
    if [ "$actual" = "true" ] || [ "$actual" = "0" ]; then
        PASS=$((PASS + 1))
    else
        FAIL=$((FAIL + 1))
        echo "FAIL: $msg (got: $actual)" >&2
    fi
}

assert_contains() {
    local haystack="$1" needle="$2" msg="${3:-}"
    if [[ "$haystack" == *"$needle"* ]]; then
        PASS=$((PASS + 1))
    else
        FAIL=$((FAIL + 1))
        echo "FAIL: $msg" >&2
        echo "  haystack: $haystack" >&2
        echo "  needle:   $needle" >&2
    fi
}

# --- tests --------------------------------------------------------------------

test_compose_volume_name_comes_from_the_model() {
    # Stub docker so the test does not need a running daemon. The model of
    # `docker compose config` carries the resolved name of every volume.
    local stub_dir
    stub_dir="$(mktemp -d)"
    cat > "${stub_dir}/docker" <<'EOF'
#!/usr/bin/env bash
[ "$*" = "compose config" ] || exit 1
cat <<'YAML'
name: myproj
networks:
  mcm_data:
    name: wrong_network
volumes:
  other_mcm_data:
    name: wrong_volume
  mcm_data:
    name: custom-name
  mosquitto_config:
    name: "123"
    external: true
YAML
EOF
    chmod +x "${stub_dir}/docker"

    assert_eq "custom-name" "$(PATH="${stub_dir}:$PATH" compose_volume_name "/tmp" "mcm_data")" "compose_volume_name should use the resolved name"
    assert_eq "123" "$(PATH="${stub_dir}:$PATH" compose_volume_name "/tmp" "mosquitto_config")" "compose_volume_name should unquote the name"

    rm -rf "$stub_dir"
}

test_compose_volume_name_rejects_undeclared_volume() {
    # Issue #424: a key the Compose model does not declare must fail.
    local stub_dir
    stub_dir="$(mktemp -d)"
    cat > "${stub_dir}/docker" <<'EOF'
#!/usr/bin/env bash
[ "$1" = "compose" ] && [ "$2" = "config" ] && printf 'volumes:\n  mosquitto_config:\n    name: x_mosquitto_config\n'
exit 0
EOF
    chmod +x "${stub_dir}/docker"

    local result rc=0
    result="$(PATH="${stub_dir}:$PATH" COMPOSE_FILE="docker-compose.prod.yml" compose_volume_name "/tmp" "mcm_data" 2>&1)" || rc=$?
    assert_eq "1" "$rc" "compose_volume_name should fail for an undeclared volume"
    assert_eq "lib-backup: volume mcm_data is not declared in the Compose model (COMPOSE_FILE=docker-compose.prod.yml); refusing to continue" "$result" "compose_volume_name should name the undeclared volume"

    rm -rf "$stub_dir"
}

test_sha256_file_for_empty_input() {
    local f
    f="$(mktemp)"
    local result
    result="$(sha256_file "$f")"
    # sha256 of an empty file
    assert_eq "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" "$result" "sha256_file for empty input"

    rm -f "$f"
}

test_sha256_file_for_known_content() {
    local f
    f="$(mktemp)"
    printf 'hello\n' > "$f"
    local result
    result="$(sha256_file "$f")"
    # sha256 of "hello\n"
    assert_eq "5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03" "$result" "sha256_file for known content"
    rm -f "$f"
}

test_write_manifest_round_trip() {
    local staging
    staging="$(mktemp -d)"
    mkdir -p "${staging}/mcm" "${staging}/mosquitto"
    echo "db" > "${staging}/mcm/mcm.db"
    echo "passwd" > "${staging}/mosquitto/passwd"

    local manifest_path
    manifest_path="$(write_manifest "$staging" \
        "operator=tester" \
        "git_commit=abc123" \
        "mcm_version=v0.1.0" \
        --file "${staging}/mcm/mcm.db" --label "mcm.db" \
        --file "${staging}/mosquitto/passwd" --label "mosquitto/passwd")"

    assert_contains "$manifest_path" "manifest.json" "manifest path should end with manifest.json"
    [ -f "$manifest_path" ] || { FAIL=$((FAIL+1)); echo "FAIL: manifest file not written" >&2; return; }
    PASS=$((PASS+1))

    local parsed
    parsed="$(parse_manifest "$manifest_path")"
    assert_contains "$parsed" '"operator": "tester"' "manifest should round-trip operator"
    assert_contains "$parsed" '"git_commit": "abc123"' "manifest should round-trip git_commit"
    assert_contains "$parsed" '"mcm_version": "v0.1.0"' "manifest should round-trip mcm_version"
    assert_contains "$parsed" 'mcm.db' "manifest should list mcm.db"
    assert_contains "$parsed" 'mosquitto/passwd' "manifest should list mosquitto/passwd"
    assert_contains "$parsed" '"sha256":' "manifest should include sha256 per entry"

    rm -rf "$staging"
}

test_normalize_archive_target_dir() {
    # Volume mounts sometimes end with a trailing slash; normalize them.
    local result
    result="$(normalize_archive_target_dir "/var/lib/mcm/")"
    assert_eq "/var/lib/mcm" "$result" "trailing slash should be stripped"

    result="$(normalize_archive_target_dir "/var/lib/mcm")"
    assert_eq "/var/lib/mcm" "$result" "no trailing slash should be untouched"

    result="$(normalize_archive_target_dir "")"
    assert_eq "" "$result" "empty path should be empty"
}

# --- runner ------------------------------------------------------------------

run_tests() {
    test_compose_volume_name_comes_from_the_model
    test_compose_volume_name_rejects_undeclared_volume
    test_sha256_file_for_empty_input
    test_sha256_file_for_known_content
    test_write_manifest_round_trip
    test_normalize_archive_target_dir
}

run_tests

echo
echo "lib-backup.sh tests: ${PASS} passed, ${FAIL} failed"
if [ "$FAIL" -gt 0 ]; then
    exit 1
fi
