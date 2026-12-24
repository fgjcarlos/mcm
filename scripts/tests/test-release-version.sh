#!/usr/bin/env bash
# Checks which refs release.yml may publish, and as what.
set -euo pipefail

SCRIPT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/release-version.sh"
fail() { printf 'FAIL: %s\n' "$1" >&2; exit 1; }

expect() {
    local got
    got="$(bash "$SCRIPT" "$1" | paste -sd' ')" || fail "$1 was refused"
    [ "$got" = "version=$2 prerelease=$3" ] || fail "$1 gave '$got'"
}
expect refs/tags/v0.1.0 0.1.0 false
expect refs/tags/v10.20.30 10.20.30 false
expect refs/tags/v1.0.0-rc.1 1.0.0-rc.1 true
expect refs/heads/main 0.0.0-dev true
expect refs/heads/v1.2.3 0.0.0-dev true

for tag in v1.2 vnext 1.2.3 v1.2.3.4 v01.2.3 v1.2.3- 'v1.2.3-rc 1' v1.2.3+build; do
    if bash "$SCRIPT" "refs/tags/$tag" >/dev/null 2>&1; then fail "tag $tag was accepted"; fi
done
printf 'PASS: only semantic version tags publish, and prereleases are marked\n'
