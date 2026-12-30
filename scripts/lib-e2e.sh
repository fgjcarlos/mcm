#!/usr/bin/env bash
# lib-e2e.sh — the steps the end-to-end scripts share.
#
# Sourcing only defines functions and variables: nothing starts, stops or traps.
# The request helpers use the caller's HOST_URL, TOKEN, MFA_TOKEN and MFA_PROOF.

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib-docker-host-gid.sh
source "$REPO_ROOT/scripts/lib-docker-host-gid.sh"
# shellcheck source=lib-e2e-stack.sh
source "$REPO_ROOT/scripts/lib-e2e-stack.sh"

GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[0;33m'
RESET='\033[0m'

pass() { printf '%b\n' "${GREEN}✓ step $1: $2${RESET}"; }
fail() { printf '%b\n' "${RED}✗ $1${RESET}" >&2; exit 1; }
skip() { printf '%b\n' "${YELLOW}SKIP: $1${RESET}"; }

# --- preconditions -----------------------------------------------------------

# e2e_admin_provisioning [PASSWORD]: test-only admin. Never a dev default.
e2e_admin_provisioning() {
    export MCM_BOOTSTRAP_ADMIN_USERNAME=admin
    export MCM_BOOTSTRAP_ADMIN_PASSWORD="${1:-e2e-admin-test-password-1234}"
}

e2e_require_tools() {
    local tool
    for tool in "$@"; do
        command -v "$tool" >/dev/null 2>&1 || { echo "Required tool is unavailable: $tool" >&2; exit 2; }
    done
}

# e2e_ensure_jq SCRIPT_NAME
e2e_ensure_jq() {
    command -v jq >/dev/null 2>&1 && return 0
    echo "--- $1: installing jq ---"
    if command -v apt-get >/dev/null 2>&1; then
        sudo apt-get update -qq && sudo apt-get install -y -qq jq
    elif command -v dnf >/dev/null 2>&1; then
        sudo dnf install -y jq
    elif command -v apk >/dev/null 2>&1; then
        sudo apk add --no-cache jq
    else
        echo "Cannot install jq: no supported package manager found" >&2
        exit 1
    fi
    return 0
}

# The message stays in the caller: test-e2e-env-guard.sh finds guarded scripts by it.
e2e_refuse_env_file() {
    [ -f "$REPO_ROOT/.env" ] || return 0
    echo "$1" >&2
    exit 1
}

# --- waiting -----------------------------------------------------------------

e2e_is_up() { curl -fsS "$1" >/dev/null 2>&1; }

e2e_mosquitto_healthy() { docker compose ps mosquitto 2>/dev/null | grep -q "(healthy)"; }

# e2e_poll ATTEMPTS INTERVAL COMMAND...; E2E_ATTEMPT holds the successful attempt.
e2e_poll() {
    local attempts="$1" interval="$2"
    shift 2
    for E2E_ATTEMPT in $(seq 1 "$attempts"); do
        "$@" && return 0
        sleep "$interval"
    done
    return 1
}

# e2e_wait_until SECONDS INTERVAL COMMAND...: the same with a wall-clock budget.
e2e_wait_until() {
    local deadline=$((SECONDS + $1)) interval="$2"
    shift 2
    while (( SECONDS < deadline )); do
        "$@" && return 0
        sleep "$interval"
    done
    return 1
}

# e2e_wait_live URL ATTEMPTS [LABEL]
e2e_wait_live() {
    local label="${3:+ $3}"
    if e2e_poll "$2" 1 e2e_is_up "$1"; then
        echo "livez ready${label} after ${E2E_ATTEMPT}s"
        return 0
    fi
    echo "MCM did not become live${label} within ${2}s" >&2
    return 1
}

e2e_require_healthz() {
    curl -fsS "$1" >/dev/null && return 0
    echo "healthz did not return 200" >&2
    exit 1
}

# --- API ---------------------------------------------------------------------

# e2e_curl TOKEN PROOF METHOD URL BODY [curl option...]; empty PROOF or BODY is not sent.
e2e_curl() {
    local args=(-sS -X "$3" "$4" -H "Authorization: Bearer $1")
    [ -z "$2" ] || args+=(-H "X-MCM-MFA: $2")
    [ -z "$5" ] || args+=(-H 'Content-Type: application/json' -d "$5")
    shift 5
    curl "${args[@]}" "$@"
}

# auth_curl METHOD PATH [BODY] writes the response to stdout.
auth_curl() { e2e_curl "$TOKEN" '' "$1" "$HOST_URL$2" "${3:-}"; }

# The *_json helpers leave the response in OUTPUT and print the HTTP status.
e2e_get_json() { e2e_curl "$TOKEN" '' GET "$HOST_URL$1" '' -o "$2" -w '%{http_code}'; }
e2e_post_json() { e2e_curl "$TOKEN" '' POST "$HOST_URL$1" "$2" -o "$3" -w '%{http_code}'; }
e2e_post_json_mfa() { e2e_curl "$MFA_TOKEN" "$MFA_PROOF" POST "$HOST_URL$1" "$2" -o "$3" -w '%{http_code}'; }

# e2e_login_request BASE_URL PASSWORD [curl option...]
e2e_login_request() {
    local url="$1/api/v1/auth/login" password="$2"
    shift 2
    curl -sS -X POST "$url" \
        -H 'Content-Type: application/json' \
        -d "{\"username\":\"admin\",\"password\":\"${password}\"}" "$@"
}

# e2e_admin_login PASSWORD sets TOKEN, which may be empty; exits unless HTTP 200.
e2e_admin_login() {
    local body code
    body="$(mktemp)"
    code="$(e2e_login_request "$HOST_URL" "$1" -o "$body" -w '%{http_code}' || echo "000")"
    if [ "$code" != "200" ]; then
        echo "login failed with HTTP $code:" >&2
        cat "$body" >&2
        rm -f "$body"
        exit 1
    fi
    TOKEN="$(jq -r '.token // .access_token // .jwt // empty' "$body")"
    rm -f "$body"
}

# A recent, session-bound MFA proof: sets MFA_TOKEN and MFA_PROOF (see mfa-step-up.sh).
e2e_mfa_step_up() {
    read -r MFA_TOKEN MFA_PROOF <<<"$("$REPO_ROOT/scripts/mfa-step-up.sh" "$1" "$2")"
    [ -n "$MFA_PROOF" ]
}

e2e_require_mfa() {
    if ! e2e_mfa_step_up "$HOST_URL" "$TOKEN"; then
        echo "could not obtain a recent MFA proof" >&2
        exit 1
    fi
    echo "recent MFA proof acquired"
}

# --- response files and teardown ---------------------------------------------

TMP_FILES=()

response_file() {
    RESPONSE_FILE="$(mktemp)"
    TMP_FILES+=("$RESPONSE_FILE")
}

e2e_remove_tmp_files() {
    local file
    for file in "${TMP_FILES[@]}"; do
        rm -f "$file"
    done
}

# EXIT trap of the scripts that own nothing but response files.
e2e_exit_removing_tmp_files() {
    local exit_code=$?
    e2e_remove_tmp_files
    exit "$exit_code"
}

e2e_logs() { docker compose logs "$@" >&2 || true; }

# e2e_down [option...] removes the stack and its volumes; set the e2e project name first.
e2e_down() { (cd "$REPO_ROOT" && docker compose down -v "$@" >/dev/null 2>&1) || true; }
