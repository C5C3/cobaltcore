#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the helpers of the Fernet rotation outage suite
# (tests/e2e-chaos/fernet-rotation-operator-outage/probe-lib.sh) against a
# stub kubectl:
#   - the token check on every API pod, with the token on stdin
#   - the wait for the key set in every API pod, and the order of the keys
#   - the states of the staging Secret and the hash of a Secret
#   - the count of the FernetKeysRotated events
#   - the rotation Job
#
# An exec into an API pod answers without running its Python program. The
# sleep stub returns at once, and each read of the clock moves it on by one
# second. Issuing a token and the helpers that store the token and the state
# of the suite are left out. Needs jq and sha256sum.
#
# Usage: bin/bats tests/unit/ci/chaos_fernet_rotation_lib.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LIB="$PROJECT_ROOT/tests/e2e-chaos/fernet-rotation-operator-outage/probe-lib.sh"
PROD_SECRET=keystone-chaos-fernet-fernet-keys
STAGING_SECRET=keystone-chaos-fernet-fernet-keys-rotation

# The SHA-256 of {"0":"bnVsbA==","1":"b25l"}, two keys in their order.
SORTED_HASH=a6c3026694f8083395d8f5fcb6b3d9411fd6a3d96743e72d75bdbdee2facf4a7

setup() {
  require_tool jq sha256sum
  stub_on sleep '*'
  stub_clock 1
  # The selector leaves out the pods of the rotation Job.
  stub_on kubectl 'get pods -n openstack -l app.kubernetes.io/name=keystone,app.kubernetes.io/instance=keystone-chaos-fernet,pod-template-hash -o *' \
    --out "api-a
api-b
api-c"
}

# run_lib <shell code>
# Runs the code with the library sourced under set -euo pipefail, the way the
# scripts of the suite source it.
run_lib() {
  run --separate-stderr with_stubs env NAMESPACE=openstack bash -c "set -euo pipefail; . '$LIB'; $1"
}

# answer_validate <pod> <HTTP code>
# Lets the token check in the pod print the code and keep its stdin in
# $STUB_DIR/state/stdin-<pod>, in brackets. $( ) would drop a newline at its
# end, which no HTTP header may hold.
answer_validate() {
  stub_on kubectl "exec -i -n openstack $1 -- python3 -c *" --exec "
{ printf '['; cat; printf ']'; } >\"\$STUB_DIR/state/stdin-$1\"
printf '%s' '$2'"
}

# --- (a) validate_everywhere ---
@test "validate_everywhere passes on 200 from every API pod" {
  local pod
  for pod in api-a api-b api-c; do answer_validate "$pod" 200; done
  run_lib 'validate_everywhere gAAAAB-token T1'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints one line per pod" \
    "OK: T1 answers 200 on api-a
OK: T1 answers 200 on api-b
OK: T1 answers 200 on api-c" "$output"
  for pod in api-a api-b api-c; do
    soft assert_eq "$pod reads the token alone from stdin" "[gAAAAB-token]" "$(cat "$STUB_DIR/state/stdin-$pod")"
  done
  assert_not_contains "no argument holds the token" "$(stub_calls)" gAAAAB-token
}

@test "validate_everywhere returns 1 at the first pod that refuses the token" {
  answer_validate api-a 200
  answer_validate api-b 404
  answer_validate api-c 200
  run_lib 'validate_everywhere gAAAAB-token T1'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the code and the pod" \
    "OK: T1 answers 200 on api-a
FAIL: T1 answers HTTP 404 on api-b, want 200" "$output"
  assert_eq "the refusing pod reads the token alone from stdin" "[gAAAAB-token]" "$(cat "$STUB_DIR/state/stdin-api-b")"
  assert_not_contains "no argument holds the token" "$(stub_calls)" gAAAAB-token
  assert_eq "it asks no pod after that one" \
    "api-a
api-b" "$(stub_calls_matching '^kubectl exec ' | cut -d' ' -f6)"
}

# --- (b) the projected keys ---
@test "wait_projection polls until every API pod projects the production keys" {
  stub_on kubectl "get secret $PROD_SECRET -n openstack -o json" --out '{"data": {"3": "", "4": "", "0": ""}}'
  stub_on kubectl 'exec -n openstack api-? -- python3 -c *' --out '0 3 4'
  stub_on kubectl 'exec -n openstack api-b -- python3 -c *' --out '0 2 3' --times 1
  run_lib 'wait_projection 120'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it names the keys" "OK: every API pod projects the keys [0 3 4]" "$output"
  assert_eq "it waited once, for the pod that lagged behind" 2 "$(stub_calls sleep)"
}

@test "wait_projection with limit 0 returns 1 and names the pods that lag behind" {
  stub_on kubectl "get secret $PROD_SECRET -n openstack -o json" --out '{"data": {"3": "", "4": "", "0": ""}}'
  stub_on kubectl 'exec -n openstack api-a -- python3 -c *' --out '0 3 4'
  stub_on kubectl 'exec -n openstack api-b -- python3 -c *' --out '0 2 3'
  stub_on kubectl 'exec -n openstack api-c -- python3 -c *' --rc 1 --err 'the stub refuses the exec'
  run_lib 'wait_projection 0'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the keys and the two pods" \
    "FAIL: after 0s these API pods do not project the keys [0 3 4]: api-b api-c" "$output"
  assert_eq "it does not wait" "" "$(stub_calls sleep)"
}

@test "prod_keys sorts the key indices numerically" {
  stub_on kubectl "get secret $PROD_SECRET -n openstack -o json" --out '{"data": {"10": "", "9": "", "0": ""}}'
  run_lib prod_keys
  assert_eq "it returns 0" 0 "$status"
  assert_eq "10 comes after 9" "0 9 10" "$output"
}

# --- (c) staging_state ---
@test "staging_state prints absent for a Secret that does not exist" {
  stub_on kubectl "get secret $STAGING_SECRET -n openstack -o json" \
    --rc 1 --err 'Error from server (NotFound): the stub has no such Secret'
  run_lib staging_state
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints absent" absent "$output"
}

@test "staging_state prints empty for neither data nor the completion annotation" {
  stub_on kubectl "get secret $STAGING_SECRET -n openstack -o json" --out '{"metadata": {}, "data": {}}'
  run_lib staging_state
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints empty" empty "$output"
}

@test "staging_state prints staged and the hash of the sorted data for data with the annotation" {
  stub_on kubectl "get secret $STAGING_SECRET -n openstack -o json" --out '{
    "metadata": {"annotations": {"cobaltcore.c5c3.io/rotation-completed-at": "2026-10-16T04:00:00Z"}},
    "data": {"1": "b25l", "0": "bnVsbA=="}}'
  run_lib staging_state
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the hash" "staged:$SORTED_HASH" "$output"
}

@test "staging_state prints partial for data without the annotation" {
  stub_on kubectl "get secret $STAGING_SECRET -n openstack -o json" \
    --out '{"metadata": {"annotations": {"other": ""}}, "data": {"0": "bnVsbA=="}}'
  run_lib staging_state
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints partial" partial "$output"
}

@test "staging_state prints partial for the annotation without data" {
  stub_on kubectl "get secret $STAGING_SECRET -n openstack -o json" \
    --out '{"metadata": {"annotations": {"cobaltcore.c5c3.io/rotation-completed-at": "2026-10-16T04:00:00Z"}}}'
  run_lib staging_state
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints partial" partial "$output"
}

@test "staging_state returns 1 on a read error other than NotFound" {
  stub_on kubectl "get secret $STAGING_SECRET -n openstack -o json" \
    --rc 1 --err 'Error from server (Forbidden): the stub refuses the read'
  run_lib staging_state
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it passes the error on, on stderr" \
    "FAIL: reading Secret $STAGING_SECRET failed: Error from server (Forbidden): the stub refuses the read" \
    "$stderr"
  assert_eq "it prints no state" "" "$output"
}

# --- (d) data_hash ---
@test "data_hash returns 1 on a Secret without data" {
  stub_on kubectl 'get secret bare -n openstack -o json' --out '{"metadata": {"name": "bare"}}'
  run_lib 'data_hash bare'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the Secret on stderr" "FAIL: Secret bare holds no data" "$stderr"
  assert_eq "it prints no hash" "" "$output"
}

@test "data_hash ignores the order of the keys" {
  stub_on kubectl 'get secret ascending -n openstack -o json' --out '{"data": {"0": "bnVsbA==", "1": "b25l"}}'
  stub_on kubectl 'get secret descending -n openstack -o json' --out '{"data": {"1": "b25l", "0": "bnVsbA=="}}'
  run_lib 'data_hash ascending; data_hash descending'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "both orders have the hash of the sorted data" "$SORTED_HASH
$SORTED_HASH" "$output"
}

# --- (e) rotated_count ---
@test "rotated_count sums the event counts, with 1 for an event without a count" {
  stub_on kubectl 'get keystone keystone-chaos-fernet -n openstack -o jsonpath={.metadata.uid}' --out-raw 0d9c-uid
  stub_on kubectl 'get events -n openstack --field-selector involvedObject.uid=0d9c-uid,reason=FernetKeysRotated -o json' \
    --out '{"items": [{"count": 3}, {"count": null}, {}, {"count": 4}]}'
  run_lib rotated_count
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the sum" 9 "$output"
}

@test "rotated_count prints 0 without an event" {
  stub_on kubectl 'get keystone keystone-chaos-fernet -n openstack -o jsonpath={.metadata.uid}' --out-raw 0d9c-uid
  stub_on kubectl 'get events -n openstack --field-selector involvedObject.uid=0d9c-uid,reason=FernetKeysRotated -o json' \
    --out '{"items": []}'
  run_lib rotated_count
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints 0" 0 "$output"
}

# --- (f) run_rotation ---
@test "run_rotation deletes the old Job, creates one from the CronJob and waits for it" {
  stub_on kubectl '*'
  run_lib 'run_rotation rotate-1'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it reports the Job" "OK: rotation Job rotate-1 completed" "$output"
  assert_eq "it makes the three calls in this order" \
    "delete job rotate-1 -n openstack --ignore-not-found
create job rotate-1 -n openstack --from=cronjob/keystone-chaos-fernet-fernet-rotate
wait --for=condition=complete job/rotate-1 -n openstack --timeout=120s" "$(stub_calls kubectl)"
}

@test "run_rotation returns 1 with the logs of the Job when the wait fails" {
  stub_on kubectl '*'
  stub_on kubectl 'wait *' --rc 1 --err 'the stub ends the wait'
  stub_on kubectl 'logs -n openstack job/rotate-1 --all-containers --tail=60' --out 'the log of the Job'
  run_lib 'run_rotation rotate-1'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the Job, then prints its log" \
    "FAIL: rotation Job rotate-1 did not complete within 120s
the log of the Job" "$output"
}
