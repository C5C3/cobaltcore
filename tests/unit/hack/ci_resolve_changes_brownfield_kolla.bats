#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-resolve-changes.sh emits the e2e-brownfield-kolla change
# signal of #1951 and that .github/ci-filters.yaml and ci.yaml carry it.
#
# The job runs on a change to its own files, under ci:full, on a v* tag, and
# on the night. The author decided in #1943 that a c5c3 change and the label
# ci:controlplane do not run it, and a shared Go change does not either. The
# job loads run-scoped operator images, so its signal schedules
# build-e2e-images. GitHub Actions resolves an unknown
# `needs.<job>.outputs.<name>` to the empty string rather than failing, so a
# renamed output or an unwired filter would leave the job skipped for good.
#
# The resolve script is executed for real; the filter and the output export are
# asserted against the files. tests/unit/ci/brownfield_kolla_workflow.bats pins
# the job that consumes the output.
#
# Modelled on tests/unit/hack/ci_resolve_changes_bgp_fabric.bats.
#
# Usage: bin/bats tests/unit/hack/ci_resolve_changes_brownfield_kolla.bats

load '../../lib/bats/common'

# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh and tests/lib/ci_resolve.sh
CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

ALL_OPERATORS_FIXTURE="keystone c5c3"

# shellcheck source=tests/lib/ci_resolve.sh
source "$PROJECT_ROOT/tests/lib/ci_resolve.sh"
# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

# run_resolve <filter> [ENV=value ...]: the e2e-brownfield-kolla line the
# resolve script emits on main for the given suite filter.
run_resolve() {
  local filter="$1"
  shift
  resolve_output e2e-brownfield-kolla refs/heads/main "$ALL_OPERATORS_FIXTURE" \
    FILTER_tests_brownfield_kolla="$filter" "$@"
}

@test "the job's own files schedule the job and the image build" {
  local outputs
  outputs="$(resolve_outputs refs/heads/main "$ALL_OPERATORS_FIXTURE" FILTER_tests_brownfield_kolla=true)"
  assert_contains "the suite change schedules the job" "$outputs" "e2e-brownfield-kolla=true"
  assert_contains "the job loads run-scoped images, so they are built" "$outputs" "build-e2e-images=true"
  assert_eq "an untouched suite is not signalled" \
    "e2e-brownfield-kolla=false" "$(run_resolve false)"
}

@test "a c5c3 change, a shared Go change and ci:controlplane leave the job out" {
  assert_eq "a c5c3-operator change" \
    "e2e-brownfield-kolla=false" "$(run_resolve false FILTER_c5c3=true)"
  assert_eq "a shared Go change" \
    "e2e-brownfield-kolla=false" "$(run_resolve false FILTER_go_common=true)"
  assert_eq "the label ci:controlplane" \
    "e2e-brownfield-kolla=false" "$(run_resolve false PR_LABELS='["ci:controlplane"]')"
  assert_eq "the External-mode suite" \
    "e2e-brownfield-kolla=false" "$(run_resolve false FILTER_tests_external_keystone=true)"
  assert_eq "the label ci:chaos" \
    "e2e-brownfield-kolla=false" "$(run_resolve false PR_LABELS='["ci:chaos"]')"
}

@test "ci:full, a tag, the night and a dispatch schedule the job" {
  assert_eq "ci:full" \
    "e2e-brownfield-kolla=true" "$(run_resolve false PR_LABELS='["ci:full"]')"
  assert_eq "a v* tag" \
    "e2e-brownfield-kolla=true" \
    "$(resolve_output e2e-brownfield-kolla refs/tags/v1.2.3 "$ALL_OPERATORS_FIXTURE")"
  assert_eq "a scheduled run without the filter" \
    "e2e-brownfield-kolla=true" "$(run_resolve false EVENT_NAME=schedule)"
  assert_eq "a dispatched run without the filter" \
    "e2e-brownfield-kolla=true" "$(run_resolve false EVENT_NAME=workflow_dispatch)"
  local outputs
  outputs="$(resolve_outputs refs/heads/main "$ALL_OPERATORS_FIXTURE" EVENT_NAME=schedule)"
  assert_contains "the night builds the images" "$outputs" "build-e2e-images=true"
}

@test "the no-op path and an unwired filter emit false" {
  assert_eq "a triage label on a labeled event" \
    "e2e-brownfield-kolla=false" \
    "$(run_resolve true EVENT_ACTION=labeled EVENT_LABEL=bug)"
  # The script runs under `set -u`; the `:-false` default is what keeps an
  # unwired filter from aborting the changes job.
  assert_eq "the output is emitted even with no FILTER_ env var" \
    "e2e-brownfield-kolla=false" \
    "$(resolve_output e2e-brownfield-kolla refs/heads/main "$ALL_OPERATORS_FIXTURE")"
}

@test "the filter lists the suite, the workflow, the Kolla scripts and the operator deployment" {
  assert_filter_is_wired tests_brownfield_kolla e2e-brownfield-kolla

  assert_eq "the four path patterns" "tests/e2e-brownfield-kolla/**
.github/workflows/ci-e2e-brownfield-kolla.yaml
hack/ci-kolla-*
.github/actions/tests/deploy-keystone-controlplane-operators/**" \
    "$(filter_block tests_brownfield_kolla | sed -n "s/^  - '\(.*\)'$/\1/p")"
}
