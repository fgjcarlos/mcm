#!/usr/bin/env bash
# The e2e scripts must never touch the developer's stack (#465): own Compose
# project, container names and host ports, and no `down` against project "mcm".
# Docker is stubbed; `docker compose config` alone reaches the real client,
# which needs no daemon. Every script runs from a throwaway copy of the repo.
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

fail() { printf 'FAIL: %s\n' "$1" >&2; exit 1; }
pass() { printf 'PASS: %s\n' "$1"; }

# Named "mcm" so a script that sets no project gets the developer's one.
REPO="$TMP_DIR/mcm"
mkdir -p "$REPO" "$TMP_DIR/bin"
cp -r "$ROOT/scripts" "$ROOT"/docker-compose*.yml "$REPO/"

export REAL_DOCKER
REAL_DOCKER="$(command -v docker)"
cat > "$TMP_DIR/bin/docker" <<'STUB'
#!/usr/bin/env bash
[ "$1" = compose ] || exit 0
shift
global=()
project="${COMPOSE_PROJECT_NAME:-$(basename "$PWD")}"
while [[ "${1:-}" == -* ]]; do
    [ "$1" = -p ] && project="$2"
    global+=("$1" "$2")
    shift 2
done
printf '%s %s\n' "$project" "$1" >> "$CALLS"
if [ "$1" = up ]; then
    "$REAL_DOCKER" compose "${global[@]}" config --format json > "$CALLS.model"
    exit 1
fi
STUB
cat > "$TMP_DIR/bin/curl" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$CALLS.curl"
STUB
printf '#!/usr/bin/env bash\nexit 1\n' > "$TMP_DIR/bin/sudo"
chmod +x "$TMP_DIR/bin/"*

# A developer's shell must not be able to redirect a script to their stack.
run() {
    PATH="$TMP_DIR/bin:$PATH" COMPOSE_PROJECT_NAME=mcm COMPOSE_FILE=docker-compose.yml \
        MCM_PORT=8080 MCM_AUTH_TOKEN=token MCM_BOOTSTRAP_ADMIN_PASSWORD=password \
        E2E_ACL_SCOPE_OVERRIDE="$TMP_DIR/acl-scope.yml" \
        timeout 30 bash "$REPO/$1" >"$CALLS.out" 2>&1 || true
}

check_stack() {
    local script="$1" model="$CALLS.model"
    run "$script"
    [ -s "$model" ] || fail "$script never brought a stack up: $(tail -5 "$CALLS.out")"
    jq -e '.name != "mcm" and (.name | startswith("mcm-e2e-"))' "$model" >/dev/null \
        || fail "$script uses project $(jq -r .name "$model")"
    jq -e '.name as $p | [.services[].container_name] | all(startswith($p + "-"))' "$model" >/dev/null \
        || fail "$script uses container names $(jq -c '[.services[].container_name]' "$model")"
    jq -e '[.services[].ports[]?.published] | all(. != "1883" and . != "9001" and . != "8080")' "$model" >/dev/null \
        || fail "$script publishes dev ports $(jq -c '[.services[].ports[]?.published]' "$model")"
    jq -e '.services.mcm.environment.MCM_MOSQUITTO_DEPLOY_CONTAINER_NAME == .services.mosquitto.container_name' "$model" >/dev/null \
        || fail "$script: MCM signals another broker container"
    jq -e '[.volumes[].name, .networks[].name] | all(startswith("mcm_") | not)' "$model" >/dev/null \
        || fail "$script shares volumes or networks with the dev stack"
    # MCM refuses to start on an MCM_* variable it does not declare.
    local name
    for name in $(jq -r '.services.mcm.environment | keys[] | select(startswith("MCM_"))' "$model"); do
        grep -q "\"$name\"" "$ROOT/internal/config/env_bindings.go" || fail "$script passes unknown $name to MCM"
    done
    jq -e '.services.mcm.environment.COMPOSE_PROJECT_NAME == .name' "$model" >/dev/null \
        || fail "$script: MCM restarts the broker of another project"
    grep -q ' down$' "$CALLS" || fail "$script did not tear its stack down"
    if grep -q '^mcm ' "$CALLS"; then
        fail "$script ran Compose against the dev project: $(tr '\n' ';' < "$CALLS")"
    fi
    pass "$script runs in $(jq -r .name "$model")"
}

owners=(
    scripts/quickstart-smoke.sh
    scripts/e2e-deploy.sh
    scripts/e2e-rollback.sh
    scripts/e2e-verify.sh
    scripts/e2e-recovery.sh
    scripts/e2e-broker-config.sh
    scripts/e2e-broker-observability.sh
    scripts/tests/test-e2e-acl-scoped-listener.sh
)
for script in "${owners[@]}"; do
    export CALLS="$TMP_DIR/calls-$(basename "$script")"
    check_stack "$script"
done

# Without the .env guard, a developer's .env must not win either.
printf 'COMPOSE_PROJECT_NAME=mcm\nCOMPOSE_FILE=docker-compose.yml\nMCM_PORT=8080\n' > "$REPO/.env"
for script in scripts/e2e-broker-config.sh scripts/e2e-broker-observability.sh \
    scripts/tests/test-e2e-acl-scoped-listener.sh; do
    export CALLS="$TMP_DIR/env-$(basename "$script")"
    check_stack "$script"
done
rm "$REPO/.env"

# These drive a stack that is already up: it must be the isolated one by default.
for name in broker-settings broker-tls listeners; do
    export CALLS="$TMP_DIR/client-$name"
    run "scripts/e2e-$name.sh"
    grep -q '127\.0\.0\.1:18080/' "$CALLS.curl" \
        || fail "e2e-$name.sh does not target the isolated stack: $(head -3 "$CALLS.curl" 2>/dev/null)"
    grep -Eq "use_e2e_stack $name( |\$)" "$ROOT/.github/workflows/ci.yml" \
        || fail "CI does not start the $name stack with the same project"
    pass "e2e-$name.sh targets the isolated stack"
done
grep -Eq 'use_e2e_stack broker-observability( |$)' "$ROOT/.github/workflows/ci.yml" \
    || fail 'CI does not start the broker-observability stack with the same project'
if grep -En -- '-p mcm([^-]|$)' "$ROOT/.github/workflows/ci.yml"; then
    fail 'CI still starts a stack in the dev project'
fi
mapfile -t e2e < <(printf '%s\n' "$ROOT"/scripts/e2e-*.sh | grep -Ev '/e2e-prod\.sh$')
if grep -En 'mcm_default|mcm-mosquitto|mcm-server|:8080\}|-p mcm([^-]|$)' "${e2e[@]}"; then
    fail 'an e2e script still names the dev stack'
fi
pass 'CI and scripts agree on the isolated names'

# cleanup reads $? first: a command before it in the trap turns a failure into exit 0.
if grep -En "^ *trap '.*; *cleanup" "$ROOT"/scripts/*.sh "$ROOT"/scripts/tests/*.sh; then
    fail 'an EXIT trap runs a command before cleanup and hides the failure'
fi
pass 'no EXIT trap hides a failed check'
