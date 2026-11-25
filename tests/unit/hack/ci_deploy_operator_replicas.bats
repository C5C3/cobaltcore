#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the OPERATOR_REPLICAS knob of hack/ci-deploy-operator.sh with a
# stubbed PATH:
#   - OPERATOR_REPLICAS=1 adds --set replicas=1 to the `helm install` argv and
#     echoes the count in the banner;
#   - an unset knob adds no replicas flag, so the chart default of 2 applies;
#   - OPERATOR_REPLICAS=0 and OPERATOR_REPLICAS=two exit 1 with an ::error::
#     line before anything is applied;
#   - the e2e-controlplane, e2e-chaos-random and e2e-orders-multicluster jobs
#     set OPERATOR_REPLICAS=1 for their operator deploy steps, and no other
#     job sets it.
#
# Follows tests/unit/hack/ci_deploy_operator_federation_cidrs.bats.
#
# Usage: bin/bats tests/unit/hack/ci_deploy_operator_replicas.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/operator_chart'

DEPLOY_SH="$PROJECT_ROOT/hack/ci-deploy-operator.sh"
CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# helm succeeds. kubectl fails `get mutatingwebhookconfigurations`, so the
# deploy script skips the webhook readiness wait, and succeeds otherwise.
make_stubs() {
  stub_on helm '*'
  stub_on kubectl '*'
  stub_on kubectl 'get mutatingwebhookconfigurations *' --rc 1
}

# run_deploy <tmp>
# Runs the deploy script against the stubs and the stub chart in <tmp>.
# OPERATOR_REPLICAS is inherited from the caller's environment.
run_deploy() {
  local tmp="$1"
  (
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    export OPERATOR="keystone"
    export IMAGE_REPO="ghcr.io/c5c3/keystone-operator"
    export CHART_DIR="$tmp/chart"
    bash "$DEPLOY_SH"
  ) 2>&1
}

# new_tmp
# Starts a case: drops the stubs and the calls of the case before, makes the
# stubs, and sets tmp to a new directory that holds the stub chart.
new_tmp() {
  rm -rf "$BATS_TEST_TMPDIR/stubs"
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs
  make_chart "$tmp/chart"
}

# ---------------------------------------------------------------------------
# Test 1: OPERATOR_REPLICAS=1 renders --set replicas=1
# ---------------------------------------------------------------------------
@test "OPERATOR_REPLICAS=1 adds --set replicas=1" {
  local tmp
  new_tmp

  OPERATOR_REPLICAS=1 run run_deploy "$tmp"

  assert_eq "deploy exits 0" "0" "$status"
  assert_contains "the banner echoes the count" "$output" "Operator replicas   : 1"
  assert_file_contains_fixed "helm install carries --set replicas=1" \
    "$STUB_DIR/calls/helm" "--set replicas=1"
}

# ---------------------------------------------------------------------------
# Test 2: an unset knob keeps the chart default
# ---------------------------------------------------------------------------
@test "unset OPERATOR_REPLICAS adds no replicas flag" {
  local tmp
  new_tmp

  unset OPERATOR_REPLICAS
  run run_deploy "$tmp"

  assert_eq "deploy exits 0" "0" "$status"
  assert_contains "the banner names the chart default" "$output" \
    "Operator replicas   : <chart default>"
  assert_file_matches "helm install still runs" "$STUB_DIR/calls.log" "helm install"
  assert_file_not_matches "no replicas flag is passed" "$STUB_DIR/calls.log" "replicas="
}

# ---------------------------------------------------------------------------
# Test 3: a count that is not a positive integer exits 1 before any apply
# ---------------------------------------------------------------------------
@test "replicas invalid" {
  local value
  for value in 0 two; do
    echo "Test: OPERATOR_REPLICAS=${value} is rejected"
    local tmp
    new_tmp

    OPERATOR_REPLICAS="$value" run run_deploy "$tmp"

    assert_eq "deploy exits 1" "1" "$status"
    assert_contains "the ::error:: line names the value" "$output" \
      "::error::OPERATOR_REPLICAS='${value}' is not a positive integer"
    assert_file_not_matches "helm install never runs" "$STUB_DIR/calls.log" "helm install"
    assert_file_not_matches "no CRD is applied" "$STUB_DIR/calls.log" "apply"
  done
}

# ---------------------------------------------------------------------------
# Test 4: the e2e-controlplane, e2e-chaos-random and e2e-orders-multicluster
# jobs run one replica per operator
# ---------------------------------------------------------------------------
@test "e2e-controlplane, e2e-chaos-random and e2e-orders-multicluster set OPERATOR_REPLICAS=1" {
  require_tool yq
  local job
  for job in e2e-controlplane e2e-chaos-random e2e-orders-multicluster; do
    soft assert_eq "the job-level env of ${job} sets OPERATOR_REPLICAS to 1" "1" \
      "$(yq ".jobs[\"${job}\"].env.OPERATOR_REPLICAS" "$(job_workflow "${job}")")"
  done
  # ci.yaml and every workflow it calls, so a job moved into one is still seen.
  assert_eq "no other job sets OPERATOR_REPLICAS" "e2e-chaos-random,e2e-controlplane,e2e-orders-multicluster" \
    "$(ci_workflows | while read -r wf; do
         yq '.jobs | to_entries[] | select(.value.env.OPERATOR_REPLICAS != null) | .key' "$wf"
       done | LC_ALL=C sort | paste -sd, -)"
}
