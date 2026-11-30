#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-autoscaling/keystone-hpa.sh, which names the HPA of the
# autoscaling suite's Keystone child and its scale target, and deletes the
# Job pods that hold up a scale-in:
#   - hpa and deploy print one name each, deploy after a second call for the
#     scale target of the HPA the first one named
#   - drop-job-pods deletes only Succeeded pods of the child that carry a
#     job-name label, and prints nothing
#   - a missing or unknown subcommand exits 2 and calls nothing
#   - a failed kubectl ends each subcommand with its exit status
#   - an empty answer is passed on with exit status 0
#
# kubectl is a fake. Whether the API server selects the right HPA and pods is
# left to the suite.
#
# Usage: bin/bats tests/unit/ci/autoscaling_keystone_hpa.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e-autoscaling/keystone-hpa.sh"
GET_HPA='get hpa -n openstack -l app.kubernetes.io/instance=cp-autoscaling-keystone -o jsonpath={.items[0].metadata.name}'
GET_TARGET='get hpa keystone-scaler -n openstack -o jsonpath={.spec.scaleTargetRef.name}'
DELETE_PODS='delete pods -n openstack --ignore-not-found --field-selector=status.phase==Succeeded -l app.kubernetes.io/name=keystone,app.kubernetes.io/instance=cp-autoscaling-keystone,job-name'

# run_script [<subcommand>]
run_script() {
  run --separate-stderr with_stubs bash "$SCRIPT" "$@"
}

@test "hpa prints the name of the HPA with one call" {
  stub_on kubectl 'get hpa -n openstack -l *' --out-raw keystone-scaler
  run_script hpa
  assert_eq "hpa exits 0" 0 "$status"
  assert_eq "it prints the name" keystone-scaler "$output"
  assert_eq "it makes one call" "$GET_HPA" "$(stub_calls kubectl)"
}

@test "deploy prints the scale target of that HPA with a second call" {
  stub_on kubectl 'get hpa -n openstack -l *' --out-raw keystone-scaler
  stub_on kubectl "$GET_TARGET" --out-raw keystone-api
  run_script deploy
  assert_eq "deploy exits 0" 0 "$status"
  assert_eq "it prints the Deployment alone" keystone-api "$output"
  assert_eq "it reads the HPA's name, then its scale target" "$GET_HPA
$GET_TARGET" "$(stub_calls kubectl)"
}

@test "drop-job-pods deletes the Succeeded Job pods and prints nothing" {
  stub_on kubectl "$DELETE_PODS" --out 'pod "keystone-trust-flush-1" deleted'
  run_script drop-job-pods
  assert_eq "drop-job-pods exits 0" 0 "$status"
  assert_eq "it makes the one delete call" "$DELETE_PODS" "$(stub_calls kubectl)"
  assert_eq "it prints nothing, not even what kubectl says" "" "$output$stderr"
}

check_usage() {
  stub_on kubectl '*'
  run_script "$@"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "the usage goes to stderr" "usage: $SCRIPT hpa|deploy|drop-job-pods" "$stderr"
  assert_eq "nothing goes to stdout" "" "$output"
  assert_eq "kubectl is not called" "" "$(stub_calls kubectl)"
}
bats_test_function --description "no subcommand exits 2 without a call" -- check_usage
bats_test_function --description "an unknown subcommand exits 2 without a call" -- check_usage scale

check_failed_kubectl() {
  stub_on kubectl '*' --rc 3 --err 'Error from server: the fake refuses the call'
  run_script "$1"
  assert_eq "$1 exits with the status of kubectl" 3 "$status"
  assert_eq "kubectl's message reaches stderr" 'Error from server: the fake refuses the call' "$stderr"
  assert_eq "nothing goes to stdout" "" "$output"
  assert_eq "$1 makes no call after the failed one" 1 "$(stub_calls kubectl | grep -c .)"
}
for subcommand in hpa deploy drop-job-pods; do
  bats_test_function --description "a failed kubectl fails $subcommand after one call" -- \
    check_failed_kubectl "$subcommand"
done
unset subcommand

@test "a failed second call fails deploy" {
  stub_on kubectl 'get hpa -n openstack -l *' --out-raw keystone-scaler
  stub_on kubectl "$GET_TARGET" --rc 3 --err 'Error from server: the fake refuses the call'
  run_script deploy
  assert_eq "deploy exits with the status of kubectl" 3 "$status"
  assert_eq "kubectl's message reaches stderr" 'Error from server: the fake refuses the call' "$stderr"
  assert_eq "nothing goes to stdout" "" "$output"
}

# A kubectl that reports the missing first item of an empty list as an error
# is the failed call above. Here it answers with no name and exit status 0.
@test "hpa prints nothing and exits 0 when kubectl names no HPA for the label" {
  stub_on kubectl 'get hpa -n openstack -l *' --out-raw ''
  run_script hpa
  assert_eq "hpa exits 0" 0 "$status"
  assert_eq "it asked for the HPA" "$GET_HPA" "$(stub_calls kubectl)"
  assert_eq "it prints nothing" "" "$output$stderr"
}
