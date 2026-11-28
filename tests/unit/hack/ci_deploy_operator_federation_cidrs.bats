#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the FEDERATION_METADATA_ALLOW_CIDRS wiring in
# hack/ci-deploy-operator.sh with a stubbed PATH:
#   - when the env holds a CIDR list, the `helm install` argv carries
#     --set federation.metadataAllowCidrs={<cidrs>} (helm brace-list), enabling
#     the operator's federation-metadata SSRF allowlist for in-cluster IdP
#     discovery;
#   - when the env is unset, no federation.metadataAllowCidrs flag is passed, so
#     an older upgrade-baseline chart lacking the value stays undisturbed.
#
# Follows tests/unit/hack/ci_deploy_operator_dependency_build.bats.
#
# Usage: bin/bats tests/unit/hack/ci_deploy_operator_federation_cidrs.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/operator_chart'

DEPLOY_SH="$PROJECT_ROOT/hack/ci-deploy-operator.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# The helm stub always succeeds. The kubectl stub returns non-zero for
# `get mutatingwebhookconfigurations` so the deploy script skips the webhook
# readiness wait (and its sleeps), and succeeds for everything else.
make_stubs() {
  stub_on helm '*'
  stub_on kubectl '*'
  stub_on kubectl 'get mutatingwebhookconfigurations *' --rc 1
}

# run_deploy <chart_dir>
# Runs the deploy script with the stub dir prepended to PATH and CHART_DIR
# pointing at the stub chart. FEDERATION_METADATA_ALLOW_CIDRS (optional) is
# inherited from the caller's environment so callers can select the set/unset
# path via a `FEDERATION_METADATA_ALLOW_CIDRS=... run_deploy ...` prefix.
run_deploy() {
  local chart_dir="$1"
  (
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    export OPERATOR="keystone"
    export IMAGE_REPO="ghcr.io/c5c3/keystone-operator"
    export CHART_DIR="$chart_dir"
    bash "$DEPLOY_SH"
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: FEDERATION_METADATA_ALLOW_CIDRS set renders the brace-list --set flag
# ---------------------------------------------------------------------------
test_cidrs_set_renders_flag() {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  make_stubs
  make_chart "$tmp/chart"

  FEDERATION_METADATA_ALLOW_CIDRS="10.96.0.0/12" \
    run run_deploy "$tmp/chart"

  assert_eq "deploy exits 0 with the allowlist set" "0" "$status"
  assert_contains "the resolved-value banner echoes the allowlist" "$output" \
    "Metadata allow CIDRs: 10.96.0.0/12"
  # Braces/dots are literal here: assert_contains matches the quoted needle as a
  # substring, so no grep-regex escaping of {, } or . is required.
  assert_contains "helm install carries the brace-list --set flag" \
    "$(stub_calls_matching '^helm ')" \
    "--set federation.metadataAllowCidrs={10.96.0.0/12}"
}

# ---------------------------------------------------------------------------
# Test 2: unset FEDERATION_METADATA_ALLOW_CIDRS omits the flag entirely
# ---------------------------------------------------------------------------
test_cidrs_unset_omits_flag() {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  make_stubs
  make_chart "$tmp/chart"

  unset FEDERATION_METADATA_ALLOW_CIDRS
  run run_deploy "$tmp/chart"

  assert_eq "deploy exits 0 with the allowlist unset" "0" "$status"
  assert_file_not_matches "no federation.metadataAllowCidrs flag is passed" \
    "$STUB_DIR/calls.log" "federation.metadataAllowCidrs"
}

# ---------------------------------------------------------------------------
# Run
# ---------------------------------------------------------------------------
# Functions stay registered: as @test blocks git would lose this file's history.
bats_test_function --description "FEDERATION_METADATA_ALLOW_CIDRS renders the helm brace-list flag" -- \
test_cidrs_set_renders_flag
bats_test_function --description "unset FEDERATION_METADATA_ALLOW_CIDRS omits the flag" -- \
test_cidrs_unset_omits_flag
