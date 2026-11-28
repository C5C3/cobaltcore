#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the OpenBao section of hack/ci-dump-diagnostics.sh (#1580). The shared
# OpenBao runs in shared-services, which the namespace dump never reads, so the
# dump reads openbao-0 by name and guards the read on a `kubectl get pod`:
#   - no pod (a stack without OpenBao): the heading and a SKIP line that
#     carries kubectl's reason, no log call;
#   - pod present: the heading and the server log, placed between the
#     chaos-daemon block and the K-ORC block;
#   - pod present but its log unreadable: kubectl's error is printed and the
#     dump still exits 0;
#   - pod present with an empty log: the K-ORC heading follows the OpenBao
#     heading directly.
#
# Usage: bin/bats tests/unit/hack/ci_dump_diagnostics_openbao.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/dump_diagnostics'

DUMP_SH="$PROJECT_ROOT/hack/ci-dump-diagnostics.sh"

OPENBAO_HEADING="=== OpenBao server log (last 200 lines) ==="
KORC_HEADING="=== K-ORC controller logs (last 200 lines) ==="
LOGS_ERROR='Error from server (BadRequest): container "openbao" in pod "openbao-0" is waiting to start: PodInitializing'
STUB_MARKER="[kubectl-stub] unexpected invocation"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_kubectl_stub <pod_exit> <logs_mode>
# Declares a kubectl shim that answers only the verbs the dump script
# invokes with OPERATOR unset:
#   - `get pod openbao-0 -n shared-services` → exits <pod_exit>, with kubectl's
#     NotFound text on stderr when non-zero
#   - `logs -n shared-services openbao-0 --tail=200 --all-containers` →
#     <logs_mode>: "ok" prints STUBBED-OPENBAO-LOGS, "empty" prints nothing,
#     "error" prints the BadRequest error on stderr and exits 1
#   - `get deployment orc-controller-manager -n orc-system` → exits 1 with
#     kubectl's NotFound on stderr (no K-ORC on this cluster)
#   - `get ns chaos-mesh` and `get --raw` → exit 1; the other infrastructure
#     verbs and `api-resources` → exit 0 silently
# Any other invocation prints `[kubectl-stub] unexpected invocation: …` on
# stderr and exits 64.
write_kubectl_stub() {
  local pod_exit="$1" logs_mode="$2" resource
  local logs_call='logs -n shared-services openbao-0 --tail=200 --all-containers'
  # shellcheck disable=SC2016 # $* expands in the stub
  stub_on kubectl '*' --exec 'echo "[kubectl-stub] unexpected invocation: $*" >&2; exit 64'
  stub_on kubectl 'api-resources *'
  stub_on kubectl "$logs_call"
  case "$logs_mode" in
    ok) stub_on kubectl "$logs_call" --out "STUBBED-OPENBAO-LOGS" ;;
    error) stub_on kubectl "$logs_call" --rc 1 --err "$LOGS_ERROR" ;;
  esac
  stub_on kubectl 'get --raw *' --rc 1
  for resource in helmrelease pods daemonsets events nodes fluxinstance,fluxreport; do
    stub_on kubectl "get $resource *"
  done
  stub_on kubectl 'get ns chaos-mesh' --rc 1
  stub_on kubectl 'get deployment orc-controller-manager -n orc-system' --rc 1 \
    --err 'Error from server (NotFound): deployments.apps "orc-controller-manager" not found'
  stub_on kubectl 'get pod openbao-0 -n shared-services'
  if [ "$pod_exit" -ne 0 ]; then
    stub_on kubectl 'get pod openbao-0 -n shared-services' --rc "$pod_exit" \
      --err 'Error from server (NotFound): pods "openbao-0" not found'
  fi

  # None of the stubbed tools may pollute the stdout the assertions read.
  local tool
  for tool in flux docker jq; do
    stub_on "$tool" '*'
  done
}

# ---------------------------------------------------------------------------
# Test A: pod absent -> heading and SKIP line with kubectl's reason
# ---------------------------------------------------------------------------
@test "prints the heading and a SKIP line when openbao-0 is absent" {
  write_kubectl_stub 1 ok

  run run_dump

  assert_eq "dump script exits 0 without OpenBao" "0" "$status"
  assert_contains "the SKIP line under the heading carries kubectl's NotFound" "$output" \
    "${OPENBAO_HEADING}"$'\n'"SKIP: pod/openbao-0 not readable in shared-services (Error from server (NotFound)"
  assert_not_contains "no log is read without the pod" \
    "$output" "STUBBED-OPENBAO-LOGS"
  assert_not_contains "the stub models every kubectl call the dump makes" \
    "$output" "$STUB_MARKER"
}

# ---------------------------------------------------------------------------
# Test B: pod present -> server log between chaos-daemon and K-ORC
# ---------------------------------------------------------------------------
@test "dumps the server log when openbao-0 is present" {
  write_kubectl_stub 0 ok

  run run_dump

  assert_eq "dump script exits 0 with OpenBao" "0" "$status"
  assert_not_contains "no SKIP line when the pod is readable" \
    "$output" "SKIP: pod/openbao-0"

  local section
  section="$(sed -n '/^=== DaemonSet chaos-daemon detail ===$/,/^=== K-ORC controller logs/p' <<<"$output")"
  assert_contains "the OpenBao section sits between chaos-daemon detail and K-ORC" \
    "$section" "${OPENBAO_HEADING}"$'\n'"STUBBED-OPENBAO-LOGS"$'\n'"${KORC_HEADING}"
  assert_not_contains "the stub models every kubectl call the dump makes" \
    "$output" "$STUB_MARKER"
}

# ---------------------------------------------------------------------------
# Test C: log unreadable -> kubectl's error is printed, the dump exits 0
# ---------------------------------------------------------------------------
@test "prints kubectl's error and exits 0 when the log cannot be read" {
  write_kubectl_stub 0 error

  run run_dump

  assert_eq "dump script exits 0 when kubectl logs fails" "0" "$status"
  assert_contains "the BadRequest sits under the heading, the K-ORC block after it" \
    "$output" "${OPENBAO_HEADING}"$'\n'"${LOGS_ERROR}"$'\n'"${KORC_HEADING}"
  assert_not_contains "the stub models every kubectl call the dump makes" \
    "$output" "$STUB_MARKER"
}

# ---------------------------------------------------------------------------
# Test D: empty server log -> the K-ORC heading follows directly
# ---------------------------------------------------------------------------
@test "an empty server log leaves the heading followed by the K-ORC section" {
  write_kubectl_stub 0 empty

  run run_dump

  assert_eq "dump script exits 0 on an empty log" "0" "$status"
  assert_contains "the K-ORC heading follows the OpenBao heading directly" \
    "$output" "${OPENBAO_HEADING}"$'\n'"${KORC_HEADING}"
  assert_not_contains "the stub models every kubectl call the dump makes" \
    "$output" "$STUB_MARKER"
}
