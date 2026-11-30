#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the helpers of the metadata agent pod-kill suite
# (tests/e2e-chaos/neutron-metadata-agent-pod-kill/probe-lib.sh) against a
# stub kubectl:
#   - the values the boot step stored on its Job
#   - the probe pod: where and how it runs, its log and its last phase, also
#     when the pod never ends or cannot be read
#   - the name of the agent pod when the read fails
#   - the cleanup through the API, which needs the Nova CR and whose log
#     decides the result
#
# The kubectl rule of a run keeps the --overrides argument, and the sleep stub
# returns at once. Neither the probe script nor the openstack client runs.
# Needs jq.
#
# Usage: bin/bats tests/unit/ci/chaos_metadata_agent_pod_kill_lib.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LIB="$PROJECT_ROOT/tests/e2e-chaos/neutron-metadata-agent-pod-kill/probe-lib.sh"

# A chassis node, a boot Job whose annotation <key> reads "the <key>", and a
# pod that can be deleted and created. A test adds the phase and the log.
setup() {
  require_tool jq
  stub_on sleep '*'
  stub_on kubectl 'get nodes -l openstack.c5c3.io/chassis=true *' --out-raw worker-1
  stub_on kubectl 'get job nova-meta-chaos-boot -n openstack *' --exec '
key="${7##*/}"
printf "the %s" "${key%\}}"'
  stub_on kubectl 'delete pod *' --out 'the pod is deleted'
  stub_on kubectl 'run *' --exec '
for arg in "$@"; do
  case "$arg" in
    --overrides=*) printf "%s" "${arg#--overrides=}" >"$STUB_DIR/state/overrides" ;;
  esac
done
echo "the pod is created"'
}

# run_lib <shell code>
# Runs the code with the library sourced under set -euo pipefail, the way the
# scripts of the suite source it.
run_lib() {
  run --separate-stderr with_stubs env NAMESPACE=openstack bash -c "set -euo pipefail; . '$LIB'; $1"
}

# answer_cleanup <phase> <log>
# A Nova CR that exists, and a cleanup pod that reads Running once, then ends
# in the phase with the log.
answer_cleanup() {
  stub_on kubectl 'get nova nova-meta-chaos -n openstack'
  stub_on kubectl 'get secret keystone-admin -n openstack *' --out-raw cGFzc3dvcmQ=
  stub_on kubectl 'get pod nova-meta-chaos-openstack-cleanup -n openstack *' --out-raw "$1"
  stub_on kubectl 'get pod nova-meta-chaos-openstack-cleanup *' --out-raw Running --times 1
  stub_on kubectl 'logs -n openstack nova-meta-chaos-openstack-cleanup' --out "$2"
}

# --- (a) boot_value ---
@test "boot_value reads an annotation of the boot Job" {
  run_lib 'boot_value port-mac'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the value" "the port-mac" "$output"
  assert_eq "it escapes the dots of the annotation" \
    'get job nova-meta-chaos-boot -n openstack -o jsonpath={.metadata.annotations.chaos\.c5c3\.io/port-mac}' \
    "$(stub_calls kubectl)"
}

# --- (b) run_probe ---
@test "run_probe runs the script in a new pod and prints its log and phase" {
  stub_on kubectl 'get pod meta-probe -n openstack -o jsonpath={.status.phase}' --out-raw Succeeded
  stub_on kubectl 'get pod meta-probe *' --out-raw Running --times 1
  stub_on kubectl 'logs -n openstack meta-probe' --out 'the log of the probe'
  run_lib 'run_probe meta-probe probe.sh'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the log, then the last phase" \
    "the log of the probe
pod phase: Succeeded" "$output"
  assert_eq "it waited once for the pod to end" 2 "$(stub_calls sleep)"
  assert_eq "it deletes the pod before it runs it" \
    "kubectl delete pod meta-probe -n openstack --ignore-not-found --wait=true --timeout=60s
kubectl run meta-probe -n openstack --image=ghcr.io/c5c3/neutron:2026.1 --restart=Never
kubectl logs -n openstack meta-probe" \
    "$(stub_calls_matching '^kubectl (delete|run|logs) ' | sed 's/ --overrides=.*//')"
}

@test "run_probe stops waiting for a pod that failed" {
  stub_on kubectl 'get pod meta-probe -n openstack *' --out-raw Failed
  stub_on kubectl 'logs -n openstack meta-probe' --out 'the log of the probe'
  run_lib 'run_probe meta-probe probe.sh'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the log, then the phase" \
    "the log of the probe
pod phase: Failed" "$output"
  assert_eq "it does not wait" "" "$(stub_calls sleep)"
}

@test "run_probe sets the node, the command, the image and four variables in the overrides" {
  stub_on kubectl 'get pod meta-probe -n openstack -o jsonpath={.status.phase}' --out-raw Succeeded
  stub_on kubectl 'logs -n openstack meta-probe' --out 'the log of the probe'
  run_lib 'run_probe meta-probe probe.sh'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "the pod runs on the chassis node" worker-1 \
    "$(jq -r .spec.nodeName "$STUB_DIR/state/overrides")"
  assert_eq "the container is the one of the pod, with the neutron image and the script" \
    '["meta-probe","ghcr.io/c5c3/neutron:2026.1",["bash","/probe/probe.sh"]]' \
    "$(jq -c '.spec.containers[0] | [.name, .image, .command]' "$STUB_DIR/state/overrides")"
  assert_eq "each variable holds its value of the boot Job" \
    "PORT_MAC=the port-mac
PORT_IP=the port-ip
META_IP=the metadata-ip
SERVER_ID=the server-id" \
    "$(jq -r '.spec.containers[0].env[] | "\(.name)=\(.value)"' "$STUB_DIR/state/overrides")"
}

# --- (c) a pod without an end ---
@test "run_probe prints phase Running after 150 waits for a pod that never ends" {
  stub_on kubectl 'get pod meta-probe -n openstack *' --out-raw Running
  stub_on kubectl 'logs -n openstack meta-probe' --out 'the log so far'
  run_lib 'run_probe meta-probe probe.sh'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the log, then the last phase" \
    "the log so far
pod phase: Running" "$output"
  assert_eq "it waited 150 times for 2 seconds" "150 2" \
    "$(stub_calls sleep | LC_ALL=C sort | uniq -c | xargs)"
}

@test "run_probe prints phase <none> when the read fails" {
  # One round is enough here; the test above counts them.
  stub_on seq '1 150' --out 1
  stub_on kubectl 'get pod meta-probe -n openstack *' --rc 1 --err 'the stub refuses the read'
  stub_on kubectl 'logs -n openstack meta-probe' --rc 1 --err 'the stub has no log'
  run_lib 'run_probe meta-probe probe.sh'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the error of the log, then no phase" \
    "the stub has no log
pod phase: <none>" "$output"
  assert_eq "it hides the error of the read" "" "$stderr"
}

# --- (d) agent_pod ---
@test "agent_pod prints nothing and returns 0 when the read fails" {
  stub_on kubectl 'get pods *' --rc 1 --err 'the stub refuses the read'
  run_lib 'agent_pod; echo "went on"'
  assert_eq "the caller goes on" 0 "$status"
  assert_eq "agent_pod prints nothing before it" "went on" "$output"
  assert_eq "it hides the error" "" "$stderr"
  assert_eq "it asked for the running agent pod" \
    'get pods -n openstack -l app.kubernetes.io/instance=nova-meta-chaos-agent --field-selector=status.phase=Running -o jsonpath={.items[0].metadata.name}' \
    "$(stub_calls kubectl)"
}

# --- (e) openstack_cleanup without the Nova CR ---
@test "openstack_cleanup runs no pod once the Nova CR is gone" {
  stub_on kubectl 'get nova *' --rc 1 --err 'the stub has no such Nova'
  run_lib openstack_cleanup
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it says why it does nothing" \
    "the Nova CR is gone; nothing to delete through its API" "$output"
  assert_eq "it hides the error of the read" "" "$stderr"
  assert_eq "it makes no other call" "get nova nova-meta-chaos -n openstack" "$(stub_calls kubectl)"
}

# --- (f) the result of openstack_cleanup ---
@test "openstack_cleanup returns 0 on a log line that is exactly OPENSTACK-CLEAN-OK" {
  answer_cleanup Succeeded "the client has a warning
OPENSTACK-CLEAN-OK"
  run_lib openstack_cleanup
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the log" "the client has a warning
OPENSTACK-CLEAN-OK" "$output"
  assert_eq "it waited once for the pod to end" 2 "$(stub_calls sleep)"
  assert_eq "it deletes the pod before it runs it and after it read the log" \
    "kubectl delete pod nova-meta-chaos-openstack-cleanup -n openstack --ignore-not-found --wait=true --timeout=60s
kubectl run nova-meta-chaos-openstack-cleanup -n openstack --image=ghcr.io/c5c3/tempest:2026.1 --restart=Never
kubectl logs -n openstack nova-meta-chaos-openstack-cleanup
kubectl delete pod nova-meta-chaos-openstack-cleanup -n openstack --ignore-not-found --wait=false" \
    "$(stub_calls_matching '^kubectl (delete|run|logs) ' | sed 's/ --env .*//')"
}

@test "openstack_cleanup returns 1 on a log line that only holds OPENSTACK-CLEAN-OK" {
  answer_cleanup Failed "LEFT: 4f1c
no OPENSTACK-CLEAN-OK here"
  run_lib openstack_cleanup
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it prints the log" "LEFT: 4f1c
no OPENSTACK-CLEAN-OK here" "$output"
  assert_eq "it waited once for the pod to end" 2 "$(stub_calls sleep)"
}
