#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/full-controlplane-keystone/extraconfig-edit.sh, the
# link of the full-chain suite that sets an extraConfig key on the live
# ControlPlane, follows it down to the file a Keystone pod mounts, and clears
# it again:
#   - a pass with its two patches and every stage in order
#   - a block that is already set, a child without a ConfigMap name and a
#     refused patch, each before anything else is patched
#   - a stage that never passes, a new ConfigMap without the line, and a
#     failed rollout
#
# The script is sourced the way the step 1 script of chainsaw-test.yaml does
# it, after CP_NS, CP_NAME and KEYSTONE_CR are set. The kubectl fake has three
# phases: before the edit, with the edit and after the revert. Each
# "patch controlplane" raises the phase, and most reads answer by it. The pass
# runs against a slow cluster, where each stage of each phase needs a second
# poll. date moves on by 50 s per reading and sleep returns at once, so a wait
# that goes wrong ends after a few polls. The tests need jq.
#
# Not covered: the Python that reads the mounted file inside the pod. The
# fake checks which pod and which line the call names.
#
# Usage: bin/bats tests/unit/ci/c5c3_extraconfig_edit.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LINK="$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone/extraconfig-edit.sh"
CHILD=controlplane-keystone-keystone
LINE='instance_format = controlplane-propagation'
# The last word of the template ConfigMap read. The backslashes keep the
# brackets and the question mark as they are in the pattern of a rule.
TEMPLATE_CM='jsonpath={.spec.template.spec.volumes\[\?(@.name=="config")\].configMap.name}'

SET_PATCH='patch controlplane controlplane-keystone -n openstack --type merge -p {"spec":{"services":{"keystone":{"extraConfig":{"DEFAULT":{"instance_format":"controlplane-propagation"}}}}}}'
CLEAR_PATCH='patch controlplane controlplane-keystone -n openstack --type merge -p {"spec":{"services":{"keystone":{"extraConfig":null}}}}'

# by_phase <pattern> <before the edit> <early> <with the edit> <early> <after the revert>
# A kubectl rule that prints the answer of the current phase. On a slow
# cluster, the first read in a phase gets the early answer in front of it.
by_phase() {
  stub_on kubectl "$1" --exec "$(printf 'answers=(%q %q %q %q %q)' "$2" "$3" "$4" "$5" "$6")"'
phase=0
[ ! -f "$STUB_DIR/state/phase" ] || read -r phase <"$STUB_DIR/state/phase"
answer=$((2 * phase))
if [ "$phase" -gt 0 ] && [ -f "$STUB_DIR/state/slow" ] && [ ! -f "$STUB_DIR/state/$phase $*" ]; then
  : >"$STUB_DIR/state/$phase $*"
  answer=$((answer - 1))
fi
printf "%s\n" "${answers[$answer]}"'
}

# plane <observedGeneration> <Ready> <reason>
# The ControlPlane without an extraConfig block, as JSON.
plane() {
  printf '{"spec":{"services":{"keystone":{}}},"status":{"observedGeneration":%s,"conditions":[{"type":"Ready","status":"%s","reason":"%s"}]}}' "$@"
}

# api_pod <name> <ConfigMap> <Ready> [<metadata>]
# A scheduled API pod that mounts the ConfigMap, as JSON; <metadata> is added
# to its metadata.
api_pod() {
  printf '{"metadata":{"name":"%s"%s},"spec":{"volumes":[{"name":"config","configMap":{"name":"%s"}}]},"status":{"conditions":[{"type":"PodScheduled","status":"True"},{"type":"Ready","status":"%s"}]}}' \
    "$1" "${4:-}" "$2" "$3"
}

setup() {
  require_tool jq
  stub_clock 50
  stub_on sleep '*'
  stub_on kubectl 'patch controlplane controlplane-keystone -n openstack *' --exec '
phase=0
[ ! -f "$STUB_DIR/state/phase" ] || read -r phase <"$STUB_DIR/state/phase"
echo "$((phase + 1))" >"$STUB_DIR/state/phase"'
  stub_on kubectl 'get controlplane controlplane-keystone -n openstack -o jsonpath={.metadata.generation}' --out-raw 7
  by_phase 'get controlplane controlplane-keystone -n openstack -o jsonpath={.status.observedGeneration}' \
    7 7 8 8 9
  by_phase 'get controlplane controlplane-keystone -n openstack -o json' \
    "$(plane 7 True AllReady)" \
    "$(plane 8 False KeystoneNotReady)" "$(plane 8 True AllReady)" \
    "$(plane 8 True AllReady)" "$(plane 9 True AllReady)"
  by_phase "get deployment $CHILD -n openstack -o $TEMPLATE_CM" \
    config-old config-old config-new config-new config-old
  by_phase "get keystone $CHILD -n openstack -o jsonpath={.spec.extraConfig.DEFAULT.instance_format}" \
    '' '' controlplane-propagation controlplane-propagation ''
  # An empty section is left over after the revert, which counts as no key.
  by_phase "get keystone $CHILD -n openstack -o json" '{}' \
    '{"metadata":{"generation":4},"status":{"observedGeneration":4,"conditions":[{"type":"Ready","status":"False"}]}}' \
    '{"metadata":{"generation":4},"status":{"observedGeneration":4,"conditions":[{"type":"Ready","status":"True"}]}}' \
    '{"spec":{"extraConfig":{"DEFAULT":{"instance_format":"controlplane-propagation"}}}}' \
    '{"spec":{"extraConfig":{"DEFAULT":{}}}}'
  stub_on kubectl 'get cm config-new -n openstack -o jsonpath={.data.keystone\\.conf}' \
    --out "[DEFAULT]"$'\n'"$LINE"
  stub_on kubectl "rollout status deployment/$CHILD -n openstack --timeout=*"
  # Only api-new is Ready, not terminating, and mounts the new ConfigMap.
  stub_on kubectl "get pods -n openstack -l app.kubernetes.io/instance=$CHILD,app.kubernetes.io/component=api -o json" \
    --out "{\"items\":[
      $(api_pod api-terminating config-new True ',"deletionTimestamp":"2026-01-01T00:00:00Z"'),
      $(api_pod api-old config-old True),
      $(api_pod api-starting config-new False),
      $(api_pod api-new config-new True)]}"
  stub_on kubectl "exec -n openstack api-new -c keystone -- python3 -c * $LINE"
}

# run_link
# Sources the link the way the step 1 script of chainsaw-test.yaml does.
run_link() {
  run --separate-stderr with_stubs bash -c "set -euo pipefail

CP_NS=openstack
CP_NAME=controlplane-keystone
KEYSTONE_CR=\"\${CP_NAME}-keystone\"
. '$LINK'"
}

@test "the edit reaches the child and comes back with two patches" {
  : >"$STUB_DIR/state/slow"
  run_link
  assert_eq "the link exits 0" 0 "$status"
  assert_eq "it reports each stage in order, and the round trip last" \
    "OK: the Keystone child mounts config-old at ControlPlane generation 7
OK: Link 7e ControlPlane observedGeneration 8 (ControlPlane observedGeneration '8')
OK: Link 7e child spec.extraConfig (child spec.extraConfig.DEFAULT.instance_format 'controlplane-propagation')
OK: Link 7e child Ready at its generation (child generation '4', observedGeneration '4', Ready 'True')
OK: Link 7e new ConfigMap (template ConfigMap 'config-new')
OK: Link 7e mounted config (pod api-new reads 'instance_format = controlplane-propagation' from /etc/keystone/keystone.conf.d/keystone.conf)
OK: Link 7e ControlPlane Ready (ControlPlane Ready 'True/AllReady' at observedGeneration '8')
OK: Link 7e ControlPlane observedGeneration 9 (ControlPlane observedGeneration '9')
OK: Link 7e child spec.extraConfig cleared (0 key(s) in the child's spec.extraConfig)
OK: Link 7e original ConfigMap (template ConfigMap 'config-old')
OK: Link 7e ControlPlane Ready (ControlPlane Ready 'True/AllReady' at observedGeneration '9')
OK: a ControlPlane extraConfig edit reached the Keystone child, rolled it to config-new and back to config-old." \
    "$output"
  # A sleep stands for a stage that needed its second poll. Each half has its
  # own deadline, 600 s from its patch on, and the rollout gets what is left of
  # it: each sleep before it and its own reading cost 50 s.
  assert_eq "it sets the key, waits for each stage, clears the block and waits again" \
    "kubectl $SET_PATCH
sleep 5
sleep 5
sleep 5
sleep 5
kubectl rollout status deployment/$CHILD -n openstack --timeout=350s
sleep 5
kubectl $CLEAR_PATCH
sleep 5
sleep 5
sleep 5
kubectl rollout status deployment/$CHILD -n openstack --timeout=400s
sleep 5" \
    "$(stub_calls_matching '^(kubectl (patch|rollout)|sleep) ')"
}

@test "a block that is already set stops the link without a patch" {
  stub_on kubectl 'get controlplane controlplane-keystone -n openstack -o json' \
    --out '{"spec":{"services":{"keystone":{"extraConfig":{"DEFAULT":{"instance_format":"x"}}}}}}'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it says how to clear the block" \
    "ERROR: services.keystone.extraConfig is already set; a previous run stopped inside Link 7e. Clear it with kubectl patch controlplane controlplane-keystone -n openstack --type merge -p '{\"spec\":{\"services\":{\"keystone\":{\"extraConfig\":null}}}}'" \
    "$output"
  assert_eq "it made no call but the one read" \
    "get controlplane controlplane-keystone -n openstack -o json" "$(stub_calls kubectl)"
}

@test "a child without a ConfigMap name stops the link without a patch" {
  stub_on kubectl "get deployment $CHILD -n openstack -o $TEMPLATE_CM" --rc 1 \
    --err 'Error from server (NotFound): the stub has no Deployment'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it names both values it read" \
    "ERROR: could not read the Keystone child's ConfigMap ('') or the ControlPlane generation ('7')" \
    "$output"
  assert_eq "it patched nothing" "" "$(stub_calls_matching '^kubectl patch ')"
}

@test "a refused patch stops the link" {
  stub_on kubectl 'patch *' --rc 1 --err 'Error from server (Forbidden): the stub refuses the patch'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it blames the webhook and starts no wait" \
    "OK: the Keystone child mounts config-old at ControlPlane generation 7
ERROR: the ControlPlane webhook refused services.keystone.extraConfig" "$output"
  assert_eq "the error of kubectl reaches stderr" \
    "Error from server (Forbidden): the stub refuses the patch" "$stderr"
  assert_eq "it tried one patch" "kubectl $SET_PATCH" "$(stub_calls_matching '^kubectl patch ')"
}

@test "a stage that never passes stops the link and names its last read" {
  stub_clock 601
  stub_on kubectl "get keystone $CHILD -n openstack -o json" \
    --out '{"metadata":{"generation":4},"status":{"observedGeneration":3,"conditions":[{"type":"Ready","status":"True"}]}}'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it names the stage and what it read last" \
    "ERROR: Link 7e stopped at child Ready at its generation after 600s (last read: child generation '4', observedGeneration '3', Ready 'True')" \
    "$(tail -n 1 <<<"$output")"
  assert_contains "it passed the stage before" "$output" "OK: Link 7e child spec.extraConfig ("
  assert_eq "it leaves the edit in place" "kubectl $SET_PATCH" \
    "$(stub_calls_matching '^kubectl (patch|rollout) ')"
}

@test "a new ConfigMap without the line stops the link" {
  stub_clock 601
  stub_on kubectl 'get cm config-new *' --out "[DEFAULT]"$'\n'"#$LINE"
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it names the stage, the ConfigMap and the line" \
    "ERROR: Link 7e stopped at new ConfigMap after 600s (last read: template ConfigMap 'config-new' without 'instance_format = controlplane-propagation')" \
    "$(tail -n 1 <<<"$output")"
  assert_eq "it does not wait for the rollout" "kubectl $SET_PATCH" \
    "$(stub_calls_matching '^kubectl (patch|rollout) ')"
}

@test "a failed rollout stops the link and names its replicas" {
  stub_clock 601
  stub_on kubectl 'rollout status *' --rc 1
  stub_on kubectl "get deployment $CHILD -n openstack -o jsonpath=updated {.status.updatedReplicas}, ready {.status.readyReplicas} of {.spec.replicas}" \
    --out-raw 'updated 1, ready 2 of 3'
  run_link
  assert_eq "the link exits 1" 1 "$status"
  assert_eq "it names the replicas" \
    "ERROR: Link 7e stopped at the rollout after 600s (last read: updated 1, ready 2 of 3)" \
    "$(tail -n 1 <<<"$output")"
  assert_eq "a rollout that starts after the deadline still gets one second" \
    "kubectl $SET_PATCH
kubectl rollout status deployment/$CHILD -n openstack --timeout=1s" \
    "$(stub_calls_matching '^kubectl (patch|rollout) ')"
}
