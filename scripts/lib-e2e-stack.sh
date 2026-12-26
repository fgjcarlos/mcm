#!/usr/bin/env bash
# lib-e2e-stack.sh — runs an e2e stack apart from the developer's one (#465).

# use_e2e_stack <name> [compose-file...]
#
# Points `docker compose` at project mcm-e2e-<name>, with its own container
# names, network, volumes and host port. Assigned, not defaulted: neither a
# .env file nor the caller's shell may redirect a script that ends in `down -v`.
use_e2e_stack() {
    local root file
    root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
    export COMPOSE_PROJECT_NAME="mcm-e2e-$1"
    shift
    COMPOSE_FILE="$root/docker-compose.yml"
    # The e2e overlay goes last so that its ports replace any published before.
    for file in "$@" "$root/docker-compose.e2e.yml"; do
        COMPOSE_FILE+=":$file"
    done
    export COMPOSE_FILE COMPOSE_PATH_SEPARATOR=:
    export MCM_PORT=18080
}
