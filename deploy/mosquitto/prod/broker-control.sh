#!/bin/sh
# broker-control.sh reload|restart — asks broker-supervisor.sh to reload or
# restart Mosquitto and waits for the answer. MCM runs it as
# MCM_MOSQUITTO_DEPLOY_RELOAD_COMMAND and MCM_MOSQUITTO_DEPLOY_RESTART_COMMAND
# in docker-compose.prod.yml. It exits 0 only when the broker did it.
set -eu

ACTION="${1:-}"
CONTROL_DIR="${MCM_BROKER_CONTROL_DIR:-/var/lib/mosquitto-control}"
TIMEOUT_SECONDS="${MCM_BROKER_CONTROL_TIMEOUT:-45}"

case "$ACTION" in
    reload|restart) ;;
    *) echo "usage: broker-control.sh reload|restart" >&2; exit 2 ;;
esac

id="$(date +%s)-$$"
request="$CONTROL_DIR/request.$id"
result="$CONTROL_DIR/result.$id"
trap 'rm -f "$CONTROL_DIR/.request.$id" "$request" "$result"' EXIT

if ! printf '%s\n' "$ACTION" > "$CONTROL_DIR/.request.$id"; then
    echo "broker-control: cannot write to $CONTROL_DIR" >&2
    exit 1
fi
mv -f "$CONTROL_DIR/.request.$id" "$request"

waited=0
while [ ! -f "$result" ]; do
    if [ "$waited" -ge "$TIMEOUT_SECONDS" ]; then
        echo "broker-control: the broker container did not answer the $ACTION request in ${TIMEOUT_SECONDS}s" >&2
        exit 1
    fi
    sleep 1
    waited=$((waited + 1))
done

answer="$(cat "$result")"
if [ "$answer" != "ok" ]; then
    echo "broker-control: $ACTION failed: ${answer#error: }" >&2
    exit 1
fi
