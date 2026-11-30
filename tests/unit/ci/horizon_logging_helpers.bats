#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/horizon/logging/logging-helpers.sh, the helpers with which
# the horizon/logging suite changes the dashboard's logging and reads its log:
#   - wait_config_flip sees the new ConfigMap, sets AFTER_CM and waits for the
#     rollout; it fails when the volume never flips, when the new settings
#     lack the marker, and when the rollout fails
#   - dashboard_pod picks the one pod of four that is Ready, not terminating
#     and mounts the ConfigMap, and prints nothing when no pod qualifies
#   - dashboard_get hands the pod and the path to kubectl exec
#   - horizon_logs passes its flags on and hides a failed kubectl logs
#
# Each test sources the file under set -euo pipefail, as the steps of
# chainsaw-test.yaml do, with a kubectl fake. date moves on by 40 s per
# reading, 20 s in the pass, and sleep returns at once, so the wait makes four
# polls at most. The tests need jq.
#
# Not covered: the Python that dashboard_get runs inside the pod.
#
# Usage: bin/bats tests/unit/ci/horizon_logging_helpers.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LIB="$PROJECT_ROOT/tests/e2e/horizon/logging/logging-helpers.sh"
READ_VOLUME='get deployment horizon-logging -n openstack -o jsonpath={.spec.template.spec.volumes[?(@.name=="config")].configMap.name}'
READ_PODS='get pods -n openstack -l app.kubernetes.io/instance=horizon-logging -o json'

# run_step <shell code>
# Sources the helpers as a step does, runs the code, and prints a line when
# the step goes on after it.
run_step() {
  run --separate-stderr with_stubs bash -c "set -euo pipefail; . '$LIB'
$1
echo 'the step goes on'"
}

# flipping_config
# The volume names config-old in the first read and config-new after it.
flipping_config() {
  stub_clock 40
  stub_on sleep '*'
  stub_on kubectl 'get deployment horizon-logging *' --out-raw config-new
  stub_on kubectl 'get deployment horizon-logging *' --out-raw config-old --times 1
  stub_on kubectl 'get configmap config-new -n openstack -o jsonpath={.data.local_settings\\.py}' \
    --out 'import os'$'\n''DEBUG = True'
  stub_on kubectl 'rollout status deployment/horizon-logging -n openstack --timeout=120s'
}

# pod <name> <ConfigMap> <Ready> [<metadata>]
# A scheduled dashboard pod as JSON; <metadata> is added to its metadata.
pod() {
  printf '{"metadata":{"name":"%s"%s},"spec":{"volumes":[{"name":"config","configMap":{"name":"%s"}}]},"status":{"conditions":[{"type":"PodScheduled","status":"True"},{"type":"Ready","status":"%s"}]}}' \
    "$1" "${4:-}" "$2" "$3"
}

# four_pods
# The pod list in which serving alone is Ready, not terminating and mounts
# config-new.
four_pods() {
  stub_on kubectl "$READ_PODS" --out "{\"items\":[
    $(pod terminating config-new True ',"deletionTimestamp":"2026-01-01T00:00:00Z"'),
    $(pod previous config-old True),
    $(pod starting config-new False),
    $(pod serving config-new True)]}"
}

setup() {
  require_tool jq
}

@test "wait_config_flip sees the new ConfigMap, sets AFTER_CM and waits for the rollout" {
  flipping_config
  stub_clock 20
  # A read that fails is no new ConfigMap.
  stub_on kubectl 'get deployment horizon-logging *' --rc 1 --times 1
  run_step "wait_config_flip config-old 'DEBUG = True'
echo \"AFTER_CM is \$AFTER_CM\""
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it names both ConfigMaps and the marker, and sets AFTER_CM" \
    "OK: config rolled from config-old to config-new, which contains DEBUG = True
AFTER_CM is config-new
the step goes on" "$output"
  assert_eq "it reads the volume until it flips, then the settings, then waits for the rollout" \
    "kubectl $READ_VOLUME
sleep 2
kubectl $READ_VOLUME
sleep 2
kubectl $READ_VOLUME
kubectl get configmap config-new -n openstack -o jsonpath={.data.local_settings\\.py}
kubectl rollout status deployment/horizon-logging -n openstack --timeout=120s" \
    "$(stub_calls_matching '^(kubectl|sleep) ')"
}

@test "wait_config_flip returns 1 when the volume never flips" {
  flipping_config
  stub_on kubectl 'get deployment horizon-logging *' --out-raw config-old
  run_step "wait_config_flip config-old 'DEBUG = True'"
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "it names the ConfigMap" \
    "FAIL: the config volume still names config-old after 90 s" "$output"
  assert_eq "it read the volume twice and nothing else" \
    "kubectl $READ_VOLUME
kubectl $READ_VOLUME" "$(stub_calls_matching '^kubectl ')"
}

@test "wait_config_flip returns 1 without a rollout when the settings lack the marker" {
  flipping_config
  run_step "wait_config_flip config-old 'DEBUG = False'"
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "it names the ConfigMap and the marker, and prints the settings" \
    "FAIL: local_settings.py of config-new does not contain DEBUG = False
import os
DEBUG = True" "$output"
  assert_eq "it waits for no rollout" "" "$(stub_calls_matching '^kubectl rollout ')"
}

@test "a failed rollout fails wait_config_flip" {
  flipping_config
  stub_on kubectl 'rollout status *' --rc 1 --err 'error: the stub times out'
  run_step "wait_config_flip config-old 'DEBUG = True'"
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "the step ends after the line about the ConfigMap" \
    "OK: config rolled from config-old to config-new, which contains DEBUG = True" "$output"
  assert_eq "the error of kubectl reaches stderr" "error: the stub times out" "$stderr"
}

@test "dashboard_pod picks the Ready pod that mounts the ConfigMap among four" {
  four_pods
  run_step 'dashboard_pod config-new'
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it prints the one pod that qualifies" "serving
the step goes on" "$output"
}

@test "dashboard_pod prints nothing when no pod mounts the ConfigMap" {
  four_pods
  run_step 'dashboard_pod config-other'
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it prints nothing" "the step goes on" "$output"
  assert_eq "it read the pods" "$READ_PODS" "$(stub_calls kubectl)"
}

@test "dashboard_get hands the pod and the path to kubectl exec" {
  stub_on kubectl 'exec *' --out 'Page not found'
  run_step 'dashboard_get serving /missing/'
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it prints the body" "Page not found
the step goes on" "$output"
  assert_eq "the call starts with the pod" \
    "exec -n openstack serving -c horizon -- python3 -c " "$(stub_calls kubectl | head -n 1)"
  assert_eq "the call ends with the path, after the Python" \
    " /missing/" "$(stub_calls kubectl | tail -n 1)"
}

@test "horizon_logs passes extra flags and returns 0 when kubectl logs fails" {
  stub_on kubectl 'logs *' --out 'the line before the failure' --err 'error: the stub lost the pod' --rc 1
  run_step 'horizon_logs --prefix --since=5m'
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it prints what kubectl printed, and the step goes on" \
    "the line before the failure
the step goes on" "$output"
  assert_eq "it hides the error of kubectl" "" "$stderr"
  assert_eq "it passes the flags on" \
    "logs -n openstack -l app.kubernetes.io/instance=horizon-logging --all-containers --tail=600 --prefix --since=5m" \
    "$(stub_calls kubectl)"
}
