#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-generate-build-matrix.sh derives the build matrices from
# releases/*/source-refs.yaml and honours the optional SERVICES filter:
#   - SERVICES unset or "all" keeps every {service, release} pair, which is what
#     the push path publishes;
#   - a list keeps that service's pairs across every release, because the
#     matrices are per service and per release, not per release alone;
#   - the empty string keeps none, leaving {"include":[]} for the jobs that
#     gate on has-services, while the Tempest matrices stay full;
#   - an unknown name exits 1 before a single matrix line is written, so a typo
#     in the resolver's service list cannot show up as a silently missing leg;
#   - a tree without releases/ keeps its ::error:: and its six empty outputs;
#   - the two nova-compute outputs follow the nova pairs that survive SERVICES,
#     on the same platforms as the build matrix, and are empty ([] and
#     {"include":[]}) whenever no nova pair does.
#
# Usage: bin/bats tests/unit/hack/ci_generate_build_matrix.bats

load '../../lib/bats/common'

MATRIX_SH="$PROJECT_ROOT/hack/ci-generate-build-matrix.sh"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# run_matrix <dir> [ENV=value ...]
# Runs the generator with <dir> as its working directory and GITHUB_OUTPUT
# unset, so it only prints to stdout. Stores the combined stdout/stderr in
# OUTPUT and the exit status in RC.
run_matrix() {
  local dir="$1"
  shift
  RC=0
  OUTPUT="$(cd "$dir" && env -u GITHUB_OUTPUT -u SERVICES \
    GITHUB_EVENT_NAME=pull_request "$@" bash "$MATRIX_SH" 2>&1)" || RC=$?
}

# assert_output <description> <key> <expected-value>
# Compares one whole output line, so `matrix=` never matches `build-matrix=`.
assert_output() {
  local description="$1" key="$2" expected="$3"
  assert_eq "$description" "${key}=${expected}" "$(grep -E "^${key}=" <<<"$OUTPUT")"
}

# A tree with two releases: glance and keystone in both, neutron in one only.
# The asymmetry catches a filter that drops a pair by release instead of by
# service.
make_tree() {
  local tree="$TMP_DIR/tree"
  mkdir -p "$tree/releases/2025.2" "$tree/releases/2026.1"
  printf 'keystone:\n  ref: a\nglance:\n  ref: b\n' \
    >"$tree/releases/2025.2/source-refs.yaml"
  printf 'keystone:\n  ref: a\nglance:\n  ref: b\nneutron:\n  ref: c\n' \
    >"$tree/releases/2026.1/source-refs.yaml"
  echo "$tree"
}

# A tree with nova and glance in both releases, for the nova-compute outputs.
make_nova_tree() {
  local tree="$TMP_DIR/nova-tree"
  mkdir -p "$tree/releases/2025.2" "$tree/releases/2026.1"
  printf 'nova:\n  ref: a\nglance:\n  ref: b\n' \
    >"$tree/releases/2025.2/source-refs.yaml"
  printf 'nova:\n  ref: c\nglance:\n  ref: d\n' \
    >"$tree/releases/2026.1/source-refs.yaml"
  echo "$tree"
}

FULL_MATRIX='{"include":[{"service":"keystone","release":"2025.2"},{"service":"glance","release":"2025.2"},{"service":"keystone","release":"2026.1"},{"service":"glance","release":"2026.1"},{"service":"neutron","release":"2026.1"}]}'
GLANCE_MATRIX='{"include":[{"service":"glance","release":"2025.2"},{"service":"glance","release":"2026.1"}]}'
GLANCE_BUILD_MATRIX='{"include":[{"service":"glance","release":"2025.2","platform":"linux/amd64","runner":"ubuntu-latest"},{"service":"glance","release":"2026.1","platform":"linux/amd64","runner":"ubuntu-latest"}]}'
FULL_TEMPEST_RELEASES='{"include":[{"release":"2025.2"},{"release":"2026.1"}]}'
FULL_TEMPEST_MATRIX='{"include":[{"release":"2025.2","platform":"linux/amd64","runner":"ubuntu-latest"},{"release":"2026.1","platform":"linux/amd64","runner":"ubuntu-latest"}]}'
COMPUTE_RELEASES='["2025.2","2026.1"]'
COMPUTE_PR_BUILD_MATRIX='{"include":[{"release":"2025.2","platform":"linux/amd64","runner":"ubuntu-latest"},{"release":"2026.1","platform":"linux/amd64","runner":"ubuntu-latest"}]}'
COMPUTE_PUSH_BUILD_MATRIX='{"include":[{"release":"2025.2","platform":"linux/amd64","runner":"ubuntu-latest"},{"release":"2025.2","platform":"linux/arm64","runner":"ubuntu-24.04-arm"},{"release":"2026.1","platform":"linux/amd64","runner":"ubuntu-latest"},{"release":"2026.1","platform":"linux/arm64","runner":"ubuntu-24.04-arm"}]}'

# ---------------------------------------------------------------------------
# Test 1: SERVICES unset and SERVICES=all both keep every pair
# ---------------------------------------------------------------------------
@test "SERVICES unset and SERVICES=all keep every {service, release} pair" {
  require_tool yq jq

  local tree
  tree="$(make_tree)"

  run_matrix "$tree"
  assert_eq "generator exits 0 with SERVICES unset" "0" "$RC"
  assert_output "SERVICES unset keeps all five pairs" matrix "$FULL_MATRIX"
  assert_output "SERVICES unset keeps the full Tempest matrix" \
    tempest-matrix "$FULL_TEMPEST_MATRIX"
  # make_tree has no nova key, so no nova-compute leg runs.
  assert_output "a tree without nova has no nova-compute release" \
    nova-compute-releases '[]'
  assert_output "a tree without nova has an empty nova-compute build matrix" \
    nova-compute-build-matrix '{"include":[]}'

  local unset_output="$OUTPUT"

  run_matrix "$tree" SERVICES=all
  assert_eq "generator exits 0 with SERVICES=all" "0" "$RC"
  assert_eq "SERVICES=all prints what SERVICES unset prints" \
    "$unset_output" "$OUTPUT"
  assert_output "SERVICES=all keeps all five pairs" matrix "$FULL_MATRIX"
}

# ---------------------------------------------------------------------------
# Test 2: a service list filters both service matrices, and nothing else
# ---------------------------------------------------------------------------
@test "SERVICES=glance keeps the Glance pairs across every release" {
  require_tool yq jq

  local tree
  tree="$(make_tree)"

  run_matrix "$tree" SERVICES=glance

  assert_eq "generator exits 0" "0" "$RC"
  assert_output "matrix holds both Glance pairs" matrix "$GLANCE_MATRIX"
  assert_output "build-matrix holds both Glance pairs" \
    build-matrix "$GLANCE_BUILD_MATRIX"
  assert_output "the Tempest matrix is not filtered" \
    tempest-matrix "$FULL_TEMPEST_MATRIX"
  assert_output "the Tempest release matrix is not filtered" \
    tempest-release-matrix "$FULL_TEMPEST_RELEASES"
}

# ---------------------------------------------------------------------------
# Test 3: the empty string empties the service matrices, successfully
# ---------------------------------------------------------------------------
@test "SERVICES='' yields empty service matrices and exits 0" {
  require_tool yq jq

  local tree
  tree="$(make_nova_tree)"

  run_matrix "$tree" SERVICES=

  assert_eq "generator exits 0" "0" "$RC"
  assert_output "matrix is empty" matrix '{"include":[]}'
  assert_output "build-matrix is empty" build-matrix '{"include":[]}'
  assert_output "nova-compute-releases is empty" nova-compute-releases '[]'
  assert_output "nova-compute-build-matrix is empty" \
    nova-compute-build-matrix '{"include":[]}'
  assert_output "the Tempest matrix stays full" \
    tempest-matrix "$FULL_TEMPEST_MATRIX"
  assert_output "the Tempest release matrix stays full" \
    tempest-release-matrix "$FULL_TEMPEST_RELEASES"
}

# ---------------------------------------------------------------------------
# Test 4: an unknown service fails before any matrix is written
# ---------------------------------------------------------------------------
@test "an unknown name in SERVICES exits 1 with no matrix line" {
  require_tool yq jq

  local tree
  tree="$(make_tree)"

  run_matrix "$tree" SERVICES="glance nova"

  assert_eq "generator exits 1" "1" "$RC"
  assert_contains "the annotation names the unknown service" \
    "$OUTPUT" "::error::Unknown service 'nova' in SERVICES"
  assert_not_contains "no matrix line is written" "$OUTPUT" "matrix="
  assert_not_contains "the known service does not leak into the output" \
    "$OUTPUT" "glance\",\"release"
}

# ---------------------------------------------------------------------------
# Test 5: a tree without releases/ keeps its error and its empty matrices
# ---------------------------------------------------------------------------
@test "a tree without releases/ emits empty matrices and exits 0" {
  require_tool yq jq

  local tree="$TMP_DIR/empty"
  mkdir -p "$tree"

  run_matrix "$tree"

  assert_eq "generator exits 0" "0" "$RC"
  assert_contains "the annotation names the missing directory" \
    "$OUTPUT" "::error::No release directories found under releases/"
  assert_output "matrix is empty" matrix '{"include":[]}'
  assert_output "build-matrix is empty" build-matrix '{"include":[]}'
  assert_output "tempest-matrix is empty" tempest-matrix '{"include":[]}'
  assert_output "tempest-release-matrix is empty" \
    tempest-release-matrix '{"include":[]}'
  assert_output "nova-compute-releases is empty" nova-compute-releases '[]'
  assert_output "nova-compute-build-matrix is empty" \
    nova-compute-build-matrix '{"include":[]}'
}

# ---------------------------------------------------------------------------
# Test 6: the nova-compute outputs follow the nova pairs
# ---------------------------------------------------------------------------
@test "the nova-compute outputs follow the nova pairs that survive SERVICES" {
  require_tool yq jq

  local tree
  tree="$(make_nova_tree)"

  # A pull request builds amd64 only, like the service build matrix.
  run_matrix "$tree"
  assert_eq "generator exits 0 on a pull request" "0" "$RC"
  assert_output "both nova releases are nova-compute releases" \
    nova-compute-releases "$COMPUTE_RELEASES"
  assert_output "a pull request builds both releases on linux/amd64 only" \
    nova-compute-build-matrix "$COMPUTE_PR_BUILD_MATRIX"

  # A push adds the arm64 leg the published manifest needs.
  run_matrix "$tree" GITHUB_EVENT_NAME=push
  assert_eq "generator exits 0 on a push" "0" "$RC"
  assert_output "a push builds both releases on both platforms" \
    nova-compute-build-matrix "$COMPUTE_PUSH_BUILD_MATRIX"

  # A pull request that leaves nova alone builds no compute image.
  run_matrix "$tree" SERVICES=glance
  assert_output "SERVICES=glance leaves no nova-compute release" \
    nova-compute-releases '[]'
  assert_output "SERVICES=glance leaves an empty nova-compute build matrix" \
    nova-compute-build-matrix '{"include":[]}'

  run_matrix "$tree" SERVICES=nova
  assert_output "SERVICES=nova keeps both nova-compute releases" \
    nova-compute-releases "$COMPUTE_RELEASES"

  # The upstream error path writes nothing, the nova-compute lines included.
  run_matrix "$tree" SERVICES=bogus
  assert_eq "generator exits 1 on an unknown service" "1" "$RC"
  assert_contains "the annotation names the unknown service" \
    "$OUTPUT" "::error::Unknown service 'bogus' in SERVICES"
  assert_not_contains "no nova-compute line is written" "$OUTPUT" "nova-compute-"
}
