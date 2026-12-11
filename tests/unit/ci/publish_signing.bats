#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Main signs the development index. Component-release owns stable artifacts.
#
# Usage: bin/bats tests/unit/ci/publish_signing.bats

load '../../lib/bats/common'

# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh
CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"
SETUP_ACTION="$PROJECT_ROOT/.github/actions/setup-docker-registry/action.yaml"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

SIGNING_JOBS="merge-operator-images"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# step_line <job> <step-name>
# Echoes the line number of the step within the job body, or nothing.
step_line() {
  job_block "$1" | grep -nxF "      - name: $2" | head -1 | cut -d: -f1
}

# assert_step_before <job> <first step> <second step>
assert_step_before() {
  local first second
  first="$(step_line "$1" "$2")"
  second="$(step_line "$1" "$3")"
  if ! { [ -n "$first" ] && [ -n "$second" ] && [ "$first" -lt "$second" ]; }; then
    fail "$1: '$3' runs after '$2' (lines: '${first}' and '${second}')"
  fi
}

# uncommented <text>
# Echoes the lines of <text> that are not YAML comments.
uncommented() {
  grep -v '^[[:space:]]*#' <<<"$1"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "only the development and candidate publishers receive signing tokens" {
  local workflow component_workflow
  component_workflow="$(called_workflow candidate-components)"
  local query='.jobs | to_entries | .[] | select(.value.permissions."id-token" != null) | [.key, .value.permissions."id-token"] | @tsv'
  assert_eq "only the development signer and the candidate caller can request tokens" \
    $'candidate-components\twrite\nmerge-operator-images\twrite' "$(yq -r "$query" "$CI_YAML" | sort)"
  assert_eq "only the publish job in the called workflow can request a token" \
    $'publish\twrite' "$(yq -r "$query" "$component_workflow")"
  for workflow in "$CI_YAML" "$component_workflow"; do
    assert_eq "contents are read-only by default" 'read' "$(yq -r '.permissions.contents' "$workflow")"
    assert_eq "signing tokens require a job-level grant" 'null' "$(yq -r '.permissions."id-token"' "$workflow")"
  done
}

@test "the development publisher sets up the registry and cosign through setup-docker-registry" {
  local job step
  for job in $SIGNING_JOBS; do
    step="$(job_step "$job" "Setup Docker registry")"
    soft assert_contains "$job uses setup-docker-registry" "$step" "uses: ./.github/actions/setup-docker-registry"
    soft assert_contains "$job logs in to the workflow's registry" "$step" 'registry: ${{ env.REGISTRY }}'
    soft assert_not_contains "$job leaves install-cosign at its default" "$step" "install-cosign"
  done

  local merge
  merge="$(uncommented "$(job_block merge-operator-images)")"
  assert_not_contains "merge-operator-images sets up no buildx of its own" "$merge" "docker/setup-buildx-action"
  assert_not_contains "merge-operator-images runs no registry-login of its own" "$merge" "./.github/actions/registry-login"

  assert_contains "setup-docker-registry skips Buildx when setup-buildx is 'false'" \
    "$(grep -A1 -xF "    - name: Set up Docker Buildx" "$SETUP_ACTION")" \
    "      if: inputs.setup-buildx != 'false'"
}

@test "merge-operator-images signs the index digest its manifest step wrote" {
  local step
  assert_contains "the manifest step has id manifest" \
    "$(job_step merge-operator-images "Create and push manifest list")" "        id: manifest"
  step="$(job_step merge-operator-images "Sign the manifest list")"
  assert_not_empty "merge-operator-images has a Sign the manifest list step" "$step"
  assert_contains "the sign step names the operator image" "$step" \
    'IMAGE: ${{ env.IMAGE_PREFIX }}/${{ matrix.operator }}-operator'
  assert_contains "the sign step reads the manifest step's digest" "$step" \
    'DIGEST: ${{ steps.manifest.outputs.digest }}'
  assert_contains "the sign step runs the script on the digest reference" "$step" \
    'run: hack/ci-cosign-sign.sh "${IMAGE}@${DIGEST}"'
  assert_step_before merge-operator-images "Setup Docker registry" "Create and push manifest list"
  assert_step_before merge-operator-images "Create and push manifest list" "Sign the manifest list"
}

@test "the development signer uses the signing script on pushes" {
  assert_eq "no uncommented line of ci.yaml runs cosign sign or cosign verify" "" \
    "$(grep -nE '^[^#]*cosign (sign|verify)' "$CI_YAML")"

  local job
  for job in $SIGNING_JOBS; do
    soft assert_contains "$job still runs on a push only" \
      "$(job_block "$job" | grep -m1 '^    if: ')" "github.event_name == 'push'"
  done

  assert_file_contains_fixed "hack/ci-cosign-sign.sh exists" \
    "$PROJECT_ROOT/hack/ci-cosign-sign.sh" "set -euo pipefail"
  if ! [ -x "$PROJECT_ROOT/hack/ci-cosign-sign.sh" ]; then
    fail "hack/ci-cosign-sign.sh is not executable, and the sign steps run it directly"
  fi
}

@test "the target_cluster_chart filter lists the chart and the scripts that push and sign it" {
  assert_eq "the filter lists exactly the chart and the two scripts" \
    "deploy/bases/target-cluster-access/**
hack/ci-helm-push.sh
hack/ci-cosign-sign.sh" \
    "$(filter_block target_cluster_chart | sed -n "s/^ *- '\(.*\)'\$/\1/p")"
}
