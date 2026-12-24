#!/bin/sh
# broker-supervisor.sh — runs Mosquitto and answers the reload and restart
# requests MCM leaves in a shared volume (docker-compose.prod.yml).
#
# MCM must be able to reload and restart the broker, but giving it the
# Docker socket or the broker's PID namespace would give it far more than
# that. This script is PID 1 of the broker container and accepts two verbs
# only. mosquitto-bootstrap.sh starts it as the broker user through
# MCM_BROKER_LAUNCHER, with the broker's own arguments.
#
# Protocol, in $MCM_BROKER_CONTROL_DIR (see broker-control.sh, the client):
#   request.<id>   "reload" or "restart", written by MCM with a rename
#   result.<id>    "ok" or "error: <reason>", written here with a rename
#
# A broker that stops on its own ends the container, so the restart policy
# brings it back. A broker that does not come up after a requested restart
# is retried here for a while instead: MCM restores the previous files and
# may ask for another restart, which a new container would miss.
set -u

CONTROL_DIR="${MCM_BROKER_CONTROL_DIR:?broker-supervisor: MCM_BROKER_CONTROL_DIR is required}"
BROKER_BIN="${MCM_BROKER_BIN:-/usr/sbin/mosquitto}"
# How long a started broker must stay up to count as running.
SETTLE_SECONDS="${MCM_BROKER_SETTLE_SECONDS:-2}"
# How often, and for how long, to retry a broker that did not start.
RETRY_SECONDS="${MCM_BROKER_RETRY_SECONDS:-3}"
RECOVERY_SECONDS="${MCM_BROKER_RECOVERY_SECONDS:-60}"
# Mosquitto writes its persistence file before it exits.
STOP_SECONDS="${MCM_BROKER_STOP_SECONDS:-20}"

log() { echo "broker-supervisor: $*" >&2; }

broker_pid=""

start_broker() {
    "$BROKER_BIN" "$@" &
    broker_pid=$!
}

# A finished child stays a zombie, which `kill -0` still accepts, until it is
# waited for: ask the process table for its state instead.
broker_running() {
    [ -n "$broker_pid" ] || return 1
    [ -r "/proc/$broker_pid/stat" ] || return 1
    case "$(sed 's/^.*) //' "/proc/$broker_pid/stat" 2>/dev/null)" in
        ""|Z*|X*) return 1 ;;
    esac
}

stop_broker() {
    if broker_running; then
        kill -TERM "$broker_pid" 2>/dev/null
        waited=0
        while broker_running; do
            if [ "$waited" -ge "$STOP_SECONDS" ]; then
                log "the broker did not stop after ${STOP_SECONDS}s, killing it"
                kill -KILL "$broker_pid" 2>/dev/null
                break
            fi
            sleep 1
            waited=$((waited + 1))
        done
    fi
    [ -z "$broker_pid" ] || wait "$broker_pid" 2>/dev/null
    broker_pid=""
}

reply() {
    printf '%s\n' "$2" > "$CONTROL_DIR/.result.$1" \
        && mv -f "$CONTROL_DIR/.result.$1" "$CONTROL_DIR/result.$1"
}

shutdown() {
    trap - TERM INT
    stop_broker
    exit 0
}
trap shutdown TERM INT

# Requests of a previous container must not run against this broker.
rm -f "$CONTROL_DIR"/request.* "$CONTROL_DIR"/result.* "$CONTROL_DIR"/.result.*

start_broker "$@"
# When the broker went down after a failed restart, 0 while it is healthy.
down_since=0
last_try=0

while :; do
    for request in "$CONTROL_DIR"/request.*; do
        [ -f "$request" ] || continue
        id="${request##*/request.}"
        action="$(cat "$request" 2>/dev/null)"
        rm -f "$request"
        case "$action" in
            reload)
                if broker_running && kill -HUP "$broker_pid"; then
                    log "reloaded the broker"
                    reply "$id" "ok"
                else
                    reply "$id" "error: the broker is not running"
                fi
                ;;
            restart)
                log "restarting the broker"
                stop_broker
                start_broker "$@"
                sleep "$SETTLE_SECONDS"
                if broker_running; then
                    down_since=0
                    reply "$id" "ok"
                else
                    down_since="$(date +%s)"
                    last_try="$down_since"
                    log "the broker did not start; retrying for ${RECOVERY_SECONDS}s"
                    reply "$id" "error: the broker did not start; see the log of the broker container"
                fi
                ;;
            *)
                log "ignored an unknown request"
                reply "$id" "error: unknown request"
                ;;
        esac
    done

    if [ "$down_since" -eq 0 ]; then
        if ! broker_running; then
            wait "$broker_pid"
            status=$?
            log "the broker exited with status $status"
            [ "$status" -ne 0 ] || status=1
            exit "$status"
        fi
    else
        now="$(date +%s)"
        if broker_running; then
            if [ $((now - last_try)) -ge "$SETTLE_SECONDS" ]; then
                log "the broker is running again"
                down_since=0
            fi
        elif [ $((now - down_since)) -ge "$RECOVERY_SECONDS" ]; then
            log "the broker is still down, ending the container"
            exit 1
        elif [ $((now - last_try)) -ge "$RETRY_SECONDS" ]; then
            stop_broker
            start_broker "$@"
            last_try="$now"
        fi
    fi
    sleep 1
done
