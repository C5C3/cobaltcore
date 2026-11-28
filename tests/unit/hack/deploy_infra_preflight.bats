#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh `preflight_checks` after the FluxInstance
# bootstrap migration: the Flux CLI is no longer required, but kubectl still
# is.
#
# Usage: bin/bats tests/unit/hack/deploy_infra_preflight.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stub_path <cmd>...
# Declares a fake for each <cmd> that always exits 0.
# Use to populate a fake PATH containing only the listed commands, beside the
# real dirname and date the script needs to be sourced and to log.
make_stub_path() {
  for cmd in "$@"; do
    stub_on "$cmd" '*'
  done
  local dir="$STUB_DIR/bin"
  ln -sf "$(command -v dirname)" "$dir/dirname"
  ln -sf "$(command -v date)" "$dir/date"
}

# run_preflight
# Sources deploy-infra.sh in a subshell with PATH limited to the fakes and
# invokes preflight_checks. Echoes combined stdout/stderr; returns the exit
# status of preflight_checks.
run_preflight() {
  (
    PATH="$STUB_DIR/bin"
    export PATH
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    preflight_checks
  ) 2>&1
}

# run_preflight_with_controlplane
# As run_preflight, but with WITH_CONTROLPLANE=true exported so the yq gate on
# the ControlPlane path is exercised.
run_preflight_with_controlplane() {
  (
    PATH="$STUB_DIR/bin"
    export PATH
    WITH_CONTROLPLANE=true
    export WITH_CONTROLPLANE
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    preflight_checks
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: preflight passes when flux is absent
# ---------------------------------------------------------------------------
@test "preflight_checks passes without flux on PATH" {
  # Provide every required tool EXCEPT flux. `docker info` must succeed,
  # so the stub returns 0 unconditionally.
  make_stub_path docker kind kubectl jq

  run run_preflight

  assert_eq "preflight_checks exits 0 without flux on PATH" "0" "$status"
  assert_contains "preflight log reports success" "$output" "Pre-flight checks passed."
  assert_not_contains "preflight does not mention flux as missing" "$output" "'flux' is not installed"
}

# ---------------------------------------------------------------------------
# Test 2: preflight fails when kubectl is absent
# ---------------------------------------------------------------------------
@test "preflight_checks fails when kubectl is missing" {
  # Provide everything except kubectl.
  make_stub_path docker kind jq

  run run_preflight

  assert_nonzero_exit "preflight_checks exits non-zero without kubectl" "$status"
  assert_contains "preflight reports kubectl as missing" "$output" "'kubectl' is not installed"
}

# ---------------------------------------------------------------------------
# Test 3: preflight fails when WITH_CONTROLPLANE=true but yq is absent
# ---------------------------------------------------------------------------
@test "preflight_checks fails when WITH_CONTROLPLANE=true and yq is missing" {
  # Every base tool present, but NOT yq — the WITH_CONTROLPLANE path needs it to
  # drop MariaDB/Memcached from the infrastructure overlay in Step 5.
  make_stub_path docker kind kubectl jq

  run run_preflight_with_controlplane

  assert_nonzero_exit "preflight_checks exits non-zero without yq under WITH_CONTROLPLANE" "$status"
  assert_contains "preflight reports yq required for WITH_CONTROLPLANE" "$output" "requires 'yq'"
}

# ---------------------------------------------------------------------------
# Test 4: preflight passes when WITH_CONTROLPLANE=true and yq is present
# ---------------------------------------------------------------------------
@test "preflight_checks passes when WITH_CONTROLPLANE=true and yq is present" {
  make_stub_path docker kind kubectl jq
  # A current mikefarah/yq as far as the preflight probes it: strenv resolves.
  stub_script yq <<'STUB'
echo "${YQ_PROBE:-}"
STUB

  run run_preflight_with_controlplane

  assert_eq "preflight_checks exits 0 with yq under WITH_CONTROLPLANE" "0" "$status"
  assert_contains "preflight log reports success" "$output" "Pre-flight checks passed."
}

# ---------------------------------------------------------------------------
# Test 5: preflight fails when WITH_CONTROLPLANE=true and yq is the jq wrapper
# ---------------------------------------------------------------------------
@test "preflight_checks fails when WITH_CONTROLPLANE=true and yq is not mikefarah/yq v4.40.1 or newer" {
  make_stub_path docker kind kubectl jq
  # The jq wrapper Debian packages as yq: it hands the expression to jq, which
  # does not know strenv.
  stub_script yq <<'STUB'
if [ "$1" = "--version" ]; then
  echo "yq 3.4.3"
  exit 0
fi
echo "jq: error: strenv/1 is not defined at <top-level>, line 1:" >&2
exit 3
STUB

  run run_preflight_with_controlplane

  assert_nonzero_exit "preflight_checks exits non-zero with the jq wrapper under WITH_CONTROLPLANE" "$status"
  assert_contains "preflight names the yq it wants" "$output" "is not mikefarah/yq v4.40.1 or newer"
  assert_contains "preflight names the yq it found" "$output" "yq --version: yq 3.4.3"
  assert_not_contains "preflight does not report success" "$output" "Pre-flight checks passed."
}
