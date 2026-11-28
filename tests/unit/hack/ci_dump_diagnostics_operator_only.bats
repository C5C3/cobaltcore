#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify OPERATOR_ONLY=1 keeps hack/ci-dump-diagnostics.sh to the sections that
# differ per operator. The nova legs of e2e-operator and e2e-chaos call the
# script once per sibling operator in one job; without the switch every pass
# repeats the cluster-wide infrastructure block and the pod and Job logs of
# ${NAMESPACE}, which are identical across the loop. That buries the operator
# evidence the loop exists for and spends the grace window the `Delete kind
# cluster` step needs when the job wall cancels the run.
#
# Usage: bin/bats tests/unit/hack/ci_dump_diagnostics_operator_only.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/dump_diagnostics'

DUMP_SH="$PROJECT_ROOT/hack/ci-dump-diagnostics.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_kubectl_stub
# A kubectl shim that answers every verb the dump script invokes. Each answer
# carries a marker the assertions below look for, so a section that ran is
# visible in stdout and a section that was skipped leaves no trace. `get jobs`
# and `get pods -n openstack` return one object name each so the loops that
# read them produce output.
write_kubectl_stub() {
  # shellcheck disable=SC2016 # $* expands in the stub
  stub_on kubectl '*' --exec 'echo "[kubectl-stub] unexpected invocation: $*" >&2; exit 64'
  stub_on kubectl 'api-resources *'
  stub_on kubectl 'describe *' --out "STUB-DESCRIBE"
  # The operator's own log carries the operator namespace, the K-ORC section
  # reads orc-system, the OpenBao section reads shared-services; the
  # namespace-wide loops read openstack.
  stub_on kubectl 'logs *' --out "STUB-NAMESPACE-LOGS"
  stub_on kubectl 'logs -n shared-services *' --out "STUB-OPENBAO-LOGS"
  stub_on kubectl 'logs -n orc-system *' --out "STUB-KORC-LOGS"
  stub_on kubectl 'logs -n nova-system *' --out "STUB-OPERATOR-LOGS"
  stub_on kubectl 'get --raw *' --rc 1
  # `get pods -n <ns> -o name` drives the all-pod-logs loop; the
  # namespace-less form is the infrastructure summary.
  stub_on kubectl 'get pods *' --out "STUB-ALL-PODS"
  stub_on kubectl 'get pods -n *' --out "pod/stub-pod"
  stub_on kubectl 'get nova *' --out "STUB-CR-STATUS"
  stub_on kubectl 'get jobs *' --out "job/stub-job"
  stub_on kubectl 'get cm *' --out "STUB-CONFIGMAPS"
  stub_on kubectl 'get ns *' --rc 1
  stub_on kubectl 'get pod *'
  stub_on kubectl 'get deployment *'
  stub_on kubectl 'get nodes *'
  stub_on kubectl 'get events *' --out "STUB-EVENTS"
  stub_on kubectl 'get daemonsets *' --out "STUB-DAEMONSETS"
  stub_on kubectl 'get helmrelease *' --out "STUB-HELMRELEASES"

  # Neither optional tool may pollute the stdout the assertions read.
  for tool in flux docker jq; do
    stub_on "$tool" '*'
  done
}

# ---------------------------------------------------------------------------
# Test A: unset -> every section is emitted, as every other caller expects
# ---------------------------------------------------------------------------
@test "an unset OPERATOR_ONLY still dumps every section" {
  write_kubectl_stub

  run run_dump OPERATOR=nova OPERATOR_ONLY=

  assert_eq "dump script exits 0" "0" "$status"
  assert_contains "the infrastructure block runs" "$output" "=== HelmReleases ==="
  assert_contains "the node-pressure block runs" "$output" \
    "=== Node capacity and allocated resources ==="
  assert_contains "the events block runs" "$output" "=== Events (last 50) ==="
  assert_contains "the K-ORC section runs with the infrastructure block" "$output" \
    "=== K-ORC controller logs (last 200 lines) ==="
  assert_contains "and reads the controller log" "$output" "STUB-KORC-LOGS"
  assert_contains "the OpenBao section runs with the infrastructure block" "$output" \
    "=== OpenBao server log (last 200 lines) ==="
  assert_contains "and reads the server log" "$output" "STUB-OPENBAO-LOGS"
  assert_contains "the Job descriptions run" "$output" "=== Job descriptions ==="
  assert_contains "the namespace pod logs run" "$output" \
    "=== All pod logs in openstack ==="
  assert_contains "the ConfigMap listing runs" "$output" \
    "=== ConfigMaps in openstack namespace ==="
  assert_contains "the operator sections run" "$output" "=== Operator pods ==="
  assert_contains "and the CR status with them" "$output" "=== Operator CR status ==="
  assert_not_contains "the stub models every kubectl call the dump makes" "$output" \
    "[kubectl-stub] unexpected invocation"
}

# ---------------------------------------------------------------------------
# Test B: set -> the three operator sections alone
# ---------------------------------------------------------------------------
@test "OPERATOR_ONLY=1 keeps only the sections that differ per operator" {
  write_kubectl_stub

  run run_dump OPERATOR=nova OPERATOR_ONLY=1

  assert_eq "dump script exits 0" "0" "$status"

  # The three sections the looping caller is after.
  assert_contains "the operator pods are still dumped" "$output" \
    "=== Operator pods ==="
  assert_contains "the operator logs are still dumped" "$output" \
    "=== Operator logs ==="
  assert_contains "the operator CR status is still dumped" "$output" \
    "=== Operator CR status ==="

  # Everything that does not change with OPERATOR.
  assert_not_contains "no repeated HelmRelease listing" "$output" \
    "=== HelmReleases ==="
  assert_not_contains "no repeated node-pressure block" "$output" \
    "=== Node capacity and allocated resources ==="
  assert_not_contains "no repeated kernel-OOM block" "$output" \
    "=== Kernel OOM events on the kind node(s) ==="
  assert_not_contains "no repeated event listing" "$output" \
    "=== Events (last 50) ==="
  assert_not_contains "no repeated K-ORC section" "$output" \
    "=== K-ORC controller logs"
  assert_not_contains "no repeated OpenBao section" "$output" \
    "=== OpenBao server log"
  assert_not_contains "no repeated Job descriptions" "$output" \
    "=== Job descriptions ==="
  assert_not_contains "no repeated Job logs" "$output" \
    "=== Failed Job logs ==="
  assert_not_contains "no repeated namespace pod logs" "$output" \
    "=== All pod logs in openstack ==="
  assert_not_contains "no repeated ConfigMap listing" "$output" \
    "=== ConfigMaps in openstack namespace ==="
  assert_not_contains "the stub models every kubectl call the dump makes" "$output" \
    "[kubectl-stub] unexpected invocation"
}
