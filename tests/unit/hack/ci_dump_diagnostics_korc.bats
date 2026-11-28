#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the K-ORC section of hack/ci-dump-diagnostics.sh (#1107). The dump
# reads the controller log through deploy/orc-controller-manager, the
# Deployment hack/ci-deploy-korc.sh and the Flux path create, and guards the
# read on a `kubectl get deployment`:
#   - no Deployment (a leg without K-ORC): the heading and a SKIP line that
#     carries kubectl's reason, no log call;
#   - Deployment present: the heading and the controller log, placed between
#     the chaos-daemon block and the Events listing;
#   - Deployment present but its pod cannot start (the ImagePullBackOff an
#     expired quay tag produces): kubectl's error is printed and the dump
#     still exits 0;
#   - Deployment present with an empty log: the next heading follows the K-ORC
#     heading directly.
#
# Usage: bin/bats tests/unit/hack/ci_dump_diagnostics_korc.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/dump_diagnostics'

DUMP_SH="$PROJECT_ROOT/hack/ci-dump-diagnostics.sh"

KORC_HEADING="=== K-ORC controller logs (last 200 lines) ==="
PULL_ERROR='Error from server (BadRequest): container "manager" in pod "orc-controller-manager-0" is waiting to start: trying and failing to pull image'

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_kubectl_stub <deploy_exit> <logs_mode>
# Declares a kubectl shim that answers only the verbs the dump script
# invokes with OPERATOR unset:
#   - `get deployment orc-controller-manager -n orc-system` → exits
#     <deploy_exit>, with kubectl's NotFound text on stderr when non-zero
#   - `logs -n orc-system deploy/orc-controller-manager …` → <logs_mode>
#     "ok" prints STUBBED-KORC-LOGS, "empty" prints nothing, "error" prints
#     the ImagePullBackOff error on stderr and exits 1
#   - `get pod openbao-0 -n shared-services` → exits 1 with kubectl's NotFound
#     on stderr (no OpenBao on this cluster)
#   - `get ns chaos-mesh` and `get --raw` → exit 1; the other infrastructure
#     verbs and `api-resources` → exit 0 silently
# Any other invocation prints `[kubectl-stub] unexpected invocation: …` on
# stderr and exits 64.
write_kubectl_stub() {
  local deploy_exit="$1" logs_mode="$2" resource
  local logs_call='logs -n orc-system deploy/orc-controller-manager *'
  # shellcheck disable=SC2016 # $* expands in the stub
  stub_on kubectl '*' --exec 'echo "[kubectl-stub] unexpected invocation: $*" >&2; exit 64'
  stub_on kubectl 'api-resources *'
  stub_on kubectl "$logs_call"
  case "$logs_mode" in
    ok) stub_on kubectl "$logs_call" --out "STUBBED-KORC-LOGS" ;;
    error) stub_on kubectl "$logs_call" --rc 1 --err "$PULL_ERROR" ;;
  esac
  stub_on kubectl 'get --raw *' --rc 1
  for resource in helmrelease pods daemonsets events nodes fluxinstance,fluxreport; do
    stub_on kubectl "get $resource *"
  done
  stub_on kubectl 'get ns chaos-mesh' --rc 1
  # The OpenBao guard reads it; this cluster runs no OpenBao.
  stub_on kubectl 'get pod *' --rc 1 \
    --err 'Error from server (NotFound): pods "openbao-0" not found'
  stub_on kubectl 'get deployment orc-controller-manager -n orc-system'
  if [ "$deploy_exit" -ne 0 ]; then
    stub_on kubectl 'get deployment orc-controller-manager -n orc-system' --rc "$deploy_exit" \
      --err 'Error from server (NotFound): deployments.apps "orc-controller-manager" not found'
  fi

  # Neither optional tool may pollute the stdout the assertions read.
  local tool
  for tool in flux docker jq; do
    stub_on "$tool" '*'
  done
}

# ---------------------------------------------------------------------------
# Test A: Deployment absent -> heading and SKIP line with kubectl's reason
# ---------------------------------------------------------------------------
@test "prints the heading and a SKIP line when the K-ORC Deployment is absent" {
  write_kubectl_stub 1 ok

  run run_dump

  assert_eq "dump script exits 0 without K-ORC" "0" "$status"
  assert_contains "the K-ORC heading is printed" "$output" "$KORC_HEADING"
  assert_contains "the SKIP line carries kubectl's NotFound" "$output" \
    "SKIP: deployment/orc-controller-manager not readable in orc-system (Error from server (NotFound)"
  assert_not_contains "no log is read without the Deployment" \
    "$output" "STUBBED-KORC-LOGS"
}

# ---------------------------------------------------------------------------
# Test B: Deployment present -> controller log between chaos-daemon and Events
# ---------------------------------------------------------------------------
@test "dumps the controller log when the K-ORC Deployment is present" {
  write_kubectl_stub 0 ok

  run run_dump

  assert_eq "dump script exits 0 with K-ORC" "0" "$status"
  assert_contains "the controller log is printed" "$output" "STUBBED-KORC-LOGS"
  assert_not_contains "no SKIP line when the Deployment is readable" \
    "$output" "SKIP: deployment/orc-controller-manager"

  local section
  section="$(sed -n '/^=== DaemonSet chaos-daemon detail ===$/,/^=== Events (last 50) ===$/p' <<<"$output")"
  assert_contains "the K-ORC section sits between chaos-daemon detail and Events" \
    "$section" "${KORC_HEADING}"$'\n'"STUBBED-KORC-LOGS"
}

# ---------------------------------------------------------------------------
# Test C: pod cannot start -> kubectl's error is printed, the dump exits 0
# ---------------------------------------------------------------------------
@test "prints kubectl's error and exits 0 when the K-ORC pod cannot start" {
  write_kubectl_stub 0 error

  run run_dump

  assert_eq "dump script exits 0 when kubectl logs fails" "0" "$status"
  assert_contains "the ImagePullBackOff error follows the K-ORC heading" \
    "$output" "${KORC_HEADING}"$'\n'"${PULL_ERROR}"
  assert_contains "the dump goes on to the Events listing" \
    "$output" "=== Events (last 50) ==="
}

# ---------------------------------------------------------------------------
# Test D: empty controller log -> the next heading follows directly
# ---------------------------------------------------------------------------
@test "an empty controller log leaves the heading followed by the next section" {
  write_kubectl_stub 0 empty

  run run_dump

  assert_eq "dump script exits 0 on an empty log" "0" "$status"
  assert_contains "the Events heading follows the K-ORC heading directly" \
    "$output" "${KORC_HEADING}"$'\n'"=== Events (last 50) ==="
}
