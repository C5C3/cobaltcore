#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the DEFAULT_IMAGE_PULL_POLICY knob of hack/ci-deploy-operator.sh with
# a stubbed PATH:
#   - an unset knob adds --set controller.defaultImagePullPolicy=IfNotPresent
#     to the `helm install` argv and echoes the value in the banner;
#   - DEFAULT_IMAGE_PULL_POLICY=Always passes Always;
#   - DEFAULT_IMAGE_PULL_POLICY=bogus exits 1 with an ::error:: line before
#     kubectl or helm is called;
#   - a chart whose values.schema.json lacks the key, and a chart without a
#     values.schema.json, get no such --set, and the script does not fail;
#   - every chainsaw file that installs an operator chart with
#     image.pullPolicy=Never, and each of the nine network-policy-egress values
#     files, also sets controller.defaultImagePullPolicy to IfNotPresent, so a
#     second operator release that wins the leader election keeps the
#     workloads on the images CI loaded into kind.
#
# Follows tests/unit/hack/ci_deploy_operator_replicas.bats.
#
# Usage: bin/bats tests/unit/hack/ci_deploy_operator_default_pull_policy.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_SH="$PROJECT_ROOT/hack/ci-deploy-operator.sh"
# The Helm values files of the network-policy-egress suites, relative to
# PROJECT_ROOT and sorted.
VALUES_FILES="tests/e2e/barbican-operator/network-policy-egress/00-install-operator.yaml
tests/e2e/cinder-operator/network-policy-egress/00-install-operator.yaml
tests/e2e/glance-operator/network-policy-egress/00-install-operator.yaml
tests/e2e/horizon-operator/network-policy-egress/00-install-operator.yaml
tests/e2e/keystone-operator/network-policy-egress/00-install-operator.yaml
tests/e2e/neutron-operator/network-policy-egress/00-install-operator.yaml
tests/e2e/nova-operator/network-policy-egress/00-install-operator.yaml
tests/e2e/ovn-operator/network-policy-egress/00-install-operator.yaml
tests/e2e/placement-operator/network-policy-egress/00-install-operator.yaml"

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

# make_chart <dir> <schema>
# A minimal stub chart with a crds/ directory. <schema> selects its
# values.schema.json: "with-key" names controller.defaultImagePullPolicy,
# "without-key" is a schema that predates it, and "none" writes no file.
make_chart() {
  local dir="$1" schema="$2"
  mkdir -p "$dir/crds"
  printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n' \
    >"$dir/crds/dummy.yaml"
  case "$schema" in
    with-key)
      printf '{"properties":{"controller":{"properties":{"maxConcurrentReconciles":{},"defaultImagePullPolicy":{}}}}}\n' \
        >"$dir/values.schema.json"
      ;;
    without-key)
      printf '{"properties":{"controller":{"properties":{"maxConcurrentReconciles":{}}}}}\n' \
        >"$dir/values.schema.json"
      ;;
    none) ;;
  esac
}

# run_deploy <tmp>
# Runs the deploy script against the stubs and the stub chart in <tmp>.
# DEFAULT_IMAGE_PULL_POLICY is inherited from the caller's environment.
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

# new_tmp <schema>
# Starts a case: drops the stubs and the calls of the case before, makes the
# stubs, and sets tmp to a new directory that holds the stub chart.
new_tmp() {
  rm -rf "$BATS_TEST_TMPDIR/stubs"
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs
  make_chart "$tmp/chart" "$1"
}

# ---------------------------------------------------------------------------
# Test 1: an unset knob passes IfNotPresent
# ---------------------------------------------------------------------------
@test "unset DEFAULT_IMAGE_PULL_POLICY passes IfNotPresent" {
  local tmp
  new_tmp with-key

  unset DEFAULT_IMAGE_PULL_POLICY
  run run_deploy "$tmp"

  assert_eq "deploy exits 0" "0" "$status"
  assert_contains "the banner echoes the value" "$output" "Image pull policy   : IfNotPresent"
  assert_file_contains_fixed "helm install carries the IfNotPresent default" \
    "$STUB_DIR/calls/helm" "--set controller.defaultImagePullPolicy=IfNotPresent"
}

# ---------------------------------------------------------------------------
# Test 2: an explicit value is passed through
# ---------------------------------------------------------------------------
@test "DEFAULT_IMAGE_PULL_POLICY=Always passes Always" {
  local tmp
  new_tmp with-key

  DEFAULT_IMAGE_PULL_POLICY=Always run run_deploy "$tmp"

  assert_eq "deploy exits 0" "0" "$status"
  assert_contains "the banner echoes the value" "$output" "Image pull policy   : Always"
  assert_file_contains_fixed "helm install carries Always" \
    "$STUB_DIR/calls/helm" "--set controller.defaultImagePullPolicy=Always"
  assert_file_not_matches "IfNotPresent is not passed" "$STUB_DIR/calls.log" "defaultImagePullPolicy=IfNotPresent"
}

# ---------------------------------------------------------------------------
# Test 3: an unknown value exits 1 before anything is applied
# ---------------------------------------------------------------------------
@test "pull policy invalid" {
  local value
  for value in bogus always; do
    echo "Test: DEFAULT_IMAGE_PULL_POLICY=${value} is rejected"
    local tmp
    new_tmp with-key

    DEFAULT_IMAGE_PULL_POLICY="$value" run run_deploy "$tmp"

    assert_eq "deploy exits 1" "1" "$status"
    assert_contains "the ::error:: line names the value" "$output" \
      "::error::DEFAULT_IMAGE_PULL_POLICY='${value}' is not one of Always, IfNotPresent, Never"
    assert_eq "helm is never called" "" "$(stub_calls helm)"
    assert_eq "kubectl is never called" "" "$(stub_calls kubectl)"
  done
}

# ---------------------------------------------------------------------------
# Test 4: a chart without the key installs unchanged
# ---------------------------------------------------------------------------
@test "chart without key" {
  local schema
  for schema in without-key none; do
    echo "Test: a chart with schema '${schema}' gets no defaultImagePullPolicy"
    local tmp
    new_tmp "$schema"

    unset DEFAULT_IMAGE_PULL_POLICY
    run run_deploy "$tmp"

    assert_eq "deploy exits 0" "0" "$status"
    assert_contains "the banner says the chart has no such value" "$output" \
      "Image pull policy   : <chart has no such value>"
    assert_file_matches "helm install still runs" "$STUB_DIR/calls.log" "helm install"
    assert_file_not_matches "no defaultImagePullPolicy is passed" "$STUB_DIR/calls.log" "defaultImagePullPolicy"
    assert_not_contains "no error about the missing file" "$output" "No such file"
  done
}

# ---------------------------------------------------------------------------
# Test 5: the chainsaw install sites carry the default too
# ---------------------------------------------------------------------------
@test "every chainsaw operator install sets defaultImagePullPolicy IfNotPresent" {
  local files file count=0
  files="$(cd "$PROJECT_ROOT" && grep -rlE 'image\.pullPolicy=Never' tests/e2e* | sort)"
  for file in $files; do
    count=$((count + 1))
    soft assert_file_contains_fixed "$file sets the operator default" \
      "$PROJECT_ROOT/$file" "--set controller.defaultImagePullPolicy=IfNotPresent"
  done
  assert_gte "the scan finds chainsaw files that install an operator chart with --set" "$count" "1"

  for file in $VALUES_FILES; do
    soft assert_file_matches "$file names image.pullPolicy" \
      "$PROJECT_ROOT/$file" "^  pullPolicy: Never"
    soft assert_file_matches "$file sets the operator default" \
      "$PROJECT_ROOT/$file" "^  defaultImagePullPolicy: IfNotPresent"
  done
  # A Helm values file nests pullPolicy two spaces under the top-level image
  # key; a CR fixture nests spec.image.pullPolicy deeper.
  assert_eq "no other values file names an operator image.pullPolicy" \
    "$(tr '\n' ' ' <<<"$VALUES_FILES" | sed 's/ $//')" \
    "$(cd "$PROJECT_ROOT" && grep -rlE '^  pullPolicy: Never$' tests/e2e* | sort | tr '\n' ' ' | sed 's/ $//')"
}
