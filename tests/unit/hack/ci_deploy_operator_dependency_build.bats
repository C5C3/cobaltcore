#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the `helm dependency build` gating in hack/ci-deploy-operator.sh with a
# stubbed PATH:
#   - a pulled chart (CHART_DIR set) with a populated charts/ skips the build,
#     because its file:// dependency path does not resolve outside the repo;
#   - the in-repo chart (CHART_DIR unset) always runs `helm dependency build`
#     even when charts/ is already populated, so a stale vendored copy left by a
#     previous local run is re-built instead of silently reused;
#   - a pulled chart with an empty/absent charts/ still runs the build.
#
# It also pins the CRD install to server-side apply: a client-side apply fails
# on the Nova and Cinder CRDs with "metadata.annotations: Too long".
#
# The in-repo case is the regression guard: before the CHART_DIR gate, a
# populated charts/ alone was enough to skip the build for the in-repo chart.
#
# Follows tests/unit/hack/ci_fetch_released_operator.bats.
#
# Usage: bin/bats tests/unit/hack/ci_deploy_operator_dependency_build.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_SH="$PROJECT_ROOT/hack/ci-deploy-operator.sh"
INREPO_CHART="$PROJECT_ROOT/operators/keystone/helm/keystone-operator"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# Declares the helm/kubectl stubs. The helm stub always succeeds. The
# kubectl stub returns non-zero for `get mutatingwebhookconfigurations`
# so the deploy script skips the webhook readiness wait (and its sleeps), and
# succeeds for everything else.
make_stubs() {
  stub_on helm '*'
  stub_on kubectl '*'
  stub_on kubectl 'get mutatingwebhookconfigurations *' --rc 1
}

# make_chart <dir>
# Materialises a minimal pulled-style chart under <dir>: a crds/ directory (the
# deploy script runs `kubectl apply --server-side --force-conflicts -f
# <chart>/crds/`) and, when POPULATE_CHARTS is set, a vendored subchart under
# charts/.
make_chart() {
  local dir="$1"
  mkdir -p "$dir/crds"
  printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n' \
    >"$dir/crds/dummy.yaml"
  if [ "${POPULATE_CHARTS:-}" = "1" ]; then
    mkdir -p "$dir/charts"
    : >"$dir/charts/operator-library-0.0.0.tgz"
  fi
}

# cleanup_inrepo_charts <created_flag> <charts_dir>
# Removes the marker (and the charts/ dir) only when this test created them, so
# a real vendored copy is never clobbered.
cleanup_inrepo_charts() {
  if [ "${1:-}" = "1" ]; then
    rm -f "$2/.ci-deploy-operator-test-marker"
    rmdir "$2" 2>/dev/null || true
  fi
}

# The in-repo chart test sets created_charts to 1 when it makes the marker.
teardown() {
  cleanup_inrepo_charts "${created_charts:-}" "$INREPO_CHART/charts"
  common_teardown
}

# run_deploy
# Runs the deploy script with the stub dir prepended to PATH. CHART_DIR
# (optional) is inherited from the caller's environment so callers can select
# the pulled-chart vs in-repo path via a `CHART_DIR=... run_deploy ...` prefix.
run_deploy() {
  (
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    export OPERATOR="keystone"
    export IMAGE_REPO="ghcr.io/c5c3/keystone-operator"
    bash "$DEPLOY_SH"
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: pulled chart (CHART_DIR set) with vendored charts/ skips the build
# ---------------------------------------------------------------------------
@test "pulled chart with vendored charts/ skips dependency build" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  make_stubs
  POPULATE_CHARTS=1 make_chart "$tmp/chart"

  CHART_DIR="$tmp/chart" run run_deploy

  assert_eq "deploy exits 0 for a pulled chart" "0" "$status"
  assert_contains "deploy logs the skip for the pulled chart" "$output" \
    "skipping dependency build"
  assert_file_not_matches "helm dependency build is NOT invoked for the pulled chart" \
    "$STUB_DIR/calls.log" "dependency build"
}

# ---------------------------------------------------------------------------
# Test 2: in-repo chart (CHART_DIR unset) rebuilds even with populated charts/
#
# Regression guard: the in-repo chart's charts/ is gitignored and vendored on
# demand, so on a developer re-run it can be populated. The old presence-only
# check skipped the build here, silently reusing a possibly-stale copy. Ensure
# charts/ is populated for the duration of this test (create+clean only when it
# was absent, to avoid clobbering a real vendored copy).
# ---------------------------------------------------------------------------
@test "in-repo chart rebuilds dependencies even when charts/ is populated" {
  # Not local, so teardown sees it.
  created_charts=0
  if [ ! -d "$INREPO_CHART/charts" ] || [ -z "$(ls -A "$INREPO_CHART/charts" 2>/dev/null)" ]; then
    mkdir -p "$INREPO_CHART/charts"
    : >"$INREPO_CHART/charts/.ci-deploy-operator-test-marker"
    created_charts=1
  fi

  make_stubs

  # CHART_DIR intentionally unset: the deploy script falls back to the in-repo
  # chart path and must run `helm dependency build` unconditionally.
  unset CHART_DIR
  run run_deploy

  assert_eq "deploy exits 0 for the in-repo chart" "0" "$status"
  assert_file_matches "helm dependency build IS invoked for the in-repo chart" \
    "$STUB_DIR/calls/helm" "dependency build"
}

# ---------------------------------------------------------------------------
# Test 3: pulled chart (CHART_DIR set) with an empty charts/ still builds
# ---------------------------------------------------------------------------
@test "pulled chart with an empty charts/ still runs dependency build" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  make_stubs
  make_chart "$tmp/chart" # POPULATE_CHARTS unset -> no charts/ vendored

  CHART_DIR="$tmp/chart" run run_deploy

  assert_eq "deploy exits 0 for a pulled chart without vendored deps" "0" "$status"
  assert_file_matches "helm dependency build IS invoked when charts/ is empty" \
    "$STUB_DIR/calls/helm" "dependency build"
}

# ---------------------------------------------------------------------------
# Test 4: the chart's CRDs are installed with server-side apply
#
# Client-side apply stores the whole object in an annotation capped at 262,144
# bytes, which the Nova and Cinder CRDs exceed. The e2e legs are the only other
# place a revert to a plain `kubectl apply -f` would show.
# ---------------------------------------------------------------------------
@test "CRDs are installed with server-side apply" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  make_stubs
  make_chart "$tmp/chart"

  CHART_DIR="$tmp/chart" run run_deploy

  assert_eq "deploy exits 0 for a pulled chart" "0" "$status"
  assert_file_contains_fixed "CRDs are applied server-side with --force-conflicts" \
    "$STUB_DIR/calls.log" "kubectl apply --server-side --force-conflicts -f $tmp/chart/crds/"
}
