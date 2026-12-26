#!/usr/bin/env bash
# A script that refuses to run because the operator has a .env file must
# leave the operator's stack alone: no `docker compose down -v`, or the
# refusal itself deletes the volumes it is meant to protect. Docker is
# stubbed and every script runs from a throwaway copy of the repo.
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

fail() { printf 'FAIL: %s\n' "$1" >&2; exit 1; }
pass() { printf 'PASS: %s\n' "$1"; }

mkdir -p "$TMP_DIR/repo" "$TMP_DIR/bin"
cp -r "$ROOT/scripts" "$TMP_DIR/repo/scripts"
touch "$TMP_DIR/repo/.env"
# The stub shadows the real client; sudo is stubbed so a missing tool can
# never install packages from here.
cat > "$TMP_DIR/bin/docker" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$DOCKER_CALLS"
STUB
printf '#!/usr/bin/env bash\nexit 1\n' > "$TMP_DIR/bin/sudo"
chmod +x "$TMP_DIR/bin/docker" "$TMP_DIR/bin/sudo"

mapfile -t scripts < <(cd "$ROOT/scripts" && grep -l 'Refusing to run: .env exists' ./*.sh)
[ "${#scripts[@]}" -ge 6 ] || fail "expected at least 6 guarded scripts, found ${#scripts[@]}"

for script in "${scripts[@]}"; do
    name="$(basename "$script")"
    export DOCKER_CALLS="$TMP_DIR/calls-$name"
    : > "$DOCKER_CALLS"
    if output="$(PATH="$TMP_DIR/bin:$PATH" timeout 20 bash "$TMP_DIR/repo/scripts/$name" 2>&1)"; then
        fail "$name ran although .env exists"
    fi
    grep -q 'Refusing to run' <<<"$output" || fail "$name did not reach the .env guard: $output"
    if grep -Eq '(^| )(down|rm|start|up)( |$)' "$DOCKER_CALLS"; then
        fail "$name touched the stack after refusing to run: $(tr '\n' ';' < "$DOCKER_CALLS")"
    fi
    pass "$name refuses to run and leaves the stack alone"
done
