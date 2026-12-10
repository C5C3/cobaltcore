#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that both bootstrap entry points keep Shamir shares off the command
# line: init-unseal.sh for the shared deployment and openbao_init_unseal
# in hack/deploy-infra.sh for single-replica deployments.
#
# A share on the remote command line is readable twice. `kubectl exec` encodes
# every element of the remote command as a repeated `command=` query parameter
# and the API server records that request URI in its audit log, so anyone with
# read access to the audit sink can grep the shares back out. Inside the
# container the expanded argument sits in /proc/<pid>/cmdline for as long as
# the call runs. Three shares are the whole 3-of-5 threshold, so neither copy
# is acceptable — the share must arrive on stdin.
#
# Both paths run against a recording kubectl stub prepended to PATH, so no
# cluster is touched: the stub answers `bao status` as initialized-and-sealed,
# hands out a synthetic init-output Secret, logs every argv it is called with,
# and captures what the unseal call receives on stdin.
#
# Usage: bin/bats tests/unit/deploy/openbao_unseal_key_stdin.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

# Test 2 sources hack/deploy-infra.sh in a subshell of the test process.
trace_test_body

INIT_UNSEAL_SH="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/init-unseal.sh"
DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# The shares the stubbed Secret hands out. Distinctive strings, so a substring
# search over the recorded argv cannot match one by accident.
SHARE_0="UnsealShareZero"
SHARE_1="UnsealShareOne"
SHARE_2="UnsealShareTwo"
INIT_OUTPUT="{\"unseal_keys_b64\":[\"${SHARE_0}\",\"${SHARE_1}\",\"${SHARE_2}\",\"UnsealShareThree\",\"UnsealShareFour\"],\"root_token\":\"RootTokenValue\"}"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_kubectl_stub
# Declares the recording kubectl fake:
#   get secret …  — prints $INIT_OUTPUT_B64 (the base64 the scripts pipe into
#                   `base64 -d` to recover the init JSON).
#   bao status    — reports initialized + sealed and exits 2, the real exit
#                   code for a sealed store, so the init branch is skipped and
#                   the unseal branch is taken.
#   bao write …   — the post-fix unseal call: appends its stdin to $STDIN_LOG.
# The fake logs the arguments of every call, which stub_calls kubectl prints,
# so a share passed as an argument — the pre-fix `bao operator unseal <key>`
# shape — is recorded there and fails the assertions below.
make_kubectl_stub() {
  stub_on kubectl '*'
  stub_on kubectl '*get secret*' --out-raw "$INIT_OUTPUT_B64"
  stub_on kubectl '*bao write sys/unseal*' --exec '{ cat; echo; } >> "$STDIN_LOG"'
  stub_on kubectl '*bao status*' --out '{"initialized":true,"sealed":true}' --rc 2
}

# setup_env
# Prepares the fake and the stdin log, and exports what the fake reads.
setup_env() {
  export STDIN_LOG="$BATS_TEST_TMPDIR/unseal-stdin.log"
  : >"$STDIN_LOG"
  INIT_OUTPUT_B64="$(printf '%s' "$INIT_OUTPUT" | base64 | tr -d '\n')"
  make_kubectl_stub
}

# assert_shares_only_on_stdin <label> <threshold-count>
# The shared expectation of both paths: no share in any recorded argv, every
# share on stdin instead, and the unseal exec carrying -i plus the stdin-reading
# `key=-` form. <threshold-count> is how many shares the run should have applied.
assert_shares_only_on_stdin() {
  local label="$1" expected_writes="$2"
  local argv_log stdin_log
  argv_log="$(stub_calls kubectl)"
  stdin_log="$(cat "$STDIN_LOG")"

  local share
  for share in "$SHARE_0" "$SHARE_1" "$SHARE_2"; do
    soft assert_not_contains "${label}: share ${share} never reaches a kubectl argv" \
      "$argv_log" "$share"
    soft assert_contains "${label}: share ${share} is delivered on stdin" \
      "$stdin_log" "$share"
  done

  assert_contains "${label}: the unseal exec forwards stdin (-i)" \
    "$argv_log" "exec -i"
  assert_contains "${label}: the share is written to sys/unseal from stdin" \
    "$argv_log" "bao write sys/unseal key=-"
  assert_not_contains "${label}: the argv-borne unseal form is gone" \
    "$argv_log" "bao operator unseal"
  assert_eq "${label}: one write per share up to the threshold" \
    "$expected_writes" "$(grep -c . "$STDIN_LOG")"
}

# run_deploy_infra_unseal
# Sources hack/deploy-infra.sh with the fakes first on PATH and calls its
# openbao_init_unseal. Test 2 calls it through run, whose subshell keeps the
# sourced functions and the PATH change out of the test.
run_deploy_infra_unseal() {
  PATH="$STUB_DIR/bin:$PATH"
  export PATH
  # shellcheck source=/dev/null
  source "$DEPLOY_INFRA_SH"
  openbao_init_unseal
}

# ---------------------------------------------------------------------------
# Test 1: the production init-unseal.sh keeps every share off the command line
#
# The script has no source guard (it ends in `main "$@"`), so it runs as a
# subprocess. It unseals all three replica pods at a threshold of 3, so a full
# run applies nine shares — the nine argv-borne copies the pre-fix loop emitted.
# ---------------------------------------------------------------------------
@test "init-unseal.sh applies each share over stdin, never as an argument" {
  setup_env

  run with_stubs bash "$INIT_UNSEAL_SH"

  assert_eq "init-unseal.sh completes" "0" "$status"
  assert_contains "the run reports the unseal" "$output" "unsealed successfully"
  assert_shares_only_on_stdin "init-unseal.sh" 9
}

# ---------------------------------------------------------------------------
# Test 2: the kind single-replica path in deploy-infra.sh does the same
#
# deploy-infra.sh guards its `main`, so the function is called directly in a
# subshell. One pod at a threshold of 3 means three shares.
# ---------------------------------------------------------------------------
@test "deploy-infra.sh::openbao_init_unseal applies each share over stdin" {
  setup_env

  run --separate-stderr run_deploy_infra_unseal

  assert_eq "openbao_init_unseal completes" "0" "$status"
  assert_contains "the run reports the unseal" "$output" "openbao-0 unsealed successfully"
  assert_contains "deploy-infra invokes the shared bootstrap" "$output" "=== OpenBao Init & Unseal ==="
  assert_shares_only_on_stdin "deploy-infra.sh" 3
}
