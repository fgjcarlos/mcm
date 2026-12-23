#!/usr/bin/env bash
# Exercises deploy/mosquitto/prod: the supervisor that runs the production
# broker and the client MCM reloads and restarts it with. A fake broker
# stands in for Mosquitto, so the test needs neither Docker nor root.
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
SUPERVISOR="$ROOT/deploy/mosquitto/prod/broker-supervisor.sh"
CONTROL="$ROOT/deploy/mosquitto/prod/broker-control.sh"
WORK="$(mktemp -d)"
SUPERVISOR_PID=""

cleanup() {
    [ -z "$SUPERVISOR_PID" ] || kill -TERM "$SUPERVISOR_PID" 2>/dev/null || true
    wait 2>/dev/null || true
    rm -rf "$WORK"
}
trap cleanup EXIT

fail() { printf 'FAIL: %s\n' "$1" >&2; cat "$WORK/supervisor.log" >&2 2>/dev/null || true; exit 1; }
pass() { printf 'PASS: %s\n' "$1"; }

mkdir "$WORK/control"
cat > "$WORK/broker" <<'SH'
#!/bin/sh
[ ! -f "$FAKE_BROKER_DIR/broken" ] || { echo 'Error: bad config' >&2; exit 3; }
echo "start $*" >> "$FAKE_BROKER_DIR/events"
echo $$ > "$FAKE_BROKER_DIR/pid"
trap 'echo reload >> "$FAKE_BROKER_DIR/events"' HUP
trap 'echo stop >> "$FAKE_BROKER_DIR/events"; exit 0' TERM
while :; do sleep 0.1; done
SH
chmod +x "$WORK/broker"

export FAKE_BROKER_DIR="$WORK" MCM_BROKER_CONTROL_DIR="$WORK/control" MCM_BROKER_BIN="$WORK/broker"
export MCM_BROKER_SETTLE_SECONDS=1 MCM_BROKER_RETRY_SECONDS=1 MCM_BROKER_RECOVERY_SECONDS=5 MCM_BROKER_CONTROL_TIMEOUT=10

start_supervisor() {
    rm -f "$WORK/events" "$WORK/pid"
    sh "$SUPERVISOR" -c /conf 2>"$WORK/supervisor.log" &
    SUPERVISOR_PID=$!
    for _ in $(seq 1 50); do [ -s "$WORK/pid" ] && return; sleep 0.1; done
    fail 'the supervisor did not start the broker'
}
events() { paste -sd, "$WORK/events"; }
# wait_exit leaves the exit status of the supervisor in EXIT_STATUS, or fails
# with the given message when it does not end.
wait_exit() {
    for _ in $(seq 1 100); do kill -0 "$SUPERVISOR_PID" 2>/dev/null || break; sleep 0.1; done
    ! kill -0 "$SUPERVISOR_PID" 2>/dev/null || fail "$1"
    EXIT_STATUS=0; wait "$SUPERVISOR_PID" || EXIT_STATUS=$?
    SUPERVISOR_PID=""
}

echo restart > "$WORK/control/request.stale"
start_supervisor
sh "$CONTROL" reload || fail 'reload was not accepted'
sleep 0.3
[ "$(events)" = 'start -c /conf,reload' ] || fail "reload: unexpected events: $(events)"
pass 'reload signals the broker, keeps it running and ignores a stale request'

old_pid="$(cat "$WORK/pid")"
sh "$CONTROL" restart || fail 'restart was not accepted'
[ "$(events)" = 'start -c /conf,reload,stop,start -c /conf' ] || fail "restart: unexpected events: $(events)"
[ "$(cat "$WORK/pid")" != "$old_pid" ] || fail 'restart kept the same broker process'
[ -z "$(ls -A "$WORK/control")" ] || fail "files left in the control directory: $(ls -A "$WORK/control")"
pass 'restart stops the broker cleanly, starts a new one and leaves no files'

touch "$WORK/broken"
if sh "$CONTROL" restart 2>"$WORK/err"; then fail 'a broker that does not start was reported as restarted'; fi
grep -Fq 'the broker did not start' "$WORK/err" || fail "unhelpful restart error: $(cat "$WORK/err")"
if sh "$CONTROL" reload 2>/dev/null; then fail 'reload succeeded without a broker'; fi
rm "$WORK/broken"
sh "$CONTROL" restart || fail 'the broker could not be recovered with a second restart'
pass 'a failed restart is reported and a second one recovers the broker'

touch "$WORK/broken"
sh "$CONTROL" restart 2>/dev/null && fail 'a broken broker was reported as restarted'
rm "$WORK/broken" "$WORK/pid"
sleep 7
kill -0 "$SUPERVISOR_PID" 2>/dev/null || fail 'the supervisor ended although the broker could start again'
kill -0 "$(cat "$WORK/pid")" 2>/dev/null || fail 'the broker was not started again without a request'
pass 'a broker that can start again is recovered without a request'

if sh "$CONTROL" 'restart; rm -rf /' 2>/dev/null; then fail 'an unknown action was accepted'; fi
printf 'stop\n' > "$WORK/control/request.x"
for _ in $(seq 1 30); do [ -f "$WORK/control/result.x" ] && break; sleep 0.1; done
grep -Fxq 'error: unknown request' "$WORK/control/result.x" || fail 'the supervisor accepted an unknown request'
pass 'only reload and restart are accepted'

kill -KILL "$(cat "$WORK/pid")"
wait_exit 'the supervisor survived a broker that crashed'
[ "$EXIT_STATUS" -ne 0 ] || fail 'a crashed broker ended the supervisor with status 0'
pass 'a broker that crashes ends the supervisor with an error'

start_supervisor
touch "$WORK/broken"
sh "$CONTROL" restart 2>/dev/null && fail 'a broken broker was reported as restarted'
wait_exit 'the supervisor kept waiting for a broker that never came back'
[ "$EXIT_STATUS" -ne 0 ] || fail 'a broker that never came back ended with status 0'
rm "$WORK/broken"
pass 'a broker that stays down ends the supervisor'

start_supervisor
kill -TERM "$SUPERVISOR_PID"
wait_exit 'the supervisor ignored SIGTERM'
[ "$(events)" = 'start -c /conf,stop' ] || fail "stop: unexpected events: $(events)"
pass 'SIGTERM stops the broker cleanly'

if MCM_BROKER_CONTROL_TIMEOUT=1 sh "$CONTROL" reload 2>"$WORK/err"; then fail 'reload succeeded without a supervisor'; fi
grep -Fq 'did not answer' "$WORK/err" || fail "unhelpful timeout error: $(cat "$WORK/err")"
[ -z "$(find "$WORK/control" -type f ! -name result.x)" ] || fail 'a timed-out request was left behind'
pass 'a request nobody answers fails and is withdrawn'
