#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-resolve-changes.sh emits the e2e-ovn-overlay change signal and
# that .github/workflows/ci.yaml wires it up.
#
# The signal crosses three places and a mismatch in any of them is silent:
# GitHub Actions resolves an unknown `needs.<job>.outputs.<name>` to the empty
# string rather than failing, so a renamed output or an unwired FILTER_ env var
# leaves the overlay job permanently skipped and the datapath it proves
# permanently unexercised.
#
# The resolve script is executed for real in all of its branches; the ci.yaml
# sides are asserted against the workflow file. The last test follows the signal
# to its two consumers: the job that reads it, and the Makefile target that job
# calls. A signal nothing consumes is as silent as one nothing produces, and the
# Makefile target is what lets a developer reproduce the job locally.
#
# Modelled on the sibling tests/unit/ci/e2e_multicluster_output.bats, with the
# shared resolve-script scaffolding in tests/lib/ci_resolve.sh.
#
# Usage: bin/bats tests/unit/hack/ci_resolve_changes_ovn_overlay.bats

load '../../lib/bats/common'

CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"
MAKEFILE="$PROJECT_ROOT/Makefile"

# The resolve script reads FILTER_${op} only for operators named here, so ovn
# must be in the list for the operator-change scenario to assert anything.
ALL_OPERATORS_FIXTURE="keystone ovn"

# shellcheck source=tests/lib/ci_resolve.sh
source "$PROJECT_ROOT/tests/lib/ci_resolve.sh"
# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# Run the resolve script for the given ref and overlay filter value, and echo
# the e2e-ovn-overlay line it emits. Extra FILTER_ assignments are passed
# through so the composed shape can be exercised one input at a time.
run_resolve() {
  local ref="$1" filter="$2"
  shift 2

  resolve_output e2e-ovn-overlay "$ref" "$ALL_OPERATORS_FIXTURE" \
    FILTER_tests_ovn_overlay="$filter" "$@"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "on a branch the job follows its own filter" {
  assert_eq "a changed suite is signalled" \
    "e2e-ovn-overlay=true" "$(run_resolve refs/heads/main true)"
  assert_eq "an untouched suite is not signalled" \
    "e2e-ovn-overlay=false" "$(run_resolve refs/heads/main false)"
}

@test "only the suites, the two operators, their images and ci:full schedule it" {
  # What the job proves is a packet crossing a Geneve tunnel between two kind
  # workers, and what builds that datapath is the ovn-operator plus the OVS/OVN
  # daemons of images/ovn. Those three are its inputs.
  assert_eq "an ovn-operator change schedules the job" \
    "e2e-ovn-overlay=true" "$(run_resolve refs/heads/main false FILTER_ovn=true)"
  assert_eq "an OVN daemon image change schedules the job" \
    "e2e-ovn-overlay=true" "$(run_resolve refs/heads/main false FILTER_image_ovn=true)"

  # neutron-bgp-floating-ip proves the ovn-bgp service plugin the
  # neutron-operator renders and the patches of the Neutron image, so a
  # change to either reaches the job. The Neutron image filter matches
  # patches/neutron/** (.github/ci-filters.yaml), a patch-only change included.
  assert_eq "a neutron-operator change schedules the job" \
    "e2e-ovn-overlay=true" "$(run_resolve refs/heads/main false FILTER_neutron=true)"
  assert_eq "a Neutron image or patch change schedules the job" \
    "e2e-ovn-overlay=true" "$(run_resolve refs/heads/main false FILTER_image_neutron=true)"
  assert_contains "the Neutron image filter carries the patches" \
    "$(sed -n '/^image_neutron:/,/^[a-z_]*:/p' "$PROJECT_ROOT/.github/ci-filters.yaml")" \
    "'patches/neutron/**'"

  # The job runs alone on a self-hosted runner with a multi-node cluster of its
  # own, so it follows the ControlPlane trio rather than the upgrade suite: a
  # shared Go change puts every operator in op_changed and must not pull this
  # job in behind them.
  assert_eq "a shared Go change does not schedule the job" \
    "e2e-ovn-overlay=false" "$(run_resolve refs/heads/main false FILTER_go_common=true)"
  assert_eq "another operator's change does not schedule the job" \
    "e2e-ovn-overlay=false" "$(run_resolve refs/heads/main false FILTER_keystone=true)"
  assert_eq "another suite does not schedule the job" \
    "e2e-ovn-overlay=false" \
    "$(run_resolve refs/heads/main false FILTER_tests_multicluster=true)"
  assert_eq "ci:full schedules the job" \
    "e2e-ovn-overlay=true" "$(run_resolve refs/heads/main false PR_LABELS='["ci:full"]')"
}

@test "an unwired filter defaults to false rather than tripping set -u" {
  # The script runs under `set -u`, so the `:-false` default is the only thing
  # between a filter that ci.yaml does not pass in and an aborted changes job.
  assert_eq "the output is emitted even with no FILTER_ env var" \
    "e2e-ovn-overlay=false" \
    "$(resolve_output e2e-ovn-overlay refs/heads/main "$ALL_OPERATORS_FIXTURE")"
}

@test "the labeled no-op path emits an explicit false" {
  # An output the no-op path forgets resolves to the empty string in the
  # consuming job, which is neither 'true' nor a failure — just a silent skip.
  assert_eq "the no-op path emits the output" \
    "e2e-ovn-overlay=false" \
    "$(run_resolve refs/heads/main true EVENT_ACTION=labeled EVENT_LABEL=bug)"
}

@test "a v* tag runs the job whatever the filter says" {
  assert_eq "the release pipeline forces the job on" \
    "e2e-ovn-overlay=true" "$(run_resolve refs/tags/v1.2.3 false)"
}

@test "scheduling the job also schedules the images it loads" {
  # The job gates on `needs.build-e2e-images.result == 'success'`, so a suite
  # edit that switches the overlay on without switching the build on leaves it
  # skipped on a dependency that never ran.
  assert_contains "a suite-only change still builds the E2E images" \
    "$(resolve_outputs refs/heads/main "$ALL_OPERATORS_FIXTURE" \
      FILTER_tests_ovn_overlay=true)" \
    "build-e2e-images=true"
}

@test "ci.yaml declares the filter, passes it in and exports the output" {
  assert_filter_is_wired tests_ovn_overlay e2e-ovn-overlay
}

@test "the filter lists the overlay suites and the frr-k8s overlay only" {
  local block
  block=$(filter_block tests_ovn_overlay)

  assert_contains "the filter lists the overlay suite" \
    "$block" "tests/e2e-ovn-overlay/**"
  # The fabric suite peers through frr-k8s, so a change to its overlay has to
  # run the suite that depends on it.
  assert_contains "the filter lists the frr-k8s overlay" \
    "$block" "deploy/overlays/kind/frr-k8s/**"
  # The operator and the daemon image reach the job through the `ovn` and
  # `image_ovn` filters the resolver reads, and the deploy stack and the hack
  # scripts through the canary. Listing them here would schedule a self-hosted
  # multi-node run for every helper-script edit.
  assert_not_contains "the filter does not carry the operator tree" \
    "$block" "operators/ovn/**"
  assert_not_contains "the filter does not carry the hack scripts" \
    "$block" "hack/**"
  assert_not_contains "the filter does not carry the deploy stack" \
    "$block" "deploy/**"
}

@test "the job gates on the output and runs the Makefile target" {
  # The job's caller in ci.yaml and the steps of the workflow it calls.
  local job
  job=$(job_block e2e-ovn-overlay)

  assert_not_empty "the e2e-ovn-overlay job exists" "$job"
  assert_contains "the job reads the output the resolve script wrote" "$job" \
    "needs.changes.outputs.e2e-ovn-overlay == 'true'"
  assert_contains "the job runs the suite through the Makefile" "$job" \
    "make e2e-ovn-overlay"
  assert_contains "the job deploys the frr-k8s overlay the fabric suite needs" "$job" \
    'WITH_FRR_K8S: "true"'

  assert_file_matches "the Makefile declares the target" "$MAKEFILE" \
    "^e2e-ovn-overlay:$"
  assert_file_matches "the target is phony" "$MAKEFILE" \
    "^\\.PHONY: e2e-ovn-overlay$"
  # The preflight message is the whole local-reproduction story: it names the
  # kind config a developer has to pass to get a second schedulable node.
  assert_file_matches "the preflight names the multi-node config" "$MAKEFILE" \
    "the overlay suite needs a multi-node cluster; run KIND_CONFIG=hack/kind-config-multinode.yaml make deploy-infra first"
  assert_file_matches "the preflight names the frr-k8s deploy" "$MAKEFILE" \
    "frr-k8s is not deployed; the fabric suite needs it: run KIND_CONFIG=hack/kind-config-multinode.yaml WITH_OVN_KERNEL_MODULES=true WITH_FRR_K8S=true make deploy-infra first"
}

@test "the job brings up what the Neutron BGP suite runs on" {
  # neutron-bgp-floating-ip runs Keystone and Neutron 2026.2 beside the
  # chassis and Tempest on the runner. A missing operator leaves its CR
  # unreconciled until the step times out, a missing image turns into an
  # ImagePullBackOff, and an upload that takes the rendered tempest.conf
  # publishes the cleartext Keystone admin password.
  local job load kind_load op image upload
  job=$(job_block e2e-ovn-overlay)
  load=$(job_step e2e-ovn-overlay "Load E2E images")
  kind_load=$(job_step e2e-ovn-overlay "Load images into kind")

  for op in keystone neutron; do
    soft assert_contains "the job deploys the ${op}-operator into ${op}-system" \
      "$(job_step e2e-ovn-overlay "Deploy ${op}-operator")" "NAMESPACE: ${op}-system"
  done
  # The neutron-operator watches the OVN kinds, so the ovn-operator comes
  # first.
  assert_eq "the operators deploy in the order ovn, keystone, neutron" \
    "Deploy ovn-operator,Deploy keystone-operator,Deploy neutron-operator" \
    "$(grep -oE 'name: Deploy [a-z]+-operator' <<<"$job" | sed 's/^name: //' | paste -sd, -)"
  for image in keystone-operator:dev neutron-operator:dev keystone:2026.2 neutron:2026.2 tempest:2026.2; do
    soft assert_contains "the job pulls $image" "$load" "\${{ env.IMAGE_PREFIX }}/$image"
    soft assert_contains "the job loads $image into kind" "$kind_load" "\"\${IMAGE_PREFIX}/$image\""
  done
  assert_contains "the keystone and neutron dump runs per operator" \
    "$(job_step e2e-ovn-overlay "Dump diagnostic info (keystone, neutron)")" \
    "for op in keystone neutron; do"
  upload=$(job_step e2e-ovn-overlay "Upload Tempest results")
  assert_contains "the job uploads the Tempest results" "$upload" \
    "name: e2e-ovn-overlay-tempest-results"
  assert_contains "the upload takes the suite's Tempest output" "$upload" \
    "_output/tempest-neutron-bgp/"
  assert_contains "the upload leaves the rendered tempest.conf out" "$upload" \
    "!_output/tempest-neutron-bgp/config/tempest.conf"
  assert_contains "the job's wall is 90 minutes" "$job" "timeout-minutes: 90"
  assert_file_matches "the fourth preflight names both operator deploys" "$MAKEFILE" \
    "the Neutron BGP suite needs the keystone- and neutron-operators; deploy each with OPERATOR=<op> IMAGE_REPO=ghcr.io/c5c3/<op>-operator NAMESPACE=<op>-system hack/ci-deploy-operator.sh first"
}
