#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh `wait_for_gateway_programmed` polls the Gateway
# object until its `.status.conditions[type=Programmed].status == True` and
# surfaces diagnostics (`kubectl describe` + envoy-gateway-system pod logs)
# on timeout.
#
# Follows the stub-kubectl + source-and-invoke pattern established by
# deploy_infra_reconcile_sources.bats.
#
# Usage: bin/bats tests/unit/hack/deploy_infra_gateway_wait.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# install_kubectl_stub <mode>
# Declares a stub `kubectl` that fakes the API responses
# `wait_for_gateway_programmed` uses. The mode controls the `get gateway`
# response:
#   - "programmed"    → returns Programmed=True on every call (happy path)
#   - "pending"       → always returns Programmed=False so the caller times out
# In both modes, `describe gateway/...` prints the name of the Gateway,
# `get pods -n envoy-gateway-system` prints a fixed pod name list, and
# `logs <pod> -n envoy-gateway-system ...` prints one line. All other
# invocations exit 0 silently.
install_kubectl_stub() {
  local mode="$1"

  stub_on kubectl '*'
  stub_on kubectl 'logs *' --out "fake log output"
  # Return a JSONPath-like space-separated pod list for the
  # envoy-gateway-system namespace.
  stub_on kubectl 'get pods *' --out-raw "envoy-gateway-0 envoy-openstack-openstack-gw-abc"
  stub_on kubectl 'describe gateway/*' --out "Name: openstack-gw"
  if [[ "${mode}" == "programmed" ]]; then
    stub_on kubectl 'get gateway/*' --out \
      '{"status":{"conditions":[{"type":"Programmed","status":"True","reason":"Programmed","message":"Gateway is ready"}]}}'
  else
    stub_on kubectl 'get gateway/*' --out \
      '{"status":{"conditions":[{"type":"Programmed","status":"False","reason":"Pending","message":"listener not ready"}]}}'
  fi
}

# Source the script and call the function under test in a subshell with PATH
# pointing at the stub. Echoes combined stdout/stderr; returns the exit
# status.
run_wait() {
  local timeout_arg="$1"
  (
    # Prepend the stub dir so our fake kubectl takes precedence, but keep the
    # rest of the PATH so real date/sleep/dirname/jq remain available — the
    # function under test does deadline math with `$(date +%s)` which breaks
    # under a PATH that contains only the stub dir.
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    wait_for_gateway_programmed openstack-gw openstack "${timeout_arg}"
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: happy path — Programmed=True on first poll returns 0
# ---------------------------------------------------------------------------
@test "wait_for_gateway_programmed returns 0 when Programmed=True" {
  local tmp="$BATS_TEST_TMPDIR"

  KUBECTL_DESCRIBE_LOG="$tmp/describe.log"
  KUBECTL_LOGS_LOG="$tmp/logs.log"

  install_kubectl_stub "programmed"

  run run_wait 30
  stub_calls_matching '^kubectl describe gateway/' >"$KUBECTL_DESCRIBE_LOG"
  stub_calls_matching '^kubectl logs ' >"$KUBECTL_LOGS_LOG"

  assert_eq "wait_for_gateway_programmed exits 0 on happy path" "0" "$status"
  assert_contains "log line announces wait" "$output" \
    "Waiting up to 30s for Gateway/openstack-gw"
  assert_contains "log line reports Programmed success" "$output" \
    "Gateway/openstack-gw is Programmed."

  # No diagnostics should have been dumped on the happy path.
  local describe_count logs_count
  describe_count="$(wc -l <"$KUBECTL_DESCRIBE_LOG" | tr -d ' ')"
  logs_count="$(wc -l <"$KUBECTL_LOGS_LOG" | tr -d ' ')"
  assert_eq "kubectl describe not invoked on happy path" "0" "$describe_count"
  assert_eq "kubectl logs not invoked on happy path" "0" "$logs_count"
}

# ---------------------------------------------------------------------------
# Test 2: timeout path — surfaces diagnostics and exits non-zero
# ---------------------------------------------------------------------------
@test "wait_for_gateway_programmed dumps describe + logs and exits non-zero on timeout" {
  local tmp="$BATS_TEST_TMPDIR"

  KUBECTL_DESCRIBE_LOG="$tmp/describe.log"
  KUBECTL_LOGS_LOG="$tmp/logs.log"

  install_kubectl_stub "pending"

  # Timeout of 0 means the deadline is reached on the first iteration, so the
  # function prints one "not Programmed yet" log line, then emits the
  # diagnostics and exits 1 without sleeping.
  run run_wait 0
  stub_calls_matching '^kubectl describe gateway/' >"$KUBECTL_DESCRIBE_LOG"
  stub_calls_matching '^kubectl logs ' >"$KUBECTL_LOGS_LOG"

  assert_nonzero_exit "wait_for_gateway_programmed exits non-zero on timeout" "$status"
  assert_contains "timeout message surfaced" "$output" \
    "ERROR: Timed out waiting for Gateway/openstack-gw"
  assert_contains "gateway description dump header surfaced" "$output" \
    "Gateway description:"
  # Match the header prefix rather than the exact trailing text so
  # future tweaks to the diagnostic window (e.g. `--since=10m, tail
  # 200`) don't require retuning this assertion.
  assert_contains "envoy-gateway-system pod log header surfaced" "$output" \
    "envoy-gateway-system pod logs"

  # kubectl describe called once on timeout.
  local describe_count
  describe_count="$(wc -l <"$KUBECTL_DESCRIBE_LOG" | tr -d ' ')"
  assert_eq "kubectl describe gateway/... invoked once on timeout" "1" "$describe_count"
  assert_file_matches "describe targets the openstack-gw Gateway" \
    "$KUBECTL_DESCRIBE_LOG" "gateway/openstack-gw"

  # kubectl logs called once per pod returned by the stub (two pods).
  local logs_count
  logs_count="$(wc -l <"$KUBECTL_LOGS_LOG" | tr -d ' ')"
  assert_eq "kubectl logs invoked once per envoy-gateway-system pod (2 pods)" \
    "2" "$logs_count"
  assert_file_matches "logs scoped to envoy-gateway-system namespace" \
    "$KUBECTL_LOGS_LOG" "envoy-gateway-system"
  # The `--since=10m` filter keeps diagnostic output focused on the
  # recent failure window — verify it's wired so the log-focus fix is
  # traceable to this test. Pattern omits the leading `--`
  # so the shared `assert_file_matches` helper (which calls `grep -q`
  # without an `--` separator) matches the flag literally.
  assert_file_matches "logs request a --since=10m window to bound the diagnostic output" \
    "$KUBECTL_LOGS_LOG" "since=10m"
}

# ---------------------------------------------------------------------------
# Test 3: the script wires envoy-gateway into the Phase-3 wait list
# and calls wait_for_gateway_programmed afterwards.
# Static-text check so this test stays independent of the stub plumbing
# above.
# ---------------------------------------------------------------------------
@test "main() wires envoy-gateway into Phase 3 and invokes wait_for_gateway_programmed" {
  assert_file_matches "envoy-gateway appears in the Phase-3 HelmRelease wait list" \
    "$DEPLOY_INFRA_SH" "envoy-gateway"
  assert_file_matches "wait_for_gateway_programmed is invoked by main()" \
    "$DEPLOY_INFRA_SH" "wait_for_gateway_programmed openstack-gw openstack"
}
