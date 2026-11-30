#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the helpers of the two NovaCompute chaos suites against a stub
# kubectl: the drain library
# tests/e2e-chaos/novacompute-drain-compute-kill/probe-lib.sh for a pool on
# one node, and the loss library
# tests/e2e-chaos/novacompute-node-loss/probe-lib.sh for a pool on two:
#   - the fields of a node entry and the count of the events of the pool
#   - the keys and fields each library writes or reads
#   - the pod that runs a script with the openstack client: its environment,
#     its result and the end of the wait
#
# A check of a function that both libraries define runs once per library. The
# kubectl rule of a run keeps the --overrides argument, and no openstack
# client runs. The sleep stub returns at once, and each read of the clock
# moves it on by one second. The helpers that list the pods of the pool and
# read its ServicesReady status are left out. Needs jq.
#
# Usage: bin/bats tests/unit/ci/chaos_novacompute_probe_libs.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DRAIN_LIB="$PROJECT_ROOT/tests/e2e-chaos/novacompute-drain-compute-kill/probe-lib.sh"
LOSS_LIB="$PROJECT_ROOT/tests/e2e-chaos/novacompute-node-loss/probe-lib.sh"

setup() {
  require_tool jq
}

# run_lib <drain|loss> <shell code>
# Runs the code with the library sourced under set -euo pipefail, the way the
# scripts of its suite source it.
run_lib() {
  local lib="$DRAIN_LIB"
  [ "$1" = drain ] || lib="$LOSS_LIB"
  run --separate-stderr with_stubs env NAMESPACE=openstack bash -c "set -euo pipefail; . '$lib'; $2"
}

# answer_probe <drain|loss>
# The nodes the ConfigMap of the suite names, and a pod client-probe that can
# be deleted, created and read. A test adds the phase of the pod.
answer_probe() {
  stub_on sleep '*'
  stub_clock 1
  stub_on kubectl "get configmap nova-$1-verify -n openstack -o jsonpath={.data.node}" --out-raw worker-1
  stub_on kubectl "get configmap nova-$1-verify -n openstack -o jsonpath={.data.victim}" --out-raw worker-1
  stub_on kubectl "get configmap nova-$1-verify -n openstack -o jsonpath={.data.survivor}" --out-raw worker-2
  stub_on kubectl 'delete pod client-probe *' --out 'the pod is deleted'
  stub_on kubectl 'logs client-probe -n openstack' --out 'the log of the probe'
  stub_on kubectl 'run client-probe *' --exec '
for arg in "$@"; do
  case "$arg" in
    --overrides=*) printf "%s" "${arg#--overrides=}" >"$STUB_DIR/state/overrides" ;;
  esac
done
echo "the pod is created"'
}

# --- (a) node_entry ---
# check_node_entry <drain|loss> <call> <entry>
check_node_entry() {
  stub_on kubectl "get novacompute nova-$1-pool -n openstack -o json" --out '{"status": {"nodes": [
    {"name": "worker-1", "phase": "Draining", "serviceStatus": "disabled", "serviceState": "up",
     "disabledReason": "drained", "instances": 1},
    {"name": "worker-2", "phase": "Active", "serviceStatus": "enabled", "serviceState": "down",
     "disabledReason": "lost", "instances": 0}]}}'
  run_lib "$1" "$2"
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the fields of that node" "$3" "$output"
}
bats_test_function --description "node_entry of the drain library prints four fields of the first node" -- \
  check_node_entry drain node_entry 'Draining|disabled|drained|1'
bats_test_function --description "node_entry of the loss library prints five fields of the named node" -- \
  check_node_entry loss 'node_entry worker-2' 'Active|enabled|down|lost|0'

# check_empty_node_entry <drain|loss> <call> <nodes> <entry>
check_empty_node_entry() {
  stub_on kubectl "get novacompute nova-$1-pool -n openstack -o json" --out "{\"status\": {$3}}"
  run_lib "$1" "entry=\"\$($2)\"; echo \"entry [\$entry]\""
  assert_eq "it returns 0" 0 "$status"
  assert_eq "no field has a value" "entry [$4]" "$output"
  assert_eq "it read the pool" "get novacompute nova-$1-pool -n openstack -o json" "$(stub_calls kubectl)"
}
bats_test_function --description "node_entry of the drain library prints four empty fields without a node" -- \
  check_empty_node_entry drain node_entry '' '|||'
bats_test_function --description "node_entry of the loss library prints five empty fields for an entry with a name alone" -- \
  check_empty_node_entry loss 'node_entry worker-2' '"nodes": [{"name": "worker-2"}]' '||||'
bats_test_function --description "node_entry of the loss library prints nothing without an entry of that name" -- \
  check_empty_node_entry loss 'node_entry worker-2' '"nodes": [{"name": "worker-1", "phase": "Active"}]' ''

check_node_entry_fails_with_kubectl() {
  stub_on kubectl "get novacompute nova-$1-pool -n openstack -o json" --rc 1 --err 'the stub refuses the read'
  run_lib "$1" 'entry="$(node_entry worker-1)"; echo "went on with [$entry]"'
  assert_eq "it returns the status of kubectl" 1 "$status"
  assert_eq "it passes the error of kubectl on" "the stub refuses the read" "$stderr"
  assert_eq "the caller does not go on" "" "$output"
}
for library in drain loss; do
  bats_test_function --description "node_entry of the $library library fails with kubectl under pipefail" -- \
    check_node_entry_fails_with_kubectl "$library"
done

# --- (b) event_count ---
check_event_count() {
  stub_on kubectl "get novacompute nova-$1-pool -n openstack -o jsonpath={.metadata.uid}" --out-raw 0d9c-uid
  stub_on kubectl 'get events -n openstack --field-selector involvedObject.uid=0d9c-uid,reason=ComputeServiceDisabled -o json' \
    --out '{"items": [{"count": 3}, {}, {"count": 4}]}'
  run_lib "$1" 'event_count ComputeServiceDisabled'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the sum, with 1 for the event without a count" 8 "$output"

  # The suites compare the result with 0.
  stub_on kubectl 'get events *' --out '{"items": []}'
  run_lib "$1" 'event_count ComputeServiceDisabled'
  assert_eq "it returns 0 without an event" 0 "$status"
  assert_eq "it prints 0 without an event" 0 "$output"
}
for library in drain loss; do
  bats_test_function --description "event_count of the $library library sums the counts of the pool's events" -- \
    check_event_count "$library"
done

# --- (c) the keys of each library ---
@test "verify_set of the drain library patches the ConfigMap" {
  stub_on kubectl 'patch *' --out 'the ConfigMap is patched'
  run_lib drain 'verify_set node worker-1; echo "stored"'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it hides the answer of kubectl" stored "$output"
  assert_eq "it merges the key and its value" \
    'patch configmap nova-drain-verify -n openstack --type=merge -p {"data":{"node":"worker-1"}}' \
    "$(stub_calls kubectl)"
}

# check_loss_read <function> <kubectl arguments>
check_loss_read() {
  stub_on kubectl '*' --out-raw 'the value'
  run_lib loss "$1"
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the value" "the value" "$output"
  assert_eq "it reads its key" "$2" "$(stub_calls kubectl)"
}
bats_test_function --description "victim_node of the loss library reads the key victim" -- \
  check_loss_read victim_node 'get configmap nova-loss-verify -n openstack -o jsonpath={.data.victim}'
bats_test_function --description "survivor_node of the loss library reads the key survivor" -- \
  check_loss_read survivor_node 'get configmap nova-loss-verify -n openstack -o jsonpath={.data.survivor}'

@test "node_names of the loss library prints the sorted names of the node entries" {
  stub_on kubectl 'get novacompute nova-loss-pool -n openstack -o json' \
    --out '{"status": {"nodes": [{"name": "worker-2"}, {"name": "worker-1"}]}}'
  run_lib loss node_names
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints both names" "worker-1 worker-2" "$output"
}

bats_test_function --description "services_message of the loss library reads the message of ServicesReady" -- \
  check_loss_read services_message \
  "get novacompute nova-loss-pool -n openstack -o jsonpath={.status.conditions[?(@.type=='ServicesReady')].message}"

# --- (d) a probe that succeeds ---
# check_probe_succeeds <drain|loss> <the variables that name the nodes>
check_probe_succeeds() {
  answer_probe "$1"
  stub_on kubectl 'get pod client-probe -n openstack *' --out-raw Succeeded
  stub_on kubectl 'get pod client-probe -n openstack *' --out-raw Running --times 1
  run_lib "$1" "os_probe client-probe 60 'openstack server list'"
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the log alone" "the log of the probe" "$output"
  assert_eq "it waited once for the pod to end" 3 "$(stub_calls sleep)"
  assert_eq "it deletes the pod before it runs it and after it read the log" \
    "kubectl delete pod client-probe -n openstack --ignore-not-found --wait=true
kubectl run client-probe -n openstack --image=ghcr.io/c5c3/tempest:2026.1 --restart=Never --override-type=strategic
kubectl logs client-probe -n openstack
kubectl delete pod client-probe -n openstack --ignore-not-found --wait=false" \
    "$(stub_calls_matching '^kubectl (delete|run|logs) ' | sed 's/ --overrides=.*//')"
  assert_contains "the pod runs the script" "$(stub_calls kubectl)" \
    ' --command -- /bin/bash -c openstack server list'
  assert_eq "the environment names the nodes and the admin, whose password stays in its Secret" \
    "client-probe
$2
OS_AUTH_URL=http://keystone-nova-$1.openstack.svc.cluster.local:5000/v3
OS_IDENTITY_API_VERSION=3
OS_USERNAME=admin
OS_USER_DOMAIN_NAME=Default
OS_PROJECT_NAME=admin
OS_PROJECT_DOMAIN_NAME=Default
OS_PASSWORD from keystone-admin/password" \
    "$(jq -r '.spec.containers[0] | .name, (.env[] |
      if .value then "\(.name)=\(.value)"
      else "\(.name) from \(.valueFrom.secretKeyRef | "\(.name)/\(.key)")" end)' \
      "$STUB_DIR/state/overrides")"
}
bats_test_function --description "os_probe of the drain library returns 0 for a Succeeded pod it ran with NODE" -- \
  check_probe_succeeds drain 'NODE=worker-1'
bats_test_function --description "os_probe of the loss library returns 0 for a Succeeded pod it ran with VICTIM and SURVIVOR" -- \
  check_probe_succeeds loss 'VICTIM=worker-1
SURVIVOR=worker-2'

# --- (e) a probe that fails ---
check_probe_fails() {
  answer_probe "$1"
  stub_on kubectl 'get pod client-probe -n openstack *' --out-raw Failed
  run_lib "$1" "os_probe client-probe 60 'exit 1'"
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it prints the log" "the log of the probe" "$output"
  assert_eq "it deletes the pod before and after" \
    "kubectl delete pod client-probe -n openstack --ignore-not-found --wait=true
kubectl delete pod client-probe -n openstack --ignore-not-found --wait=false" \
    "$(stub_calls_matching '^kubectl delete ')"
}
for library in drain loss; do
  bats_test_function --description "os_probe of the $library library returns 1 for a Failed pod" -- \
    check_probe_fails "$library"
done

# --- (f) a probe that does not end ---
# check_probe_gives_up <drain|loss> <phase in the message>
check_probe_gives_up() {
  run_lib "$1" "os_probe client-probe 0 'sleep 60'"
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the phase, then prints the log" \
    "FAIL: probe client-probe did not end within 0s (phase $2)
the log of the probe" "$output"
  assert_eq "it does not wait" "" "$(stub_calls sleep)"
  assert_eq "it deletes the pod before and after" \
    "kubectl delete pod client-probe -n openstack --ignore-not-found --wait=true
kubectl delete pod client-probe -n openstack --ignore-not-found --wait=false" \
    "$(stub_calls_matching '^kubectl delete ')"
}

check_running_probe_gives_up() {
  answer_probe "$1"
  stub_on kubectl 'get pod client-probe -n openstack *' --out-raw Running
  check_probe_gives_up "$1" Running
}

check_unreadable_probe_gives_up() {
  answer_probe "$1"
  stub_on kubectl 'get pod client-probe -n openstack *' --rc 1 --err 'the stub refuses the read'
  check_probe_gives_up "$1" '<none>'
}
for library in drain loss; do
  bats_test_function --description "os_probe of the $library library gives up at limit 0 on a Running pod" -- \
    check_running_probe_gives_up "$library"
  bats_test_function --description "os_probe of the $library library gives up at limit 0 with phase <none> on a failed read" -- \
    check_unreadable_probe_gives_up "$library"
done
