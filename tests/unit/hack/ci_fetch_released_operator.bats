#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-fetch-released-operator.sh with stubbed helm, docker and kind
# on PATH and a scratch pin file behind BASELINE_FILE:
#   - the chart and the image of the pinned version are pulled for the named
#     operator, and chart_dir and image_tag reach GITHUB_OUTPUT;
#   - a pin equal to the checkout's Chart.yaml version prints the ::notice::
#     that it still moves, and a lower pin prints that it is frozen;
#   - a missing or malformed OPERATOR and a missing, empty or non-X.Y.Z pin
#     fail before anything is pulled;
#   - a failed chart pull, a pulled chart of another version and a missing
#     image each fail with their own ::error:: line;
#   - a re-run clears the chart directory a previous run left.
#
# Usage: bin/bats tests/unit/hack/ci_fetch_released_operator.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

FETCH_SH="$PROJECT_ROOT/hack/ci-fetch-released-operator.sh"
GLANCE_CHART_DIR="$PROJECT_ROOT/_output/operator-upgrade/glance-operator"

setup_file() {
  # The script pulls the glance chart into GLANCE_CHART_DIR, a fixed directory
  # of the checkout, so two tests at once would clear each other's chart.
  # shellcheck disable=SC2034 # read by bats after setup_file
  BATS_NO_PARALLELIZE_WITHIN_FILE=true
}

setup() {
  make_stubs
}

teardown() {
  rm -rf "$GLANCE_CHART_DIR"
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# Declares the helm, docker and kind stubs.
# `helm pull` writes <untardir>/<chart>/Chart.yaml with the --version it was
# given, or $PULLED_VERSION when set; HELM_PULL_FAIL=1 makes it print two lines
# and exit 1 instead. `docker pull` prints "manifest unknown" under
# DOCKER_MISSING=1 and a network error under DOCKER_FAIL=1, and exits 1 for
# both. kind succeeds.
make_stubs() {
  stub_script helm <<'STUB'
if [ "${1:-}" = "pull" ]; then
  if [ "${HELM_PULL_FAIL:-}" = "1" ]; then
    echo "pulling the chart"
    echo "Error: boom"
    exit 1
  fi
  ref="$2" version="" untardir=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) version="$2" ;;
      --untardir) untardir="$2" ;;
    esac
    shift
  done
  name="${ref##*/}"
  mkdir -p "$untardir/$name"
  printf 'apiVersion: v2\nname: %s\nversion: %s\n' "$name" "${PULLED_VERSION:-$version}" \
    >"$untardir/$name/Chart.yaml"
  echo "Pulled: $ref:$version"
fi
exit 0
STUB

  stub_script docker <<'STUB'
if [ "${DOCKER_MISSING:-}" = "1" ]; then
  echo "Error response from daemon: manifest unknown"
  exit 1
fi
if [ "${DOCKER_FAIL:-}" = "1" ]; then
  echo "Error response from daemon: Get \"https://ghcr.io/v2/\": dial tcp: i/o timeout"
  exit 1
fi
exit 0
STUB

  stub_on kind '*'
}

# new_tmp — a scratch directory with an empty GITHUB_OUTPUT file.
new_tmp() {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/fetch.XXXXXX")"
  : >"$tmp/gh_output"
  echo "$tmp"
}

# write_pin <file> <version line>
write_pin() {
  printf '# scratch pin\n%s\n' "$2" >"$1"
}

# run_fetch <tmp> [ENV=value ...]
# Runs the fetch script with the stubs prepended to PATH (so coreutils
# still resolve), GITHUB_OUTPUT inside <tmp>, OPERATOR=glance and
# BASELINE_FILE=<tmp>/baseline.yaml unless the arguments override them. Echoes
# combined stdout/stderr; returns the script's exit status.
run_fetch() {
  local tmp="$1"
  shift
  (
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    export GITHUB_OUTPUT="$tmp/gh_output"
    export OPERATOR=glance
    export BASELINE_FILE="$tmp/baseline.yaml"
    for assignment in "$@"; do
      # shellcheck disable=SC2163 # deliberate: export the NAME=value argument
      export "$assignment"
    done
    bash "$FETCH_SH"
  ) 2>&1
}

# glance_chart_version — the version the checkout's glance Chart.yaml names.
glance_chart_version() {
  grep -E '^version:' "$PROJECT_ROOT/operators/glance/helm/glance-operator/Chart.yaml" |
    head -1 | awk '{print $2}' | tr -d '"'
}

# ---------------------------------------------------------------------------
# Test 1: the pinned chart and image are pulled, and both outputs are written
# ---------------------------------------------------------------------------
@test "OPERATOR=glance with a 0.6.0 pin pulls the pinned chart and image" {
  local tmp
  tmp="$(new_tmp)"
  write_pin "$tmp/baseline.yaml" 'version: "0.6.0"'

  run run_fetch "$tmp"

  assert_eq "fetch exits 0" "0" "$status"
  assert_file_contains_fixed "helm pulls the pinned chart" "$STUB_DIR/calls.log" \
    "helm pull oci://ghcr.io/c5c3/charts/glance-operator --version 0.6.0 --untar --untardir _output/operator-upgrade"
  assert_file_contains_fixed "docker pulls the pinned image" "$STUB_DIR/calls.log" \
    "docker pull ghcr.io/c5c3/glance-operator:0.6.0"
  assert_file_contains_fixed "kind loads the pinned image" "$STUB_DIR/calls.log" \
    "kind load docker-image ghcr.io/c5c3/glance-operator:0.6.0 --name cobaltcore"
  assert_eq "GITHUB_OUTPUT holds chart_dir and image_tag" \
    "chart_dir=_output/operator-upgrade/glance-operator
image_tag=0.6.0" "$(cat "$tmp/gh_output")"
  assert_contains "fetch echoes the resolved chart version" "$output" \
    "Resolved released chart version: 0.6.0"
}

# ---------------------------------------------------------------------------
# Test 2: the freshness line tells a moving pin from a frozen one
# ---------------------------------------------------------------------------
@test "a pin equal to the checkout's Chart.yaml version still moves; a lower one is frozen" {
  local tmp current
  tmp="$(new_tmp)"
  current="$(glance_chart_version)"

  write_pin "$tmp/baseline.yaml" "version: \"${current}\""
  run run_fetch "$tmp"
  assert_contains "the current version prints the ::notice::" "$output" \
    "::notice::baseline glance-operator ${current} is the version main still publishes; its chart and image move with every push until Chart.yaml moves past ${current}"
  assert_not_contains "it does not call the pin frozen" "$output" "is frozen"

  write_pin "$tmp/baseline.yaml" 'version: "0.0.1"'
  run run_fetch "$tmp"
  assert_contains "a lower version is frozen" "$output" \
    "Baseline glance-operator 0.0.1 is frozen (main publishes ${current})"
  assert_not_contains "it prints no ::notice::" "$output" "::notice::"
}

# ---------------------------------------------------------------------------
# Test 3: OPERATOR is required and must be a plain name
# ---------------------------------------------------------------------------
@test "a missing or malformed OPERATOR fails before any call" {
  local tmp
  tmp="$(new_tmp)"
  write_pin "$tmp/baseline.yaml" 'version: "0.6.0"'

  run run_fetch "$tmp" OPERATOR=
  assert_eq "fetch exits 1 without OPERATOR" "1" "$status"
  assert_contains "it names the missing OPERATOR" "$output" "::error::OPERATOR is required (e.g. keystone)"
  assert_eq "the stubs record no call" "" "$(stub_calls)"

  run run_fetch "$tmp" "OPERATOR=Glance;x"
  assert_eq "fetch exits 1 on a malformed OPERATOR" "1" "$status"
  assert_contains "it quotes the malformed value" "$output" \
    "::error::OPERATOR must be lowercase alphanumeric (with hyphens), got 'Glance;x'"
  assert_eq "the stubs still record no call" "" "$(stub_calls)"
}

# ---------------------------------------------------------------------------
# Test 4: a missing, empty or non-X.Y.Z pin fails without pulling
# ---------------------------------------------------------------------------
@test "a missing, empty or non-X.Y.Z pin fails without pulling" {
  local tmp
  tmp="$(new_tmp)"

  run run_fetch "$tmp"
  assert_eq "a missing pin exits 1" "1" "$status"
  assert_contains "it names the missing file" "$output" "::error::no baseline pin at $tmp/baseline.yaml"
  assert_eq "nothing is pulled for a missing pin" "" "$(stub_calls)"

  : >"$tmp/baseline.yaml"
  run run_fetch "$tmp"
  assert_eq "an empty pin exits 1" "1" "$status"
  assert_contains "it names the file without a version" "$output" "::error::$tmp/baseline.yaml has no version"
  assert_eq "nothing is pulled for an empty pin" "" "$(stub_calls)"

  write_pin "$tmp/baseline.yaml" 'version: "latest"'
  run run_fetch "$tmp"
  assert_eq "a non-X.Y.Z pin exits 1" "1" "$status"
  assert_contains "it quotes the value" "$output" "::error::$tmp/baseline.yaml: version 'latest' is not X.Y.Z"
  assert_eq "nothing is pulled for a non-X.Y.Z pin" "" "$(stub_calls)"
}

# ---------------------------------------------------------------------------
# Test 5: a failed chart pull names the chart, the version and helm's last line
# ---------------------------------------------------------------------------
@test "a failed helm pull exits 1 with helm's last line" {
  local tmp
  tmp="$(new_tmp)"
  write_pin "$tmp/baseline.yaml" 'version: "0.6.0"'

  run run_fetch "$tmp" HELM_PULL_FAIL=1
  assert_eq "fetch exits 1" "1" "$status"
  assert_contains "the error names the chart, the version and helm's last line" "$output" \
    "::error::failed to pull oci://ghcr.io/c5c3/charts/glance-operator --version 0.6.0: Error: boom"
  assert_contains "helm's whole output is printed too" "$output" "pulling the chart"
  assert_file_not_matches "no image is pulled" "$STUB_DIR/calls.log" "docker pull"
  assert_eq "nothing is written to GITHUB_OUTPUT" "" "$(cat "$tmp/gh_output")"
}

# ---------------------------------------------------------------------------
# Test 6: a pulled chart of another version is refused
# ---------------------------------------------------------------------------
@test "a pulled chart of version 0.5.0 against a 0.6.0 pin is refused" {
  local tmp
  tmp="$(new_tmp)"
  write_pin "$tmp/baseline.yaml" 'version: "0.6.0"'

  run run_fetch "$tmp" PULLED_VERSION=0.5.0
  assert_eq "fetch exits 1" "1" "$status"
  assert_contains "the error names both versions" "$output" \
    "::error::pulled chart reports version 0.5.0, pinned 0.6.0"
  assert_file_not_matches "no image is pulled" "$STUB_DIR/calls.log" "docker pull"
}

# ---------------------------------------------------------------------------
# Test 7: a missing image names the tag; any other failure keeps its message
# ---------------------------------------------------------------------------
@test "a missing image and a failed image pull fail with their own messages" {
  local tmp
  tmp="$(new_tmp)"
  write_pin "$tmp/baseline.yaml" 'version: "0.6.0"'

  run run_fetch "$tmp" DOCKER_MISSING=1
  assert_eq "a missing image exits 1" "1" "$status"
  assert_contains "the error says the tag does not exist and why" "$output" \
    "::error::ghcr.io/c5c3/glance-operator:0.6.0 does not exist; main tags every operator image it publishes with its chart version since #1495, so pin a version main has published since"
  assert_file_not_matches "nothing is loaded into kind" "$STUB_DIR/calls.log" "kind load"

  run run_fetch "$tmp" DOCKER_FAIL=1
  assert_eq "a failed image pull exits 1" "1" "$status"
  assert_contains "a network failure keeps the generic message" "$output" \
    "::error::failed to pull ghcr.io/c5c3/glance-operator:0.6.0"
  assert_not_contains "it does not claim the tag is missing" "$output" "does not exist"
  assert_contains "docker's output is printed" "$output" "dial tcp: i/o timeout"
}

# ---------------------------------------------------------------------------
# Test 8: a re-run clears what a previous run left in the chart directory
# ---------------------------------------------------------------------------
@test "a re-run clears the chart directory first" {
  local tmp
  tmp="$(new_tmp)"
  write_pin "$tmp/baseline.yaml" 'version: "0.6.0"'
  mkdir -p "$GLANCE_CHART_DIR"
  : >"$GLANCE_CHART_DIR/stale-template.yaml"

  run run_fetch "$tmp"
  assert_eq "fetch exits 0" "0" "$status"
  if [ -e "$GLANCE_CHART_DIR/stale-template.yaml" ]; then
    assert_eq "the stale file of the previous run is gone" "absent" "present"
  else
    assert_eq "the stale file of the previous run is gone" "absent" "absent"
  fi
  assert_file_matches "the fresh chart is in place" "$GLANCE_CHART_DIR/Chart.yaml" "^version: 0.6.0$"
}
