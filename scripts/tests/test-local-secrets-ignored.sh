#!/usr/bin/env bash
# The local files that hold secrets (documented .env and Compose override,
# and the archives `task backup` writes) must never be staged by
# `git add -A` nor sent to the Docker build context.
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
fail() { printf 'FAIL: %s\n' "$1" >&2; exit 1; }

for path in .env .env.local docker-compose.override.yml backups/mcm-data.tgz; do
    git -C "$ROOT" check-ignore -q --no-index "$path" || fail "$path is not gitignored"
done
for entry in .env '.env.*' docker-compose.override.yml backups; do
    grep -qxF "$entry" "$ROOT/.dockerignore" || fail "$entry is not in .dockerignore"
done
printf 'PASS: local secrets stay out of git and of the build context\n'
