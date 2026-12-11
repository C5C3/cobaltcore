#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Pin hack/ci-resolve-changes.sh to the change classes it implements: one
# scenario per class, each asserting the outputs that class is supposed to move
# AND the expensive ones it must leave alone.
#
# The second half is what this file is really for. Every failure mode of the
# gating is silent: an over-broad class burns runner hours nobody notices, and a
# too-narrow one leaves a job unscheduled, which reads as a green pull request.
# Neither shows up in a workflow run you would think to look at, so each scenario
# states the full expected shape rather than only the flag it is named after.
#
# The script is executed for real through tests/lib/ci_resolve.sh; nothing here
# reimplements its logic.
#
# Usage: bin/bats tests/unit/ci/resolve_changes_scenarios.bats

load '../../lib/bats/common'

CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

# The real lists from the ci.yaml resolve step. A shorter ALL_OPERATORS would
# make the per-operator scenarios assert nothing.
ALL_OPS="keystone c5c3 horizon glance placement barbican ovn neutron cinder nova"

# shellcheck source=tests/lib/ci_resolve.sh
source "$PROJECT_ROOT/tests/lib/ci_resolve.sh"
# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

# ---------------------------------------------------------------------------
# Harness
# ---------------------------------------------------------------------------

CURRENT=""
CURRENT_NAME=""

# scenario <name> <ref> [ENV=value ...]
scenario() {
  CURRENT_NAME="$1"
  local ref="$2"
  shift 2
  echo "Scenario: $CURRENT_NAME"
  CURRENT=$(resolve_outputs "$ref" "$ALL_OPS" "$@")
}

# expect <output-key> <value>
expect() {
  local key="$1" want="$2" got
  got=$(printf '%s\n' "$CURRENT" | grep "^${key}=" | head -1)
  assert_eq "$CURRENT_NAME: ${key}=${want}" "${key}=${want}" "$got"
}

# expect_all <value> <output-key>... — the same value for several outputs.
expect_all() {
  local want="$1"
  shift
  local key
  for key in "$@"; do soft expect "$key" "$want"; done
}

# The jobs a cheap change must never schedule.
EXPENSIVE="e2e-chaos e2e-chaos-random e2e-brownfield-kolla e2e-prometheus e2e-controlplane e2e-controlplane-sso e2e-external-keystone e2e-autoscaling e2e-multicluster e2e-orders-multicluster keystone-pressure tempest"

SENTINEL_TARGETS='{"target":["__none__"]}'
SENTINEL_OPERATORS='{"operator":["__none__"]}'
ALL_OPERATOR_MATRIX='{"operator":["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'

# ---------------------------------------------------------------------------
# Per-operator and shared Go
# ---------------------------------------------------------------------------

@test "operator change" {
  scenario "a glance operator change" refs/heads/main FILTER_glance=true
  expect go true
  expect test-targets '{"target":["glance"]}'
  expect e2e-operators '{"operator":["glance"]}'
  expect changed-operators '["glance"]'
  expect changed-services '[]'
  expect build-e2e-images true
  expect tempest-services '[]'
  # Every operator's upgrade suite follows that operator's code.
  expect e2e-operator-upgrade true
  expect e2e-operator-upgrade-operators '{"operator":["glance"]}'
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all false $EXPENSIVE e2e-infra actionlint noop
}

@test "c5c3 change runs the controlplane jobs" {
  # The c5c3 e2e leg installs only the sibling CRDs, so the ControlPlane jobs
  # and the two-cluster orders job are where that operator is actually
  # exercised.
  scenario "a c5c3 operator change" refs/heads/main FILTER_c5c3=true
  expect e2e-operators '{"operator":["c5c3"]}'
  expect_all true e2e-controlplane e2e-controlplane-sso e2e-external-keystone e2e-autoscaling \
    e2e-orders-multicluster
  expect_all false e2e-chaos tempest e2e-multicluster e2e-prometheus
}

@test "keystone change runs the upgrade suite" {
  scenario "a keystone operator change" refs/heads/main FILTER_keystone=true
  expect e2e-operators '{"operator":["keystone"]}'
  expect e2e-operator-upgrade true
  expect e2e-operator-upgrade-operators '{"operator":["keystone"]}'
  expect_all false e2e-controlplane tempest e2e-chaos
}

@test "shared go change" {
  # Every operator's code is affected, so every unit, envtest and e2e leg runs
  # and every upgrade suite with them. The ControlPlane trio, chaos, multicluster,
  # prometheus and tempest stay off: they are the most expensive jobs in the
  # pipeline and ci:full is how you ask for them.
  scenario "a shared Go change" refs/heads/main FILTER_go_common=true
  expect test-targets '{"target":["common","keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'
  expect e2e-operators '{"operator":["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'
  expect changed-operators '["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]'
  expect changed-services '[]'
  expect e2e-operator-upgrade true
  expect e2e-operator-upgrade-operators "$ALL_OPERATOR_MATRIX"
  expect e2e-infra false
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all false $EXPENSIVE
}

@test "nova chart egress change runs the tests that read it" {
  # The keystone and placement unit tests check the nova chart's Keystone and
  # Placement egress rules against their own Service ports and pod labels, so
  # an edit to that hook runs their test legs. Their e2e legs, image builds and
  # upgrade suites stay off: the hook ships in the nova chart, so only nova's
  # upgrade suite runs.
  scenario "a nova chart egress hook change" refs/heads/main FILTER_nova=true FILTER_nova_chart_egress=true
  expect go true
  expect test-targets '{"target":["keystone","placement","nova"]}'
  expect e2e-operators '{"operator":["nova"]}'
  expect changed-operators '["nova"]'
  expect e2e-operator-upgrade true
  expect e2e-operator-upgrade-operators '{"operator":["nova"]}'
}

# ---------------------------------------------------------------------------
# Suite and image classes
# ---------------------------------------------------------------------------

@test "suite edit runs one leg" {
  scenario "an edit to one operator's e2e suite" refs/heads/main FILTER_tests_e2e_glance=true
  expect go false
  expect test-targets "$SENTINEL_TARGETS"
  expect e2e-operators '{"operator":["glance"]}'
  expect changed-operators '[]'
}

@test "service image change" {
  scenario "a glance service image change" refs/heads/main FILTER_image_glance=true
  expect changed-services '["glance"]'
  expect changed-operators '[]'
  expect e2e-operators '{"operator":["glance"]}'
  expect go false
}

@test "base image change covers every service" {
  scenario "a base image change" refs/heads/main FILTER_images_base=true
  expect changed-services '["keystone","horizon","glance","placement","barbican","neutron","cinder","nova"]'
  expect changed-tempest true
  expect e2e-operators '{"operator":["keystone","horizon","glance","placement","barbican","neutron","cinder","nova"]}'
  expect changed-operators '[]'
  # Every service image is rebuilt, Keystone's among them, but the token-path
  # load measures Keystone's own code: ci:pressure asks for it.
  expect keystone-pressure false
}

@test "keystone image change runs the pressure job" {
  # A downstream patch under patches/keystone/ is an image_keystone change.
  scenario "a keystone service image change" refs/heads/main FILTER_image_keystone=true
  expect keystone-pressure true
  expect build-e2e-images true
  expect changed-services '["keystone"]'
  expect_all false e2e-controlplane e2e-chaos tempest

  scenario "a keystone-pressure harness edit" refs/heads/main FILTER_keystone_pressure=true
  expect keystone-pressure true
  expect build-e2e-images true
  expect changed-services '[]'
  expect e2e-operators "$SENTINEL_OPERATORS"
  expect_all false e2e-controlplane e2e-chaos tempest

  scenario "another service image change" refs/heads/main FILTER_image_glance=true
  expect keystone-pressure false
}

@test "federation proxy change" {
  scenario "a federation proxy image change" refs/heads/main FILTER_image_proxy=true
  expect changed-proxy true
  expect e2e-operators '{"operator":["keystone"]}'
}

@test "ovn image change" {
  scenario "an ovn image change" refs/heads/main FILTER_image_ovn=true
  expect changed-ovn true
  expect e2e-ovn-overlay true
  expect e2e-operators '{"operator":["ovn"]}'
  expect changed-proxy false
}

@test "libvirt image change" {
  scenario "a libvirt image change" refs/heads/main FILTER_image_libvirt=true
  expect changed-libvirt true
  expect e2e-nova-libvirt true
  expect build-e2e-images true
  expect changed-ovn false
  expect e2e-ovn-overlay false
}

@test "special suites run only their own job" {
  scenario "a chaos suite edit" refs/heads/main FILTER_tests_chaos=true
  expect e2e-chaos true
  expect_all false e2e-controlplane e2e-multicluster e2e-prometheus tempest

  scenario "a multicluster suite edit" refs/heads/main FILTER_tests_multicluster=true
  expect e2e-multicluster true
  expect_all false e2e-chaos e2e-controlplane tempest e2e-orders-multicluster

  scenario "an orders multicluster suite edit" refs/heads/main FILTER_tests_orders_multicluster=true
  expect e2e-orders-multicluster true
  expect_all false e2e-multicluster e2e-controlplane e2e-chaos tempest

  scenario "a prometheus suite edit" refs/heads/main FILTER_tests_prometheus=true
  expect e2e-prometheus true
  expect_all false e2e-chaos e2e-controlplane tempest

  # tests_operator_upgrade lists the inputs every upgrade suite shares, so it
  # runs all ten; one operator's suite runs that operator's alone.
  scenario "a shared operator-upgrade input edit" refs/heads/main FILTER_tests_operator_upgrade=true
  expect e2e-operator-upgrade true
  expect e2e-operator-upgrade-operators "$ALL_OPERATOR_MATRIX"
  expect has-e2e-operators false
  expect_all false e2e-chaos e2e-controlplane tempest

  scenario "one operator's upgrade suite edit" refs/heads/main FILTER_tests_operator_upgrade_cinder=true
  expect e2e-operator-upgrade true
  expect e2e-operator-upgrade-operators '{"operator":["cinder"]}'
  expect build-e2e-images true
  expect has-e2e-operators false
  expect_all false e2e-chaos e2e-controlplane tempest

  scenario "a ControlPlane SSO suite edit" refs/heads/main FILTER_tests_controlplane_sso=true
  expect e2e-controlplane-sso true
  expect_all false e2e-controlplane e2e-external-keystone e2e-autoscaling

  # The autoscaling filter also carries the metrics-server overlay and the
  # shared HPA code, which schedule this job and none of its siblings.
  scenario "an autoscaling suite edit" refs/heads/main FILTER_tests_autoscaling=true
  expect e2e-autoscaling true
  expect build-e2e-images true
  expect_all false e2e-controlplane e2e-controlplane-sso e2e-external-keystone e2e-chaos tempest
}

@test "bgp fabric suite change" {
  # The BGP fabric job loads no run-scoped image, so its suite or overlay alone
  # schedules nothing else, the image build included.
  scenario "a BGP fabric suite or frr-k8s overlay edit" refs/heads/main FILTER_tests_bgp_fabric=true
  expect e2e-bgp-fabric true
  expect_all false build-e2e-images e2e-infra e2e-ovn-overlay e2e-nova-libvirt has-e2e-operators
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all false $EXPENSIVE
}

# ---------------------------------------------------------------------------
# The canary
# ---------------------------------------------------------------------------

@test "shared substrate runs the canary" {
  scenario "a change to the shared e2e substrate" refs/heads/main FILTER_e2e_shared=true
  expect go false
  expect e2e-infra true
  expect e2e-operators '{"operator":["keystone"]}'
  expect changed-operators '[]'
  expect actionlint false
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all false $EXPENSIVE
}

@test "openbao change adds barbican" {
  scenario "an OpenBao deploy change" refs/heads/main FILTER_e2e_shared=true FILTER_e2e_openbao=true
  expect e2e-infra true
  expect e2e-operators '{"operator":["keystone","barbican"]}'
}

@test "korc pin change adds c5c3" {
  scenario "a K-ORC pin change" refs/heads/main FILTER_e2e_shared=true FILTER_e2e_korc=true
  expect e2e-infra true
  expect e2e-operators '{"operator":["keystone","c5c3"]}'
  expect changed-operators '[]'
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all false $EXPENSIVE
}

@test "workflow plumbing runs the canary and actionlint" {
  scenario "a workflow plumbing change" refs/heads/main FILTER_ci_plumbing=true FILTER_actionlint=true
  expect e2e-infra true
  expect e2e-operators '{"operator":["keystone"]}'
  expect actionlint true
}

@test "makefile change" {
  scenario "a Makefile change" refs/heads/main FILTER_makefile=true FILTER_helm=true
  expect go true
  expect test-targets '{"target":["common","keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'
  expect helm true
  expect e2e-infra true
  expect e2e-operators '{"operator":["keystone"]}'
  expect changed-operators '["keystone"]'
  expect e2e-operator-upgrade false
  expect e2e-operator-upgrade-operators "$SENTINEL_OPERATORS"
}

@test "docs only change" {
  scenario "a docs-only change" refs/heads/main FILTER_docs=true
  expect docs true
  expect go false
  expect has-e2e-operators false
  expect e2e-operators "$SENTINEL_OPERATORS"
  expect e2e-operator-upgrade false
  expect e2e-operator-upgrade-operators "$SENTINEL_OPERATORS"
  expect build-e2e-images false
  expect e2e-infra false
  expect noop false
}

# ---------------------------------------------------------------------------
# Tempest
# ---------------------------------------------------------------------------

@test "tempest config narrows to its service" {
  scenario "a glance tempest config edit" refs/heads/main \
    FILTER_tempest_src=true FILTER_tempest_glance=true
  expect go false
  expect tempest true
  expect tempest-services '["glance"]'
  expect has-e2e-operators false
  expect build-e2e-images true
}

@test "tempest legs follow the operators they deploy" {
  # ovn and placement are deployed by the neutron and the two compute-stack legs
  # and have no Tempest leg of their own, so without this mapping they select
  # nothing: the pull request that breaks a leg merges green and the next pull
  # request to touch neutron, cinder or nova spends that leg's wall on a
  # bring-up that was already broken.
  scenario "a placement operator change" refs/heads/main \
    FILTER_placement=true PR_LABELS='["ci:tempest"]'
  expect tempest true
  expect tempest-services '["cinder","nova"]'

  scenario "an ovn operator change" refs/heads/main \
    FILTER_ovn=true PR_LABELS='["ci:tempest"]'
  expect tempest-services '["neutron","cinder","nova"]'

  # A service image counts the same way: the legs run the image, not the source.
  scenario "a placement service image change" refs/heads/main \
    FILTER_image_placement=true PR_LABELS='["ci:tempest"]'
  expect tempest-services '["cinder","nova"]'

  # The mapping covers only the two operators without a leg. glance and nova are
  # deployed on the compute-stack legs too, but each has a leg of its own that
  # already selects it, so `ci:tempest` stays as narrow as it was.
  scenario "a nova operator change" refs/heads/main \
    FILTER_nova=true PR_LABELS='["ci:tempest"]'
  expect tempest-services '["nova"]'

  scenario "a barbican operator change" refs/heads/main \
    FILTER_barbican=true PR_LABELS='["ci:tempest"]'
  expect tempest-services '["barbican"]'
}

@test "shared tempest change covers every service" {
  scenario "a tempest runner change" refs/heads/main FILTER_tempest_src=true
  expect tempest true
  expect tempest-services '["keystone","glance","barbican","neutron","cinder","nova"]'
}

# ---------------------------------------------------------------------------
# Labels
# ---------------------------------------------------------------------------

@test "ci full runs everything" {
  scenario "ci:full on a glance pull request" refs/heads/main \
    FILTER_glance=true PR_LABELS='["ci:full"]'
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all true $EXPENSIVE go docs helm target-cluster-chart e2e-infra \
    e2e-operator-upgrade actionlint changed-tempest changed-proxy changed-ovn changed-libvirt \
    build-e2e-images has-e2e-operators
  expect noop false
  expect test-targets '{"target":["common","keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'
  expect e2e-operators '{"operator":["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'
  expect e2e-operator-upgrade-operators "$ALL_OPERATOR_MATRIX"
  expect changed-operators '["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]'
  expect changed-services '["keystone","horizon","glance","placement","barbican","neutron","cinder","nova"]'
  expect tempest-services '["keystone","glance","barbican","neutron","cinder","nova"]'
}

@test "ci tempest follows the touched service" {
  scenario "ci:tempest on a glance pull request" refs/heads/main \
    FILTER_glance=true PR_LABELS='["ci:tempest"]'
  expect tempest true
  expect tempest-services '["glance"]'
  expect_all false e2e-chaos e2e-controlplane

  scenario "ci:tempest with no service touched" refs/heads/main \
    FILTER_docs=true PR_LABELS='["ci:tempest"]'
  expect tempest true
  expect tempest-services '["keystone"]'
  expect build-e2e-images true
}

@test "random chaos runs on its own files" {
  # The tests_chaos_random filter is the random run's own files; a change to
  # one schedules the run and the image build it loads, and nothing else.
  local block
  block="$(filter_block tests_chaos_random)"
  assert_contains "tests_chaos_random lists tests/chaos-random/**, so the catalogue counts" "$block" "- 'tests/chaos-random/**'"
  assert_contains "and the runner" "$block" "- 'hack/chaos-random.sh'"
  assert_contains "and the soak it runs under" "$block" "- 'hack/dizzy-soak-runner.sh'"
  assert_contains "and the consistency checks" "$block" "- 'tests/e2e-chaos/lib/consistency.sh'"
  assert_not_contains "but not the chaos suites" "$block" "tests/e2e-chaos/**"
  assert_file_contains_fixed "the resolver step gets the matched filters" "$CI_YAML" \
    'MATCHED_FILTERS: ${{ steps.filter.outputs.changes }}'

  scenario "a change to tests/chaos-random/catalogue.yaml" refs/heads/main FILTER_tests_chaos_random=true
  expect_all true e2e-chaos-random build-e2e-images
  expect_all false e2e-chaos e2e-controlplane tempest go has-e2e-operators noop

  scenario "a change under tests/e2e-chaos/ alone" refs/heads/main FILTER_tests_chaos=true
  expect e2e-chaos true
  expect e2e-chaos-random false

  scenario "ci:full" refs/heads/main FILTER_docs=true PR_LABELS='["ci:full"]'
  expect e2e-chaos-random true

  scenario "ci:chaos" refs/heads/main FILTER_docs=true PR_LABELS='["ci:chaos"]'
  expect e2e-chaos true
  expect e2e-chaos-random false
  scenario "run-chaos" refs/heads/main FILTER_docs=true PR_LABELS='["run-chaos"]'
  expect e2e-chaos-random false

  scenario "a labeled no-op with the random run's files changed" refs/heads/main \
    FILTER_tests_chaos_random=true EVENT_ACTION=labeled EVENT_LABEL=bug
  expect noop true
  expect e2e-chaos-random false
}

@test "ci chaos and its alias" {
  scenario "ci:chaos on a glance pull request" refs/heads/main \
    FILTER_glance=true PR_LABELS='["ci:chaos"]'
  expect e2e-chaos true

  # run-chaos predates the ci: prefix and stays an alias, so an existing habit
  # keeps working.
  scenario "the run-chaos alias" refs/heads/main \
    FILTER_glance=true PR_LABELS='["run-chaos"]'
  expect e2e-chaos true
}

@test "ci controlplane and multicluster" {
  scenario "ci:controlplane on a glance pull request" refs/heads/main \
    FILTER_glance=true PR_LABELS='["ci:controlplane"]'
  expect_all true e2e-controlplane e2e-controlplane-sso e2e-external-keystone e2e-autoscaling \
    e2e-orders-multicluster

  scenario "ci:multicluster on its own" refs/heads/main PR_LABELS='["ci:multicluster"]'
  expect_all true e2e-multicluster e2e-orders-multicluster
  expect has-e2e-operators false
}

@test "ci pressure runs the pressure job" {
  # The label alone has to switch the image build on too: the job gates on
  # build-e2e-images, and nothing else here would schedule it.
  scenario "ci:pressure on a docs-only pull request" refs/heads/main \
    FILTER_docs=true PR_LABELS='["ci:pressure"]'
  expect_all true keystone-pressure build-e2e-images
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all false ${EXPENSIVE/keystone-pressure/} has-e2e-operators noop

  scenario "a ci:pressure label event" refs/heads/main \
    FILTER_docs=true EVENT_ACTION=labeled EVENT_LABEL=ci:pressure \
    PR_LABELS='["ci:pressure"]'
  expect noop false
  expect keystone-pressure true
}

@test "ci measure sizing runs the measurement jobs" {
  # The measurement runs in the ControlPlane pair and in every Tempest leg,
  # whatever the pull request touches, and adds nothing else.
  scenario "ci:measure-sizing on a docs-only pull request" refs/heads/main \
    FILTER_docs=true PR_LABELS='["ci:measure-sizing"]'
  expect_all true measure-sizing e2e-controlplane e2e-controlplane-sso tempest \
    build-e2e-images
  expect tempest-services '["keystone","glance","barbican","neutron","cinder","nova"]'
  expect_all false e2e-external-keystone e2e-autoscaling e2e-multicluster \
    e2e-orders-multicluster e2e-chaos e2e-prometheus has-e2e-operators noop

  scenario "a ci:measure-sizing label event" refs/heads/main \
    FILTER_docs=true EVENT_ACTION=labeled EVENT_LABEL=ci:measure-sizing \
    PR_LABELS='["ci:measure-sizing"]'
  expect noop false
  expect measure-sizing true
}

@test "measure sizing is never implied" {
  # The measurement costs fourteen self-hosted jobs, so only its own label
  # asks for it: not ci:full, not a tag push, not a plain pull request.
  scenario "ci:full without ci:measure-sizing" refs/heads/main \
    FILTER_glance=true PR_LABELS='["ci:full"]'
  expect measure-sizing false
  expect tempest true

  scenario "a v* tag push, for the measurement" refs/tags/v1.2.3
  expect measure-sizing false

  scenario "a glance pull request without labels" refs/heads/main FILTER_glance=true
  expect measure-sizing false

  scenario "a non-CI label event, for the measurement" refs/heads/main \
    FILTER_glance=true EVENT_ACTION=labeled EVENT_LABEL=bug \
    PR_LABELS='["bug","ci:measure-sizing"]'
  expect noop true
  expect measure-sizing false
}

# ---------------------------------------------------------------------------
# The labeled no-op
# ---------------------------------------------------------------------------

@test "non ci label resolves to nothing" {
  # Adding `bug` to a pull request must not cancel and restart its pipeline.
  # The workflow gives such an event a concurrency group of its own; this
  # resolves it to nothing so every gated job skips.
  scenario "a non-CI label event" refs/heads/main \
    FILTER_glance=true EVENT_ACTION=labeled EVENT_LABEL=bug
  expect noop true
  expect go false
  expect has-e2e-operators false
  expect build-e2e-images false
  expect e2e-autoscaling false
  expect test-targets "$SENTINEL_TARGETS"
  expect e2e-operators "$SENTINEL_OPERATORS"
  expect e2e-operator-upgrade false
  expect e2e-operator-upgrade-operators "$SENTINEL_OPERATORS"
  expect changed-operators '[]'
  expect tempest false
}

@test "ci label event is not a noop" {
  scenario "a ci: label event" refs/heads/main \
    FILTER_glance=true EVENT_ACTION=labeled EVENT_LABEL=ci:tempest \
    PR_LABELS='["ci:tempest"]'
  expect noop false
  expect tempest true

  scenario "a run-chaos label event" refs/heads/main \
    EVENT_ACTION=labeled EVENT_LABEL=run-chaos PR_LABELS='["run-chaos"]'
  expect noop false
  expect e2e-chaos true

  # An unrecognised ci: label steers nothing, but it must not be treated as a
  # no-op either: the run still has to evaluate the paths.
  scenario "an unknown ci: label event" refs/heads/main \
    EVENT_ACTION=labeled EVENT_LABEL=ci:unknown PR_LABELS='["ci:unknown"]'
  expect noop false
  expect tempest false
  expect e2e-chaos false
  expect has-e2e-operators false

  scenario "a synchronize event carrying a non-CI label" refs/heads/main \
    FILTER_glance=true EVENT_ACTION=synchronize EVENT_LABEL=bug
  expect noop false
  expect e2e-operators '{"operator":["glance"]}'
}

# ---------------------------------------------------------------------------
# Tag and push events
# ---------------------------------------------------------------------------

@test "tag push forces everything" {
  scenario "a v* tag push" refs/tags/v1.2.3
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all true $EXPENSIVE go docs helm target-cluster-chart e2e-infra \
    e2e-operator-upgrade has-e2e-operators
  expect noop false
  expect e2e-operators '{"operator":["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'
  expect e2e-operator-upgrade-operators "$ALL_OPERATOR_MATRIX"
  expect changed-operators '["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]'
  expect changed-services '["keystone","horizon","glance","placement","barbican","neutron","cinder","nova"]'
  expect tempest-services '["keystone","glance","barbican","neutron","cinder","nova"]'
}

@test "push keeps the publish matrix" {
  # The publish jobs read e2e-operators on push. What they publish must not
  # change, so these four cases pin today's behaviour.
  scenario "a push touching one operator" refs/heads/main \
    EVENT_NAME=push FILTER_glance=true
  expect e2e-operators '{"operator":["glance"]}'
  expect has-e2e-operators true

  scenario "a push touching one service image" refs/heads/main \
    EVENT_NAME=push FILTER_image_glance=true
  expect e2e-operators '{"operator":["glance"]}'

  scenario "a push touching a shared publish path" refs/heads/main \
    EVENT_NAME=push FILTER_publish_legacy=true
  expect e2e-operators '{"operator":["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'

  scenario "a push touching shared Go" refs/heads/main \
    EVENT_NAME=push FILTER_go_common=true
  expect e2e-operators '{"operator":["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'

  scenario "a docs-only push" refs/heads/main EVENT_NAME=push FILTER_docs=true
  expect has-e2e-operators false
  expect e2e-operators "$SENTINEL_OPERATORS"
  expect build-e2e-images false
}

# ---------------------------------------------------------------------------
# The nightly chaos run
# ---------------------------------------------------------------------------

# expect_night — the outputs of a scheduled or dispatched run: the chaos legs,
# the random chaos run, the brownfield Kolla job and the image build they
# load, nothing else.
expect_night() {
  expect_all true e2e-chaos e2e-chaos-random e2e-brownfield-kolla build-e2e-images
  expect noop false
  expect_all false go docs helm target-cluster-chart e2e-infra e2e-prometheus \
    e2e-controlplane e2e-controlplane-sso e2e-external-keystone \
    e2e-autoscaling e2e-multicluster e2e-orders-multicluster e2e-ovn-overlay \
    e2e-nova-libvirt e2e-bgp-fabric e2e-operator-upgrade tempest \
    keystone-pressure measure-sizing actionlint changed-tempest changed-proxy \
    changed-ovn changed-libvirt has-e2e-operators
  expect_all '[]' changed-operators changed-services tempest-services
  expect test-targets "$SENTINEL_TARGETS"
  expect_all "$SENTINEL_OPERATORS" e2e-operators e2e-operator-upgrade-operators
}

@test "schedule runs only the night's jobs" {
  scenario "a scheduled run with no filter and no labels" refs/heads/main \
    EVENT_NAME=schedule
  expect_night

  scenario "a dispatched run" refs/heads/main EVENT_NAME=workflow_dispatch
  expect_night
}

@test "the night ignores paths and labels" {
  # On a night the paths-filter step is skipped, and nothing a filter or a
  # label says may widen the run.
  scenario "a scheduled run with filters and ci:full" refs/heads/main \
    EVENT_NAME=schedule FILTER_go_common=true FILTER_tests_chaos=true \
    PR_LABELS='["ci:full"]'
  expect_night

  scenario "a dispatched run on a v* tag" refs/tags/v1.2.3 \
    EVENT_NAME=workflow_dispatch
  expect_night

  scenario "a scheduled run with a labeled action" refs/heads/main \
    EVENT_NAME=schedule EVENT_ACTION=labeled EVENT_LABEL=bug
  expect_night
}

# ---------------------------------------------------------------------------
# Shadow paths
# ---------------------------------------------------------------------------

@test "no filters at all" {
  scenario "no filter matched" refs/heads/main
  # shellcheck disable=SC2086 # deliberate: expand the job list
  expect_all false $EXPENSIVE go docs helm target-cluster-chart e2e-infra \
    e2e-operator-upgrade actionlint changed-tempest changed-proxy changed-ovn changed-libvirt \
    build-e2e-images has-e2e-operators noop
  expect test-targets "$SENTINEL_TARGETS"
  expect e2e-operators "$SENTINEL_OPERATORS"
  expect e2e-operator-upgrade-operators "$SENTINEL_OPERATORS"
  expect changed-operators '[]'
  expect changed-services '[]'
  expect tempest-services '[]'
}

@test "malformed labels mean no labels" {
  # PR_LABELS is rendered by toJSON(), which yields null on a push event. None
  # of these forms may switch a job on.
  local form
  for form in '' 'null' '"x"' '{"a":1}' 'not json'; do
    scenario "PR_LABELS=${form:-<empty>}" refs/heads/main PR_LABELS="$form"
    soft expect tempest false
    soft expect e2e-chaos false
    soft expect e2e-multicluster false
  done
}

@test "missing required inputs fail loudly" {
  echo "Scenario: the resolve script refuses to guess its operator lists"

  local out
  for var in ALL_OPERATORS SERVICE_OPERATORS; do
    out=$(mktemp "$BATS_TEST_TMPDIR/out.XXXXXX")
    run env ALL_OPERATORS="$ALL_OPS" SERVICE_OPERATORS="keystone" "$var=" \
      GITHUB_OUTPUT="$out" GITHUB_REF=refs/heads/main \
      bash "$PROJECT_ROOT/hack/ci-resolve-changes.sh"
    soft assert_nonzero_exit "an empty $var fails loudly" "$status"
    rm -f "$out"
  done
}

@test "outputs are complete" {
  # Every output ci.yaml reads must be emitted on every path, or the consuming
  # job silently resolves it to the empty string and skips forever.
  scenario "the emitted output set" refs/heads/main FILTER_glance=true
  local expected key
  expected="noop go docs helm target-cluster-chart e2e-infra e2e-chaos e2e-chaos-random
    e2e-brownfield-kolla
    e2e-prometheus e2e-controlplane e2e-controlplane-sso e2e-external-keystone
    e2e-autoscaling e2e-multicluster e2e-orders-multicluster e2e-ovn-overlay e2e-nova-libvirt
    e2e-bgp-fabric e2e-operator-upgrade tempest measure-sizing
    keystone-pressure
    actionlint changed-tempest
    changed-proxy changed-ovn changed-libvirt build-e2e-images has-e2e-operators changed-operators
    changed-services tempest-services test-targets e2e-operators
    e2e-operator-upgrade-operators"
  for key in $expected; do
    soft assert_not_empty "the resolver emits $key" \
      "$(printf '%s\n' "$CURRENT" | grep "^${key}=")"
  done

  # And the same set on the no-op path, where an omission would leave a job
  # reading an empty string instead of an explicit false.
  scenario "the emitted output set on a no-op run" refs/heads/main \
    EVENT_ACTION=labeled EVENT_LABEL=bug
  for key in $expected; do
    soft assert_not_empty "the no-op path emits $key" \
      "$(printf '%s\n' "$CURRENT" | grep "^${key}=")"
  done

  # And on the night.
  scenario "the emitted output set on a scheduled run" refs/heads/main \
    EVENT_NAME=schedule
  for key in $expected; do
    soft assert_not_empty "the scheduled path emits $key" \
      "$(printf '%s\n' "$CURRENT" | grep "^${key}=")"
  done
}
