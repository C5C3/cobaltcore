#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the HELM_UPGRADE option of hack/ci-deploy-operator.sh with a stubbed
# PATH:
#   - HELM_UPGRADE=true runs `helm upgrade <op>-operator` with the --set list an
#     install gets and without --create-namespace, after the server-side CRD
#     apply;
#   - an unset HELM_UPGRADE and HELM_UPGRADE=false both run `helm install ...
#     --create-namespace`;
#   - HELM_UPGRADE=yes exits 1 with an ::error:: line before anything is
#     applied;
#   - an upgrade of barbican re-passes the TokenRequest grant of
#     BARBICAN_SECRET_STORE_GRANTS, which a hand-written `helm upgrade` would
#     drop;
#   - Helm's "has no deployed releases" failure of an upgrade fails the script.
#
# The operator upgrade suites under tests/e2e-operator-upgrade/ upgrade through
# this option, so a dropped --set or a stray --create-namespace would change
# what every suite upgrades to.
#
# Follows tests/unit/hack/ci_deploy_operator_replicas.bats.
#
# Usage: bin/bats tests/unit/hack/ci_deploy_operator_helm_upgrade.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/operator_chart'

DEPLOY_SH="$PROJECT_ROOT/hack/ci-deploy-operator.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# Declares the helm and kubectl stubs. helm succeeds by default.
# With HELM_UPGRADE_FAIL=1 an upgrade prints Helm's error for a release that
# does not exist and exits 1. The kubectl stub returns
# non-zero for `get mutatingwebhookconfigurations` so the deploy script skips
# the webhook readiness wait, and succeeds otherwise.
make_stubs() {
  stub_script helm <<'STUB'
if [ "${1:-}" = "upgrade" ] && [ "${HELM_UPGRADE_FAIL:-}" = "1" ]; then
  echo "Error: UPGRADE FAILED: \"$2\" has no deployed releases" >&2
  exit 1
fi
exit 0
STUB

  stub_on kubectl '*'
  stub_on kubectl 'get mutatingwebhookconfigurations *' --rc 1
}

# run_deploy <tmp> [<operator>]
# Runs the deploy script against the stubs and the stub chart in <tmp>.
# HELM_UPGRADE, HELM_UPGRADE_FAIL and BARBICAN_SECRET_STORE_GRANTS are
# inherited from the caller's environment.
run_deploy() {
  local tmp="$1" operator="${2:-keystone}"
  (
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    export OPERATOR="$operator"
    export IMAGE_REPO="ghcr.io/c5c3/${operator}-operator"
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

# release_line <install|upgrade>
# Echoes the first `helm install` or `helm upgrade` line of the call log.
release_line() {
  grep -m1 "^helm $1 " "$STUB_DIR/calls.log" || true
}

# set_args <line>
# Echoes every "--set <value>" pair of a helm argv line, one per line.
set_args() {
  # shellcheck disable=SC2086 # deliberate: split the logged argv
  set -- $1
  while [ $# -gt 0 ]; do
    if [ "$1" = "--set" ] && [ $# -gt 1 ]; then
      echo "--set $2"
      shift
    fi
    shift
  done
}

# ---------------------------------------------------------------------------
# Test 1: HELM_UPGRADE=true upgrades with the install's --set list
# ---------------------------------------------------------------------------
@test "HELM_UPGRADE=true runs helm upgrade with the install's arguments" {
  local tmp upgrade install
  new_tmp
  (unset HELM_UPGRADE; run_deploy "$tmp") >/dev/null
  install="$(release_line install)"

  new_tmp
  HELM_UPGRADE=true run run_deploy "$tmp"

  assert_eq "deploy exits 0" "0" "$status"
  assert_contains "the banner names the mode" "$output" "Helm upgrade        : true"
  upgrade="$(release_line upgrade)"
  assert_starts_with "helm upgrade targets the keystone-operator release" "$upgrade" \
    "helm upgrade keystone-operator $tmp/chart/ --namespace keystone-system"
  assert_not_contains "the upgrade passes no --create-namespace" "$upgrade" "--create-namespace"
  assert_file_not_matches "no helm install runs" "$STUB_DIR/calls.log" "^helm install"
  assert_not_empty "the install run passes --set arguments" "$(set_args "$install")"
  assert_eq "the upgrade passes the --set arguments the install passes" \
    "$(set_args "$install")" "$(set_args "$upgrade")"
  assert_contains "the upgrade waits like the install" "$upgrade" "--wait --timeout 120s"

  local apply_at upgrade_at
  apply_at="$(grep -n -m1 '^kubectl apply --server-side' "$STUB_DIR/calls.log" | cut -d: -f1)"
  upgrade_at="$(grep -n -m1 '^helm upgrade ' "$STUB_DIR/calls.log" | cut -d: -f1)"
  assert_not_empty "the CRDs are applied server-side" "$apply_at"
  if [ -n "$apply_at" ] && [ -n "$upgrade_at" ] && [ "$apply_at" -lt "$upgrade_at" ]; then
    assert_eq "the CRD apply runs before the helm upgrade" "yes" "yes"
  else
    assert_eq "the CRD apply runs before the helm upgrade" "yes" \
      "no (apply at line '${apply_at}', upgrade at line '${upgrade_at}')"
  fi
}

# ---------------------------------------------------------------------------
# Test 2: unset and false both install with --create-namespace
# ---------------------------------------------------------------------------
@test "install mode" {
  local form
  for form in unset false; do
    echo "Test: HELM_UPGRADE ${form} runs helm install --create-namespace"
    local tmp
    new_tmp

    if [ "$form" = "unset" ]; then
      unset HELM_UPGRADE
      run run_deploy "$tmp"
    else
      HELM_UPGRADE=false run run_deploy "$tmp"
    fi

    assert_eq "deploy exits 0" "0" "$status"
    assert_contains "the banner names the mode" "$output" "Helm upgrade        : false"
    assert_contains "helm install creates the namespace" \
      "$(release_line install)" "--namespace keystone-system --create-namespace"
    assert_file_not_matches "no helm upgrade runs" "$STUB_DIR/calls.log" "^helm upgrade"
  done
}

# ---------------------------------------------------------------------------
# Test 3: any other value exits 1 before anything is applied
# ---------------------------------------------------------------------------
@test "HELM_UPGRADE=yes is rejected before anything is applied" {
  local tmp
  new_tmp

  HELM_UPGRADE=yes run run_deploy "$tmp"

  assert_eq "deploy exits 1" "1" "$status"
  assert_contains "the ::error:: line names the value" "$output" \
    "::error::HELM_UPGRADE must be true or false (got: 'yes')"
  assert_eq "kubectl is never called" "" "$(stub_calls kubectl)"
  assert_eq "helm is never called" "" "$(stub_calls helm)"
}

# ---------------------------------------------------------------------------
# Test 4: a barbican upgrade keeps the TokenRequest grant
# ---------------------------------------------------------------------------
@test "a barbican upgrade re-passes BARBICAN_SECRET_STORE_GRANTS" {
  local tmp
  new_tmp

  HELM_UPGRADE=true BARBICAN_SECRET_STORE_GRANTS=openstack=openbao-instance-provisioner \
    run run_deploy "$tmp" barbican

  assert_eq "deploy exits 0" "0" "$status"
  assert_contains "the helm upgrade line carries the grant" \
    "$(release_line upgrade)" \
    "--set rbac.secretStoreNamespaces.openstack={openbao-instance-provisioner}"
}

# ---------------------------------------------------------------------------
# Test 5: Helm's failure of an upgrade without a release fails the script
# ---------------------------------------------------------------------------
@test "an upgrade of a release that does not exist exits non-zero" {
  local tmp
  new_tmp

  HELM_UPGRADE=true HELM_UPGRADE_FAIL=1 run run_deploy "$tmp"

  assert_nonzero_exit "deploy exits non-zero" "$status"
  assert_contains "Helm's error reaches the log" "$output" \
    'Error: UPGRADE FAILED: "keystone-operator" has no deployed releases'
  assert_file_not_matches "the webhook wait never runs" "$STUB_DIR/calls.log" \
    "get mutatingwebhookconfigurations"
}
