#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-dump-diagnostics.sh guards the chaos-daemon describe with a
# `kubectl get ns chaos-mesh` check. Chaos Mesh is now
# opt-in in the kind Quick Start; the diagnostic dumper must print an explicit
# SKIP line when the namespace is absent rather than silently swallowing the
# error, and must still emit the describe output when the namespace exists.
#
# Usage: bin/bats tests/unit/hack/ci_dump_diagnostics_chaos_absent.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/dump_diagnostics'

DUMP_SH="$PROJECT_ROOT/hack/ci-dump-diagnostics.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_kubectl_stub <ns_exit>
# Declares a kubectl shim tightened to only the verbs the dump
# script under test invokes
#   - `get ns chaos-mesh`                          → exits <ns_exit>
#   - `describe daemonset -n chaos-mesh chaos-daemon` → emits a stub marker
#   - `get deployment orc-controller-manager -n orc-system` → exits 1 with
#     kubectl's NotFound on stderr (no K-ORC on this cluster)
#   - `get pod openbao-0 -n shared-services` → exits 1 with kubectl's NotFound
#     on stderr (no OpenBao on this cluster)
#   - infra-summary verbs the dump always runs (`get helmrelease`,
#     `get pods`, `get daemonsets`, `get nodes`, `get events`,
#     `api-resources`) → exit 0
#     silently so the script's `|| true`s pass through cleanly without
#     polluting the stdout the test asserts against.
# Any other invocation emits an `[kubectl-stub] unexpected invocation: …`
# line on stderr and exits non-zero — a future change that adds a kubectl
# call which is supposed to fail-fast (e.g. a required secret) will
# surface here instead of silently passing under a blanket exit 0.
write_kubectl_stub() {
  local ns_exit="$1" resource
  # shellcheck disable=SC2016 # $* expands in the stub
  stub_on kubectl '*' --exec 'echo "[kubectl-stub] unexpected invocation: $*" >&2; exit 64'
  # Empty output — `grep -q '^fluxinstances'` returns non-zero, so the
  # FluxInstance/FluxReport block is skipped (kept out of the stdout
  # the test asserts against).
  stub_on kubectl 'api-resources *'
  stub_on kubectl 'describe daemonset -n chaos-mesh chaos-daemon' \
    --out "STUBBED-DESCRIBE-CHAOS-DAEMON"
  for resource in helmrelease pods daemonsets events nodes fluxinstance,fluxreport; do
    stub_on kubectl "get $resource *"
  done
  stub_on kubectl 'get pod openbao-0 -n shared-services' --rc 1 \
    --err 'Error from server (NotFound): pods "openbao-0" not found'
  stub_on kubectl 'get deployment orc-controller-manager -n orc-system' --rc 1 \
    --err 'Error from server (NotFound): deployments.apps "orc-controller-manager" not found'
  stub_on kubectl 'get ns chaos-mesh' --rc "$ns_exit"

  # Also stub flux so the optional Flux logs block doesn't pollute stdout.
  stub_on flux '*'
}

# ---------------------------------------------------------------------------
# Test A: chaos-mesh namespace ABSENT -> SKIP line, no describe output
# ---------------------------------------------------------------------------
test_skip_when_namespace_absent() {
  write_kubectl_stub 1

  run run_dump

  assert_eq "dump script exits 0 when namespace absent" "0" "$status"
  assert_contains "stdout contains explicit SKIP line" \
    "$output" "SKIP: chaos-mesh namespace not present"
  assert_not_contains "describe stub output is NOT emitted when namespace absent" \
    "$output" "STUBBED-DESCRIBE-CHAOS-DAEMON"
  assert_not_contains "the stub models every kubectl call the dump makes" \
    "$output" "[kubectl-stub] unexpected invocation"
}

# ---------------------------------------------------------------------------
# Test B: chaos-mesh namespace PRESENT -> describe runs, no SKIP line
# ---------------------------------------------------------------------------
test_describe_when_namespace_present() {
  write_kubectl_stub 0

  run run_dump

  assert_eq "dump script exits 0 when namespace present" "0" "$status"
  assert_contains "stdout contains describe stub marker" \
    "$output" "STUBBED-DESCRIBE-CHAOS-DAEMON"
  assert_not_contains "stdout does NOT contain SKIP line when namespace present" \
    "$output" "SKIP: chaos-mesh namespace not present"
  assert_not_contains "the stub models every kubectl call the dump makes" \
    "$output" "[kubectl-stub] unexpected invocation"
}

# ---------------------------------------------------------------------------
# Run
# ---------------------------------------------------------------------------
# Functions stay registered: as @test blocks git would lose this file's history.
bats_test_function --description "prints SKIP when chaos-mesh namespace is absent" -- \
test_skip_when_namespace_absent
bats_test_function --description "dumps describe output when chaos-mesh namespace present" -- \
test_describe_when_namespace_present
