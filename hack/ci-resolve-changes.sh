#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-resolve-changes.sh — Resolve effective CI changes into job flags.
#
# Reads the paths-filter result (the names of the filters of
# .github/ci-filters.yaml that matched) plus the pull request's label set, and
# decides which jobs and which matrix legs run. The
# rule is one line long: a job runs when one of ITS OWN inputs changed, never
# because Go code changed somewhere. A job's inputs are the code it tests, the
# images it loads, the suite it runs, and the scripts it calls.
#
# Labels only ever ADD jobs. ci:full runs everything, ci:tempest / ci:chaos /
# ci:controlplane / ci:multicluster / ci:pressure switch on one area each;
# ci:multicluster runs e2e-multicluster and e2e-orders-multicluster, and
# ci:pressure the keystone-pressure job. run-chaos is kept as an alias of
# ci:chaos, which runs the e2e-chaos legs and not the random chaos run
# e2e-chaos-random: that one runs on a change to its own files and under
# ci:full. The brownfield Kolla job e2e-brownfield-kolla (#1951) does the same
# and adds the night; ci:controlplane and a c5c3 change leave it out.
# ci:measure-sizing, the seventh label, adds the VPA sizing measurement to
# e2e-controlplane, e2e-controlplane-sso and every Tempest leg.
#
# A `labeled` event for a label outside that set resolves to nothing at all
# (noop=true), so adding a triage label to a pull request no longer cancels and
# restarts its pipeline.
#
# Required env vars:
#   ALL_OPERATORS     — Space-separated list of every operator (e.g. "keystone")
#   SERVICE_OPERATORS — Space-separated subset that ships an OpenStack service
#                       image (the union of the keys in
#                       releases/*/source-refs.yaml)
#   GITHUB_OUTPUT     — GitHub Actions output file (set automatically)
#   GITHUB_REF        — Git ref (set automatically)
#
# Optional env vars:
#   CANARY_OPERATOR   — Operator whose e2e leg runs for a change to the shared
#                       e2e substrate or the workflow plumbing (default keystone)
#   MATCHED_FILTERS   — JSON array of the filter keys that matched, the
#                       `changes` output of dorny/paths-filter. Each name in it
#                       reads as FILTER_<name>=true. Unset and "" mean none
#   FILTER_<filter>   — One per paths-filter key; anything but "true" is false
#   PR_LABELS         — JSON array of the pull request's label names. Unset, "",
#                       null and any non-array all mean "no labels"
#   EVENT_NAME        — github.event_name (default pull_request); schedule and
#                       workflow_dispatch resolve to the night: the e2e-chaos
#                       legs, e2e-chaos-random and e2e-brownfield-kolla
#   EVENT_ACTION      — github.event.action, for the labeled no-op
#   EVENT_LABEL       — github.event.label.name, for the labeled no-op
#
# To add a new operator <op>:
#   1. Add a paths filter <op> listing operators/<op>/** to
#      .github/ci-filters.yaml, where every filter below goes too
#   2. Add a paths filter tests_e2e_<op> listing tests/e2e/<op>/** and
#      tests/e2e/<op>-operator/**, plus tests/e2e/lib/** when the operator's
#      suites run a shared script from there (every namespace-scoped-rbac
#      suite does)
#   3. Add <op> to ALL_OPERATORS in the ci.yaml resolve step
#   4. When the operator ships a service image, add a paths filter image_<op>
#      listing images/<op>/** and patches/<op>/**, and add <op> to
#      SERVICE_OPERATORS
#   5. Add the operator's helm upgrade suite under
#      tests/e2e-operator-upgrade/<op>-helm-upgrade/ with a baseline.yaml pin,
#      a paths filter tests_operator_upgrade_<op> listing that directory, and a
#      row in hack/ci-operator-upgrade-leg.sh
#   The test matrices, the e2e matrix and the build set follow automatically;
#   tests/unit/ci/change_classes_wiring.bats fails when a step is missed.

set -euo pipefail

# ---------------------------------------------------------------------------
# Guards and defaults
# ---------------------------------------------------------------------------
if [[ -z "${ALL_OPERATORS:-}" ]]; then
  echo "::error::ALL_OPERATORS must be set (space-separated list of operator names)"
  exit 1
fi
if [[ -z "${SERVICE_OPERATORS:-}" ]]; then
  echo "::error::SERVICE_OPERATORS must be set (space-separated list of operators with a service image)"
  exit 1
fi
CANARY_OPERATOR="${CANARY_OPERATOR:-keystone}"
EVENT_NAME="${EVENT_NAME:-pull_request}"

# Services that have a Tempest configuration directory under tests/tempest/.
# Mirrors the service loop in hack/ci-generate-tempest-matrix.sh.
TEMPEST_ALL_SERVICES="keystone glance barbican neutron cinder nova"

# ---------------------------------------------------------------------------
# Helpers
#
# Sets are space-separated strings rather than associative arrays so the script
# runs on bash 3.2 (macOS) as well as the runners' bash 5.
# ---------------------------------------------------------------------------

# filter_on <name> — true when FILTER_<name> is exactly "true".
filter_on() {
  local var="FILTER_$1"
  [[ "${!var:-false}" == "true" ]]
}

# set_has <set> <item>
set_has() {
  case " $1 " in
    *" $2 "*) return 0 ;;
    *) return 1 ;;
  esac
}

# set_add <set> <item...> — echoes the set with the items appended once each.
set_add() {
  local acc="$1" item
  shift
  for item in "$@"; do
    set_has "$acc" "$item" || acc="${acc:+$acc }$item"
  done
  echo "$acc"
}

# order_by <ordering> <set> — echoes <set> in <ordering> order.
order_by() {
  local out="" item
  for item in $1; do
    set_has "$2" "$item" && out="${out:+$out }$item"
  done
  echo "$out"
}

# json_list <set> — echoes a compact JSON array, [] when the set is empty.
json_list() {
  # shellcheck disable=SC2086 # deliberate: split the space-separated set
  printf '%s\n' ${1:-} | jq -Rnc '[inputs | select(length > 0)]'
}

# matrix_of <key> <set> — echoes {"<key>":[...]}, or the __none__ sentinel when
# the set is empty. Downstream jobs gate on the matching has-* flag; the
# sentinel keeps fromJson() valid for the ones that read the matrix ungated.
matrix_of() {
  if [[ -z "${2:-}" ]]; then
    echo "{\"$1\":[\"__none__\"]}"
    return
  fi
  # shellcheck disable=SC2086 # deliberate: split the space-separated set
  printf '%s\n' $2 | jq -Rnc --arg k "$1" '{($k): [inputs | select(length > 0)]}'
}

emit() { echo "$1=$2" >>"$GITHUB_OUTPUT"; }

# bool <condition-result> — normalises an exit status into true/false.
yesno() { if "$@"; then echo true; else echo false; fi; }

# ---------------------------------------------------------------------------
# Matched filters
#
# The changes job hands over the names of the filters that matched as one JSON
# array instead of one FILTER_<name> env var per filter. Each name sets its
# FILTER_<name>, so filter_on reads both forms. A value that is not an array of
# filter names is a wiring fault, not an empty change set: it fails the step.
# ---------------------------------------------------------------------------
if [[ -n "${MATCHED_FILTERS:-}" ]]; then
  if ! matched=$(jq -r 'if type == "array" and all(.[]; type == "string")
      then .[] else error("not an array of names") end' <<<"${MATCHED_FILTERS}" 2>/dev/null); then
    echo "::error::MATCHED_FILTERS is not a JSON array of filter names: ${MATCHED_FILTERS}"
    exit 1
  fi
  for name in $matched; do
    if [[ ! "$name" =~ ^[a-z0-9_]+$ ]]; then
      echo "::error::MATCHED_FILTERS names an invalid filter: ${name}"
      exit 1
    fi
    printf -v "FILTER_${name}" '%s' true
  done
fi

# ---------------------------------------------------------------------------
# Label set
# ---------------------------------------------------------------------------
LABELS=""
if [[ -n "${PR_LABELS:-}" ]]; then
  # Anything that is not a JSON array of strings resolves to no labels at all,
  # which is what a push event's empty expression renders to.
  LABELS=$(jq -r 'if type == "array" then .[] | select(type == "string") else empty end' \
    <<<"${PR_LABELS}" 2>/dev/null || true)
fi

has_label() {
  [[ -n "$LABELS" ]] && grep -Fxq -- "$1" <<<"$LABELS"
}

# ---------------------------------------------------------------------------
# 1. The labeled no-op
#
# Adding a label that does not steer CI must not cancel the run in flight. The
# workflow puts such an event in a concurrency group of its own; this resolves
# it to nothing so every gated job skips.
# ---------------------------------------------------------------------------
noop=false
if [[ "${EVENT_NAME}" == "pull_request" && "${EVENT_ACTION:-}" == "labeled" ]]; then
  event_label="${EVENT_LABEL:-}"
  if [[ "${event_label}" != ci:* && "${event_label}" != "run-chaos" ]]; then
    noop=true
  fi
fi

if [[ "${noop}" == "true" ]]; then
  emit noop true
  for out in go docs helm target-cluster-chart has-e2e-operators e2e-infra \
    e2e-chaos e2e-chaos-random e2e-brownfield-kolla e2e-prometheus e2e-controlplane e2e-controlplane-sso \
    e2e-external-keystone e2e-autoscaling e2e-multicluster \
    e2e-orders-multicluster e2e-ovn-overlay e2e-nova-libvirt e2e-bgp-fabric e2e-operator-upgrade tempest measure-sizing changed-tempest \
    changed-proxy changed-ovn changed-libvirt build-e2e-images actionlint keystone-pressure; do
    emit "$out" false
  done
  for out in changed-operators changed-services tempest-services; do
    emit "$out" '[]'
  done
  emit test-targets "$(matrix_of target "")"
  emit e2e-operators "$(matrix_of operator "")"
  emit e2e-operator-upgrade-operators "$(matrix_of operator "")"
  exit 0
fi
emit noop false

# ---------------------------------------------------------------------------
# 2. Inputs
# ---------------------------------------------------------------------------
full=false
has_label "ci:full" && full=true

# ci:measure-sizing switches on the VPA sizing measurement
# (hack/ci-vpa-recommendations.sh) and the three jobs it runs in:
# e2e-controlplane, e2e-controlplane-sso and every Tempest leg. Neither ci:full
# nor a tag push implies it, so the measurement runs only on request.
measure=false
has_label "ci:measure-sizing" && measure=true

is_tag=false
[[ "${GITHUB_REF:-}" == refs/tags/v* ]] && is_tag=true

# op_changed — the operator's own Go code is affected.
op_changed=""
for op in $ALL_OPERATORS; do
  if [[ "$is_tag" == "true" || "$full" == "true" ]] || filter_on "$op" || filter_on go_common; then
    op_changed=$(set_add "$op_changed" "$op")
  fi
done

# changed_services — the operator's service image sources are affected.
changed_services=""
if [[ "$is_tag" == "true" || "$full" == "true" ]] || filter_on images_base; then
  changed_services="$SERVICE_OPERATORS"
else
  for svc in $SERVICE_OPERATORS; do
    filter_on "image_${svc}" && changed_services=$(set_add "$changed_services" "$svc")
  done
fi

# The canary: a change to the shared e2e substrate or to the workflow plumbing
# proves itself against the infrastructure suite and one operator leg, not
# against the whole pipeline. ci:full is the way to ask for the rest.
canary=false
if filter_on e2e_shared || filter_on e2e_openbao || filter_on ci_plumbing || filter_on makefile; then
  canary=true
fi

# ---------------------------------------------------------------------------
# 3. Job flags
#
# force is what a tag push and ci:full have in common: every flag on, whatever
# the paths say. Every other flag is the OR of its own inputs and nothing else.
# ---------------------------------------------------------------------------
force=false
if [[ "$is_tag" == "true" || "$full" == "true" ]]; then
  force=true
fi

# or_force <bool> — echoes true when forced, otherwise the argument.
or_force() {
  if [[ "$force" == "true" || "$1" == "true" ]]; then
    echo true
  else
    echo false
  fi
}

op_is_changed() { set_has "$op_changed" "$1"; }

# True when a change touched an operator that the Tempest leg of $1 brings up
# but that has no Tempest leg of its own. Without this the mapping from a
# changed operator to a leg is 1:1, and ovn and placement — deployed only ever
# as somebody else's dependency — select nothing: their pull request merges
# green, and the next pull request to touch neutron, cinder or nova spends that
# leg's wall on a bring-up that was already broken, with the failure attributed
# to the wrong change. The lists mirror the `if:` conditions of the tempest
# job's deploy steps in .github/workflows/ci-tempest.yaml.
#
# Only those two. keystone, glance, neutron and nova are also deployed as
# dependencies here, but each has a leg of its own that a change to it already
# selects, and adding them would widen `ci:tempest` from the service the pull
# request touches to that service plus every leg that borrows it.
leg_dep_is_changed() {
  local deps dep
  case "$1" in
    neutron) deps="ovn" ;;
    nova | cinder) deps="ovn placement" ;;
    *) return 1 ;;
  esac
  for dep in $deps; do
    if op_is_changed "$dep" || filter_on "image_${dep}"; then return 0; fi
  done
  return 1
}

cond=false
if [[ -n "$op_changed" ]] || filter_on makefile; then cond=true; fi
go=$(or_force "$cond")

cond=false
if filter_on e2e_infra || [[ "$canary" == "true" ]]; then cond=true; fi
e2e_infra=$(or_force "$cond")

cond=false
if filter_on tests_chaos || has_label "ci:chaos" || has_label "run-chaos"; then cond=true; fi
e2e_chaos=$(or_force "$cond")

# The random chaos run (#1395) runs on a change to its own files and under
# ci:full. ci:chaos and run-chaos ask for the legs, whose suites it does not
# run, so they leave it out.
cond=false
if filter_on tests_chaos_random; then cond=true; fi
e2e_chaos_random=$(or_force "$cond")

# The brownfield Kolla job (#1951) runs on a change to its own files, under
# ci:full and on the night. The author decided in #1943 that a c5c3 change and
# ci:controlplane do not run it.
cond=false
if filter_on tests_brownfield_kolla; then cond=true; fi
e2e_brownfield_kolla=$(or_force "$cond")

cond=false
if filter_on tests_prometheus; then cond=true; fi
e2e_prometheus=$(or_force "$cond")

# The four ControlPlane jobs share two triggers: a change to operators/c5c3/**
# (they are the real tests of that operator, whose own e2e leg carries only the
# sibling CRDs) and the ci:controlplane label. Each adds its own suite filter on
# top.
#
# Deliberately FILTER_c5c3 rather than membership of op_changed: a shared Go
# change puts every operator in that set, and these four jobs are the most
# expensive in the pipeline (e2e-controlplane alone has a 540-minute wall). A
# shared change still runs the c5c3 e2e leg; ci:controlplane or ci:full asks
# for the full chain.
cp_common=false
if filter_on c5c3 || has_label "ci:controlplane"; then cp_common=true; fi

cond="$cp_common"
if filter_on tests_controlplane || [[ "$measure" == "true" ]]; then cond=true; fi
e2e_controlplane=$(or_force "$cond")

cond="$cp_common"
if filter_on tests_controlplane_sso || [[ "$measure" == "true" ]]; then cond=true; fi
e2e_controlplane_sso=$(or_force "$cond")

cond="$cp_common"
if filter_on tests_external_keystone; then cond=true; fi
e2e_external_keystone=$(or_force "$cond")

cond="$cp_common"
if filter_on tests_autoscaling; then cond=true; fi
e2e_autoscaling=$(or_force "$cond")

cond=false
if filter_on tests_multicluster || has_label "ci:multicluster"; then cond=true; fi
e2e_multicluster=$(or_force "$cond")

# The two-cluster orders job. A c5c3 change schedules it with the ControlPlane
# jobs, because its suite is where the delivery of an order to a target
# cluster is exercised; its own suite, the access chart and ci:multicluster
# schedule it too.
cond="$cp_common"
if filter_on tests_orders_multicluster || has_label "ci:multicluster"; then cond=true; fi
e2e_orders_multicluster=$(or_force "$cond")

# The multi-node OVN overlay job. Its inputs are the suites, the ovn-operator
# and the OVN daemon image: the datapath geneve-datapath proves is built by the
# chassis DaemonSets those two ship, and nothing else reaches it. The
# neutron-operator and the Neutron image are inputs too: neutron-bgp-floating-ip
# proves the ovn-bgp service plugin, the agent extension and the two image
# patches it rests on, and no other job runs them against a fabric.
# default-spread also reads the default spread internal/common/deployment
# renders, and that path does not schedule the job either: the byte-identity
# pin goldens of every operator fail on any change to the rendered default.
#
# Deliberately FILTER_ovn and FILTER_neutron rather than membership of
# op_changed, for the reason the ControlPlane trio gives above: the job brings
# up a second kind cluster shape of its own on a self-hosted runner, so a
# shared Go change must not schedule it. ci:full is how you ask for it anyway.
cond=false
if filter_on tests_ovn_overlay || filter_on ovn || filter_on image_ovn \
  || filter_on neutron || filter_on image_neutron; then cond=true; fi
e2e_ovn_overlay=$(or_force "$cond")

# The single-node libvirt job. Its inputs are the suites with the pool fixtures
# they apply by path, the nova-operator, the Nova and nova-compute images, the
# libvirt image and the tempest image: the libvirt path they prove runs through
# the pool's DaemonSet, the nova-compute image that DaemonSet runs and the
# libvirtd the suites start from the libvirt image, and the tempest image
# carries the cirros guest the guest suite boots and the Tempest it runs.
#
# Deliberately FILTER_nova rather than membership of op_changed, for the reason
# the overlay gives above: the job brings up a full Nova stack on a self-hosted
# runner, so a shared Go change must not schedule it. The same holds for the
# cinder, neutron and ovn operators the guest suite also runs: their own legs
# cover them. ci:full is how you ask for it anyway.
cond=false
if filter_on tests_nova_libvirt || filter_on nova || filter_on image_nova ||
  filter_on image_libvirt || filter_on image_tempest; then
  cond=true
fi
e2e_nova_libvirt=$(or_force "$cond")

# The BGP fabric job. Its inputs are its suite and the frr-k8s overlay under
# deploy/overlays/kind/frr-k8s/: the suite peers a kind node with two FRR Pods
# through frr-k8s, and nothing else reaches it. It loads no run-scoped image,
# so it never schedules build-e2e-images. Any other deploy/ or hack/ edit
# reaches it only under ci:full: such an edit reaches e2e-infra through the
# canary, and listing it here would start a self-hosted kind job for every
# helper change.
cond=false
if filter_on tests_bgp_fabric; then cond=true; fi
e2e_bgp_fabric=$(or_force "$cond")

# One upgrade job per operator whose code changed (go_common included, as for
# the e2e-operator legs) or whose own suite changed, and every operator when an
# input all the upgrade jobs share changed.
upgrade_ops=""
for op in $ALL_OPERATORS; do
  if op_is_changed "$op" || filter_on "tests_operator_upgrade_${op}"; then
    upgrade_ops=$(set_add "$upgrade_ops" "$op")
  fi
done
{ [[ "$force" == "true" ]] || filter_on tests_operator_upgrade; } && upgrade_ops="$ALL_OPERATORS"
e2e_operator_upgrade=$(yesno test -n "$upgrade_ops")

# The Keystone token-path load (hack/keystone-pressure-ab.sh). Its inputs are
# the Keystone service image it compares against main's, which a downstream
# patch under patches/keystone/ changes, and its own harness: the script, the
# dizzy pin in hack/dizzy.sh and the profiles. ci:pressure asks for it on any
# pull request.
#
# Deliberately FILTER_image_keystone rather than membership of changed_services:
# a change to the base images puts every service in that set, and each leg
# spends the better part of an hour of a self-hosted runner on a measurement
# whose subject is Keystone's own code.
cond=false
if filter_on image_keystone || filter_on keystone_pressure || has_label "ci:pressure"; then cond=true; fi
keystone_pressure=$(or_force "$cond")

cond=false
if filter_on tempest_src || has_label "ci:tempest" || [[ "$measure" == "true" ]]; then cond=true; fi
tempest=$(or_force "$cond")

cond=false
if filter_on image_tempest || filter_on images_base; then cond=true; fi
changed_tempest=$(or_force "$cond")

cond=false
if filter_on image_proxy; then cond=true; fi
changed_proxy=$(or_force "$cond")

cond=false
if filter_on image_ovn; then cond=true; fi
changed_ovn=$(or_force "$cond")

cond=false
if filter_on image_libvirt; then cond=true; fi
changed_libvirt=$(or_force "$cond")

cond=false
if filter_on actionlint; then cond=true; fi
actionlint=$(or_force "$cond")

cond=false
if filter_on docs; then cond=true; fi
docs=$(or_force "$cond")

cond=false
if filter_on helm; then cond=true; fi
helm=$(or_force "$cond")

cond=false
if filter_on target_cluster_chart; then cond=true; fi
target_cluster_chart=$(or_force "$cond")
# ---------------------------------------------------------------------------
# 4. Matrices
# ---------------------------------------------------------------------------

# test / test-integration: common plus every operator whose code is affected.
test_targets=""
if [[ "$force" == "true" ]] || filter_on go_common || filter_on makefile; then
  test_targets="common"
fi
for op in $ALL_OPERATORS; do
  if op_is_changed "$op" || filter_on makefile; then
    test_targets=$(set_add "$test_targets" "$op")
  fi
done
# The keystone and placement unit tests read the nova chart's egress hook, so an
# edit to it runs their test legs too. Nothing else of theirs: the hook ships in
# the nova chart.
if filter_on nova_chart_egress; then
  test_targets=$(set_add "$test_targets" keystone placement)
fi

# changed-operators: the operators whose own sources changed.
# hack/ci-resolve-e2e-images.sh reads this to decide which operator images
# build-e2e-images still has to build; it reuses the rest from main.
changed_operators="$op_changed"
if filter_on makefile; then
  changed_operators=$(set_add "$changed_operators" "$CANARY_OPERATOR")
fi

# e2e-operator legs.
e2e_ops="$op_changed"
for svc in $SERVICE_OPERATORS; do
  set_has "$changed_services" "$svc" && e2e_ops=$(set_add "$e2e_ops" "$svc")
done
filter_on image_ovn && e2e_ops=$(set_add "$e2e_ops" ovn)
filter_on image_proxy && e2e_ops=$(set_add "$e2e_ops" keystone)
for op in $ALL_OPERATORS; do
  filter_on "tests_e2e_${op}" && e2e_ops=$(set_add "$e2e_ops" "$op")
done
[[ "$canary" == "true" ]] && e2e_ops=$(set_add "$e2e_ops" "$CANARY_OPERATOR")
filter_on e2e_openbao && e2e_ops=$(set_add "$e2e_ops" barbican)
# A K-ORC pin change is proven only by a job that runs hack/ci-deploy-korc.sh;
# the c5c3 leg is the cheapest of them (image reused from main).
filter_on e2e_korc && e2e_ops=$(set_add "$e2e_ops" c5c3)
[[ "$force" == "true" ]] && e2e_ops="$ALL_OPERATORS"

# On a push the operator matrix keeps today's publish semantics: it drives
# build-and-push, merge-operator-images and helm-push, not the e2e jobs.
if [[ "${EVENT_NAME}" == "push" && "$is_tag" != "true" ]]; then
  e2e_ops=""
  if filter_on go_common || filter_on publish_legacy; then
    e2e_ops="$ALL_OPERATORS"
  else
    for op in $ALL_OPERATORS; do
      if filter_on "$op" || filter_on "image_${op}"; then
        e2e_ops=$(set_add "$e2e_ops" "$op")
      fi
    done
  fi
fi

# Tempest legs, by service. A change to something every leg shares (the image,
# the base images, the runner) exercises every leg; a config edit under
# tests/tempest/<svc>-*/ narrows it to that service; the ci:tempest label
# narrows it to the services the pull request touches, and falls back to
# keystone when it touches none. ci:measure-sizing measures every leg.
tempest_services=""
if [[ "$tempest" == "true" ]]; then
  any_tempest_service_filter=false
  for svc in $TEMPEST_ALL_SERVICES; do
    if filter_on "tempest_${svc}"; then any_tempest_service_filter=true; fi
  done

  if [[ "$force" == "true" || "$measure" == "true" ]] || filter_on image_tempest || filter_on images_base ||
    { filter_on tempest_src && [[ "$any_tempest_service_filter" == "false" ]]; }; then
    tempest_services="$TEMPEST_ALL_SERVICES"
  else
    for svc in $TEMPEST_ALL_SERVICES; do
      if filter_on "tempest_${svc}" || op_is_changed "$svc" ||
        filter_on "image_${svc}" || filter_on "tests_e2e_${svc}" ||
        leg_dep_is_changed "$svc"; then
        tempest_services=$(set_add "$tempest_services" "$svc")
      fi
    done
    if [[ -z "$tempest_services" ]]; then
      tempest_services="keystone"
    fi
  fi
fi

has_e2e_operators=$(yesno test -n "$e2e_ops")

build_e2e_images=false
if [[ "$has_e2e_operators" == "true" || "$e2e_chaos" == "true" || "$e2e_chaos_random" == "true" ||
  "$e2e_brownfield_kolla" == "true" ||
  "$e2e_prometheus" == "true" || "$e2e_controlplane" == "true" ||
  "$e2e_controlplane_sso" == "true" || "$e2e_external_keystone" == "true" ||
  "$e2e_autoscaling" == "true" ||
  "$e2e_multicluster" == "true" || "$e2e_orders_multicluster" == "true" ||
  "$e2e_ovn_overlay" == "true" ||
  "$e2e_nova_libvirt" == "true" || "$keystone_pressure" == "true" ||
  "$e2e_operator_upgrade" == "true" || "$tempest" == "true" ]]; then
  build_e2e_images=true
fi
# The build job only runs on pull requests; a push resolves it away so the
# publish path is never gated on it.
[[ "${EVENT_NAME}" == "push" && "$is_tag" != "true" ]] && build_e2e_images=false

# ---------------------------------------------------------------------------
# 5. The night
#
# A scheduled or dispatched run is the night: every e2e-chaos leg, the random
# chaos run and the brownfield Kolla job against the ref, on the images
# build-e2e-images builds. Paths and labels mean
# nothing on it, so every FILTER_* and PR_LABELS value is ignored. This runs
# last and overrides every flag above, the tag force and the push branch
# included.
# ---------------------------------------------------------------------------
if [[ "${EVENT_NAME}" == "schedule" || "${EVENT_NAME}" == "workflow_dispatch" ]]; then
  for flag in go docs helm target_cluster_chart e2e_infra e2e_prometheus \
    e2e_controlplane e2e_controlplane_sso e2e_external_keystone \
    e2e_autoscaling e2e_multicluster e2e_orders_multicluster e2e_ovn_overlay \
    e2e_nova_libvirt e2e_bgp_fabric e2e_operator_upgrade tempest \
    keystone_pressure measure \
    actionlint changed_tempest changed_proxy changed_ovn changed_libvirt \
    has_e2e_operators; do
    printf -v "$flag" false
  done
  e2e_chaos=true
  e2e_chaos_random=true
  e2e_brownfield_kolla=true
  build_e2e_images=true
  changed_operators=""
  changed_services=""
  tempest_services=""
  test_targets=""
  e2e_ops=""
  upgrade_ops=""
fi

# ---------------------------------------------------------------------------
# 6. Emit
# ---------------------------------------------------------------------------
emit go "$go"
emit docs "$docs"
emit helm "$helm"
emit target-cluster-chart "$target_cluster_chart"

emit e2e-infra "$e2e_infra"
emit e2e-chaos "$e2e_chaos"
emit e2e-chaos-random "$e2e_chaos_random"
emit e2e-brownfield-kolla "$e2e_brownfield_kolla"
emit e2e-prometheus "$e2e_prometheus"
emit e2e-controlplane "$e2e_controlplane"
emit e2e-controlplane-sso "$e2e_controlplane_sso"
emit e2e-external-keystone "$e2e_external_keystone"
emit e2e-autoscaling "$e2e_autoscaling"
emit e2e-multicluster "$e2e_multicluster"
emit e2e-orders-multicluster "$e2e_orders_multicluster"
emit e2e-ovn-overlay "$e2e_ovn_overlay"
emit e2e-nova-libvirt "$e2e_nova_libvirt"
emit e2e-bgp-fabric "$e2e_bgp_fabric"
emit e2e-operator-upgrade "$e2e_operator_upgrade"
emit tempest "$tempest"
emit keystone-pressure "$keystone_pressure"
emit measure-sizing "$measure"
emit actionlint "$actionlint"

emit changed-tempest "$changed_tempest"
emit changed-proxy "$changed_proxy"
emit changed-ovn "$changed_ovn"
emit changed-libvirt "$changed_libvirt"
emit build-e2e-images "$build_e2e_images"
emit has-e2e-operators "$has_e2e_operators"

emit changed-operators "$(json_list "$(order_by "$ALL_OPERATORS" "$changed_operators")")"
emit changed-services "$(json_list "$(order_by "$SERVICE_OPERATORS" "$changed_services")")"
emit tempest-services "$(json_list "$(order_by "$TEMPEST_ALL_SERVICES" "$tempest_services")")"

emit test-targets "$(matrix_of target "$(order_by "common $ALL_OPERATORS" "$test_targets")")"
emit e2e-operators "$(matrix_of operator "$(order_by "$ALL_OPERATORS" "$e2e_ops")")"
emit e2e-operator-upgrade-operators "$(matrix_of operator "$(order_by "$ALL_OPERATORS" "$upgrade_ops")")"
