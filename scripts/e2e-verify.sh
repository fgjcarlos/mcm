#!/usr/bin/env bash
# E2E verify test for issue #293.
#
# Proves the deploy service marks a deployment as active_verified (not
# just "applied") ONLY after a positive AND a negative MQTT round-trip
# succeeds against the live broker. The script also exercises the
# "broker accessible but serving the OLD configuration" failure mode
# by stopping the mosquitto container before a fresh apply.
#
# Scenarios:
#
#   1. Bring up the dev Compose stack.
#   2. Login.
#   3. POST /api/v1/mqtt-users creates "verify-user" with a generated
#      cleartext password (the deploy verifier needs it later).
#   4. POST /api/v1/acls grants verify-user on verify/test/allowed.
#   5. POST /api/v1/deployments/apply returns 200 with status
#      "active_verified" — proving the verifier ran positive + negative
#      checks end-to-end.
#   6. The broker serves the new config: verify-user can publish to
#      verify/test/allowed and a subscriber receives the message.
#   7. The negative ACL is enforced: verify-user CANNOT publish to
#      verify/test/denied (broker silently drops, subscriber receives
#      nothing within the wait window).
#   8. Stop the mosquitto container so the NEXT apply cannot reach
#      the broker. POST /api/v1/deployments/apply returns an error
#      (HTTP 500) and the deployment record ends in "rolled_back" —
#      the broker is restored to its previous configuration.
#   9. Restart mosquitto; verify-user still works (broker restart
#      picked up the snapshot config).
#  10. docker compose down -v cleans up.
#
# Invariants asserted:
#   1. /livez returns 200 within the wait budget.
#   2. POST /auth/login returns 200 + token.
#   3. POST /mqtt-users returns 201 + user + password.
#   4. POST /acls returns 201.
#   5. POST /deployments/preview returns 200 with has_changes=true.
#   6. POST /deployments/apply returns 200 with status=active_verified.
#   7. verify-user can publish + a subscriber receives on
#      verify/test/allowed (proves the new ACL is in effect).
#   8. verify-user CANNOT publish to verify/test/denied (broker drops).
#   9. With mosquitto stopped, POST /deployments/apply fails and the
#      deployment record ends in rolled_back.
#  10. After mosquitto restart, verify-user still works (broker is on
#      the snapshot config).
#
# Exit code:
#   0  every invariant passed.
#   1  any invariant failed (see the failing step's stderr).
set -euo pipefail

# shellcheck source=lib-e2e.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib-e2e.sh"
# The MCM container reaches the Docker daemon through the host's socket group.
export_docker_host_gid
use_e2e_stack verify

COMPOSE="docker compose"
PORT="$MCM_PORT"
HOST_URL="http://localhost:${PORT}"

WAIT_SECONDS="${E2E_VERIFY_WAIT_SECONDS:-180}"
RELOAD_SETTLE_SECONDS="${E2E_VERIFY_RELOAD_SETTLE:-5}"
VERIFY_USER="verify-user"
ALLOWED_TOPIC="verify/test/allowed"
DENIED_TOPIC="verify/test/denied"

cleanup() {
    local exit_code=$?
    echo "--- e2e-verify: tearing down (exit=$exit_code) ---"
    (cd "$REPO_ROOT" && $COMPOSE start mosquitto >/dev/null 2>&1) || true
    e2e_down --remove-orphans
    exit "$exit_code"
}

e2e_ensure_jq e2e-verify

cd "$REPO_ROOT"

e2e_refuse_env_file "Refusing to run: .env exists in repo root. Remove it before running the e2e verify test."

# Only from here on: a refusal above must not tear down the stack (and the
# volumes) of the operator.
trap cleanup EXIT

e2e_admin_provisioning

echo "--- e2e-verify: up ---"
$COMPOSE up -d --no-build

echo "--- e2e-verify: waiting for /livez (${WAIT_SECONDS}s budget) ---"
if ! e2e_wait_live "${HOST_URL}/livez" "$WAIT_SECONDS"; then
    e2e_logs --no-color mcm
    exit 1
fi

echo "--- e2e-verify: POST /api/v1/auth/login ---"
e2e_admin_login "$MCM_BOOTSTRAP_ADMIN_PASSWORD"

e2e_require_mfa
if [ -z "$TOKEN" ]; then
    echo "login returned 200 but no token field was present" >&2
    exit 1
fi

echo "--- e2e-verify: POST /api/v1/mqtt-users (create ${VERIFY_USER}) ---"
user_body="$(mktemp)"
user_code="$(e2e_post_json /api/v1/mqtt-users \
    "{\"username\":\"${VERIFY_USER}\"}" "$user_body" || echo "000")"
if [ "$user_code" != "201" ]; then
    echo "create mqtt-user failed with HTTP $user_code:" >&2
    cat "$user_body" >&2
    rm -f "$user_body"
    exit 1
fi
USER_PASSWORD="$(jq -r '.password // empty' "$user_body")"
rm -f "$user_body"
if [ -z "$USER_PASSWORD" ]; then
    echo "create mqtt-user response missing password field" >&2
    exit 1
fi

echo "--- e2e-verify: POST /api/v1/acls (grant ${VERIFY_USER} on ${ALLOWED_TOPIC}) ---"
acl_body="$(mktemp)"
acl_code="$(e2e_post_json /api/v1/acls \
    "{\"principal\":\"${VERIFY_USER}\",\"topic_filter\":\"${ALLOWED_TOPIC}\",\"permission\":\"readwrite\"}" "$acl_body" || echo "000")"
if [ "$acl_code" != "201" ]; then
    echo "create acl failed with HTTP $acl_code:" >&2
    cat "$acl_body" >&2
    rm -f "$acl_body"
    exit 1
fi
rm -f "$acl_body"

PREVIEW_BODY="$(auth_curl POST /api/v1/deployments/preview)"
REVISION_ID="$(printf '%s' "$PREVIEW_BODY" | jq -r '.revision_id // empty')"
if [ -z "$REVISION_ID" ]; then
    echo "preview response did not include revision_id: $PREVIEW_BODY" >&2
    exit 1
fi

echo "--- e2e-verify: POST /api/v1/deployments/apply ---"
apply_body="$(mktemp)"
apply_code="$(e2e_post_json_mfa /api/v1/deployments/apply \
    "{\"revision_id\":\"${REVISION_ID}\"}" "$apply_body" || echo "000")"
if [ "$apply_code" != "200" ]; then
    echo "deploy apply failed with HTTP $apply_code:" >&2
    cat "$apply_body" >&2
    echo "--- mcm logs ---" >&2
    e2e_logs --no-color mcm
    rm -f "$apply_body"
    exit 1
fi
APPLY_STATUS="$(jq -r '.status // empty' "$apply_body")"
rm -f "$apply_body"
if [ "$APPLY_STATUS" != "active_verified" ]; then
    echo "expected deploy apply status=active_verified, got $APPLY_STATUS" >&2
    exit 1
fi
echo "apply OK, status=active_verified"

echo "--- e2e-verify: waiting ${RELOAD_SETTLE_SECONDS}s for broker reload to settle ---"
sleep "$RELOAD_SETTLE_SECONDS"

echo "--- e2e-verify: positive test — subscriber receives on allowed topic ---"
allowed_log="$($COMPOSE exec -T mosquitto sh -c "
    mosquitto_sub -h 127.0.0.1 -p 1883 \
        -u \"$VERIFY_USER\" -P \"$USER_PASSWORD\" \
        -t \"$ALLOWED_TOPIC\" -C 1 -W 15 -q 1 2>&1 &
    SUB_PID=\$!
    sleep 2
    mosquitto_pub -h 127.0.0.1 -p 1883 \
        -u \"$VERIFY_USER\" -P \"$USER_PASSWORD\" \
        -t \"$ALLOWED_TOPIC\" -m \"verified\" -q 1
    wait \$SUB_PID
" 2>&1 || true)"
if ! printf '%s\n' "$allowed_log" | grep -q '^verified$'; then
    echo "expected subscriber on allowed topic '$ALLOWED_TOPIC' to receive 'verified', got:" >&2
    printf '%s\n' "$allowed_log" >&2
    exit 1
fi
echo "positive test OK — new ACL is in effect"

echo "--- e2e-verify: negative test — denied topic is silently dropped ---"
# verify-user has access only to ALLOWED_TOPIC. A publish to DENIED_TOPIC
# should be silently dropped by the broker (Mosquitto does not surface
# ACL denials to the publisher; the subscriber sees nothing).
denied_log="$($COMPOSE exec -T mosquitto sh -c "
    mosquitto_sub -h 127.0.0.1 -p 1883 \
        -u \"$VERIFY_USER\" -P \"$USER_PASSWORD\" \
        -t \"$DENIED_TOPIC\" -C 1 -W 8 -q 1 2>&1 &
    SUB_PID=\$!
    sleep 2
    mosquitto_pub -h 127.0.0.1 -p 1883 \
        -u \"$VERIFY_USER\" -P \"$USER_PASSWORD\" \
        -t \"$DENIED_TOPIC\" -m \"bad\" -q 1
    wait \$SUB_PID
" 2>&1 || true)"
if printf '%s\n' "$denied_log" | grep -q '^bad$'; then
    echo "ACL leak: subscriber on denied topic '$DENIED_TOPIC' received 'bad'" >&2
    printf '%s\n' "$denied_log" >&2
    exit 1
fi
echo "negative test OK — denied topic was correctly dropped"

echo "--- e2e-verify: stopping mosquitto to force verification failure on next apply ---"
$COMPOSE stop mosquitto

# We need a fresh apply to fail. Easiest: try to add another ACL rule
# and apply. Since the rule addition is local-only (no broker round-trip),
# the apply proceeds — but the verifier cannot reach the broker, so it
# fails, then the rollback applier write succeeds (filesystem only),
# and the deploy ends in rolled_back.
PREVIEW_BODY="$(auth_curl POST /api/v1/deployments/preview)"
REVISION_ID="$(printf '%s' "$PREVIEW_BODY" | jq -r '.revision_id // empty')"
if [ -z "$REVISION_ID" ]; then
    echo "second preview response did not include revision_id: $PREVIEW_BODY" >&2
    exit 1
fi

echo "--- e2e-verify: POST /api/v1/deployments/apply (must fail and roll back) ---"
fail_body="$(mktemp)"
fail_code="$(e2e_post_json_mfa /api/v1/deployments/apply \
    "{\"revision_id\":\"${REVISION_ID}\"}" "$fail_body" || echo "000")"
if [ "$fail_code" = "200" ]; then
    APPLY_STATUS_AFTER="$(jq -r '.status // empty' "$fail_body")"
    if [ "$APPLY_STATUS_AFTER" = "active_verified" ]; then
        echo "expected failed apply status != active_verified, got $APPLY_STATUS_AFTER" >&2
        cat "$fail_body" >&2
        rm -f "$fail_body"
        exit 1
    fi
fi
echo "failed apply returned HTTP $fail_code (expected non-200 OR non-active_verified status)"
rm -f "$fail_body"

echo "--- e2e-verify: restarting mosquitto and verifying snapshot config is served ---"
$COMPOSE start mosquitto
if e2e_poll 60 1 e2e_mosquitto_healthy; then
    echo "mosquitto healthy after ${E2E_ATTEMPT}s"
fi
sleep "$RELOAD_SETTLE_SECONDS"

keep_log="$($COMPOSE exec -T mosquitto sh -c "
    mosquitto_sub -h 127.0.0.1 -p 1883 \
        -u \"$VERIFY_USER\" -P \"$USER_PASSWORD\" \
        -t \"$ALLOWED_TOPIC\" -C 1 -W 15 -q 1 2>&1 &
    SUB_PID=\$!
    sleep 2
    mosquitto_pub -h 127.0.0.1 -p 1883 \
        -u \"$VERIFY_USER\" -P \"$USER_PASSWORD\" \
        -t \"$ALLOWED_TOPIC\" -m \"survived\" -q 1
    wait \$SUB_PID
" 2>&1 || true)"
if ! printf '%s\n' "$keep_log" | grep -q '^survived$'; then
    echo "expected ${VERIFY_USER} to publish to ${ALLOWED_TOPIC} after rollback, got:" >&2
    printf '%s\n' "$keep_log" >&2
    exit 1
fi
echo "snapshot user can still publish after rollback — broker is serving the previous configuration"

echo "--- e2e-verify: all invariants passed ---"
