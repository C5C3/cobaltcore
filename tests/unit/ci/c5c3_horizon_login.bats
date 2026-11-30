#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/full-controlplane-keystone/horizon-login.sh, the
# dashboard login of the full-chain suite and the link that moves the
# dashboard to cache sessions:
#   - horizon_login_round_trip starts its client pod with the image, the base
#     URL, the session backend and the namespace, and sends it a Python
#     program over stdin
#   - a failed client pod ends the step
#   - horizon_cache_sessions_link patches the ControlPlane, waits for the
#     child, its rollout and its old pods, checks the new settings, and logs
#     in again with cache sessions
#   - it fails when the child never settles, when old pods keep terminating,
#     and for each settings line that is missing
#
# The script is sourced the way the step 1 script of chainsaw-test.yaml does
# it, after the variables it reads are set, with a kubectl fake that answers
# for a dashboard on cache sessions. The fake of kubectl run saves its stdin.
# date moves on by 10 s per reading and sleep returns at once, so a wait that
# goes wrong ends after a few polls. The tests need python3.
#
# Not covered: the login itself. The program the client pod gets is
# byte-compiled, not run against a dashboard.
#
# Usage: bin/bats tests/unit/ci/c5c3_horizon_login.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

# horizon_login_round_trip reads it, and only the link sets it.
unset HORIZON_SESSION_BACKEND

LIB="$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone/horizon-login.sh"
HORIZON=controlplane-keystone-horizon
PASSWORD=s3cr3t
LOGIN_OK="OK: Horizon authenticated against Keystone, served a logged-in page, and its cookies fit a browser"
SETTINGS='SESSION_ENGINE = "django.contrib.sessions.backends.cache"
SESSION_CACHE_ALIAS = "sessions"
"KEY_PREFIX": "horizon-sessions-e7c8fa627bdb"'

setup() {
  require_tool python3
  stub_clock 10
  stub_on sleep '*'
  stub_on kubectl 'get secret controlplane-keystone-keystone-admin-credentials -n openstack -o jsonpath={.data.password}' \
    --out-raw "$(printf '%s' "$PASSWORD" | base64)"
  stub_on kubectl 'run cp-horizon-login *' --exec '
IFS= read -r -d "" program || true
printf "%s" "$program" >"$STUB_DIR/state/program.py"'
}

# settled_dashboard
# The answers of a dashboard that runs on cache sessions without an old pod.
# The backslashes keep the brackets, the question mark and the star of a
# jsonpath as they are in the pattern of a rule.
settled_dashboard() {
  stub_on kubectl 'patch controlplane controlplane-keystone -n openstack *'
  stub_on kubectl "get horizon $HORIZON -n openstack -o jsonpath={.spec.session.backend}|{.metadata.generation}|{.status.observedGeneration}|{.status.conditions\[\?(@.type=='Ready')\].status}" \
    --out 'Cache|4|4|True'
  stub_on kubectl "rollout status deploy/$HORIZON -n openstack --timeout=*"
  stub_on kubectl "get pods -n openstack -l app.kubernetes.io/instance=$HORIZON -o jsonpath={.items\[\*\].metadata.deletionTimestamp}"
  stub_on kubectl "get deploy $HORIZON -n openstack -o jsonpath={.spec.template.spec.volumes\[\?(@.name==\"config\")\].configMap.name}" \
    --out-raw horizon-config-new
  stub_on kubectl 'get cm horizon-config-new -n openstack -o jsonpath={.data.local_settings\\.py}' --out "$SETTINGS"
}

# run_step <function>
# Sources the file the way the step 1 script of chainsaw-test.yaml does,
# calls the function, and prints a line when the step goes on after it.
run_step() {
  run --separate-stderr with_stubs bash -c "set -euo pipefail

CP_NS=openstack
CP_NAME=controlplane-keystone
KEYSTONE_CR=\"\${CP_NAME}-keystone\"
HORIZON_CR=\"\${CP_NAME}-horizon\"
LOGIN_CLIENT_IMAGE=ghcr.io/c5c3/keystone:2026.1
. '$LIB'
$1
echo 'the step goes on'"
}

# login_pod <session backend>
# The kubectl call that starts the client pod, as calls.log holds it.
login_pod() {
  echo "kubectl run cp-horizon-login --image=ghcr.io/c5c3/keystone:2026.1 --rm -i --restart=Never" \
    "-n openstack --env HORIZON_BASE=http://$HORIZON.openstack.svc:8080" \
    "--env OS_PASSWORD=$PASSWORD --env HORIZON_SESSION_BACKEND=$1 --command -- python3 -"
}

@test "the login hands image, base URL, backend and namespace to its client pod" {
  run_step horizon_login_round_trip
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "the login says what it does and that it worked" \
    "== Horizon login POST with SignedCookies sessions (expect 302 + sessionid) ==
$LOGIN_OK
the step goes on" "$output"
  assert_eq "it starts the client pod" "$(login_pod SignedCookies)" \
    "$(stub_calls_matching '^kubectl run ')"
}

@test "the program the client pod reads from stdin byte-compiles" {
  run_step horizon_login_round_trip
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "the login reports success" "$LOGIN_OK" "${lines[1]}"
  local program="$STUB_DIR/state/program.py"
  assert_eq "the program starts with its first import" "import http.client" \
    "$(sed -n 1p "$program")"
  assert_file_contains_fixed "it holds its last check" "$program" \
    'print("OK: logged-in page %s served (HTTP 200)'
  run python3 -m py_compile "$program"
  assert_success
}

@test "a failed client pod fails the step" {
  stub_on kubectl 'run cp-horizon-login *' --rc 1 --err 'the stub refuses the login'
  run_step horizon_login_round_trip
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "the login reports no success, and the step ends there" \
    "== Horizon login POST with SignedCookies sessions (expect 302 + sessionid) ==" "$output"
  assert_eq "the error of the client pod reaches stderr" "the stub refuses the login" "$stderr"
}

@test "the cache sessions link patches, waits and logs in again with Cache" {
  settled_dashboard
  # First the child lacks the block, then it is not Ready. The old pod needs a
  # second look too.
  stub_on kubectl "get horizon $HORIZON *" --out 'Cache|4|4|False' --times 1
  stub_on kubectl "get horizon $HORIZON *" --out '|3|3|True' --times 1
  stub_on kubectl 'get pods *deletionTimestamp}' --out-raw '2026-01-01T00:00:00Z' --times 1
  run_step horizon_cache_sessions_link
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "the link reports the ConfigMap, then the login with cache sessions" \
    "== Link 8f: switch the dashboard to cache sessions ==
OK: $HORIZON runs cache sessions from horizon-config-new
== Horizon login POST with Cache sessions (expect 302 + sessionid) ==
$LOGIN_OK
the step goes on" "$output"
  # The rollout gets what is left of the 300 s: the two polls before it and
  # its own two readings cost 10 s each.
  assert_eq "it patches, polls, waits for the rollout and the old pod, then logs in" \
    "kubectl patch controlplane controlplane-keystone -n openstack --type merge -p {\"spec\":{\"services\":{\"horizon\":{\"session\":{\"backend\":\"Cache\"}}}}}
sleep 5
sleep 5
kubectl rollout status deploy/$HORIZON -n openstack --timeout=260s
sleep 2
$(login_pod Cache)" "$(stub_calls_matching '^(kubectl (patch|rollout|run)|sleep) ')"
}

@test "the cache sessions link fails when the child never settles" {
  settled_dashboard
  stub_clock 301
  stub_on kubectl "get horizon $HORIZON *" --out 'Cache|5|4|True'
  run_step horizon_cache_sessions_link
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "the link prints what it read last" \
    "== Link 8f: switch the dashboard to cache sessions ==
FAIL: Horizon $HORIZON did not settle on cache sessions within 300s (backend|generation|observedGeneration|Ready: Cache|5|4|True)" \
    "$output"
  assert_eq "it waits for no rollout and logs in nowhere" "" \
    "$(stub_calls_matching '^kubectl (rollout|run) ')"
}

@test "the cache sessions link fails while old pods are still terminating" {
  settled_dashboard
  stub_clock 301
  stub_on kubectl 'get pods *deletionTimestamp}' --out-raw '2026-01-01T00:00:00Z'
  run_step horizon_cache_sessions_link
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "the link names the dashboard and the time it waited" \
    "== Link 8f: switch the dashboard to cache sessions ==
FAIL: pods of $HORIZON still terminating after 300s" "$output"
  assert_eq "a rollout that starts after the deadline still gets one second, and no login follows" \
    "kubectl rollout status deploy/$HORIZON -n openstack --timeout=1s" \
    "$(stub_calls_matching '^kubectl (rollout|run) ')"
}

# check_missing_setting <name>
# The settings without the line that holds <name> fail the link.
check_missing_setting() {
  settled_dashboard
  stub_on kubectl 'get cm horizon-config-new *' --out "$(grep -vF "$1" <<<"$SETTINGS")"
  run_step horizon_cache_sessions_link
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "the link names the ConfigMap and the missing line" \
    "== Link 8f: switch the dashboard to cache sessions ==
FAIL: horizon-config-new does not carry the cache session setting $(grep -F "$1" <<<"$SETTINGS")" \
    "$output"
  assert_eq "it logs in nowhere" "" "$(stub_calls_matching '^kubectl run ')"
}
for setting in SESSION_ENGINE SESSION_CACHE_ALIAS KEY_PREFIX; do
  bats_test_function --description "the cache sessions link fails without the $setting line" -- \
    check_missing_setting "$setting"
done
