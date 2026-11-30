#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify audit-service-parity.sh, the audit of the check-service-parity skill:
#   - keystone and glance, complete, pass, and keystone's missing
#     registration is a recorded deviation, so an [INFO]
#   - releases/ without a release directory fails
#   - a glance that lacks what the checks P1 to P13 ask for fails with one
#     [FAIL] line per check, while keystone, complete in the same tree, gets
#     none
#   - placement without a maintenance CronJob is a recorded deviation, so the
#     audit passes
#
# The audit cds to the directory four levels above itself. setup_file copies
# it into a tree, where stage_service writes what the audit looks for in one
# service: empty files where it asks for a file, and one line where it greps.
# The tree's hack/ci-generate-cleanup-matrix.sh is a fake that prints the two
# package lists. Each test changes a copy of the tree. The releases are 2025.2
# and 2026.1, because the latest one names the services and the e2e variant.
#
# The audit needs jq. The inventory at its end is not checked, and neither is
# a glance that a check does not apply to, such as one without a database.
#
# Usage: bin/bats tests/unit/ci/check_service_parity_audit.bats

load '../../lib/bats/common'

AUDIT=".claude/skills/check-service-parity/scripts/audit-service-parity.sh"
CONTROLLER="operators/c5c3/internal/controller"
CANONICAL_E2E="basic-deployment scale healthcheck httproute network-policy
deletion-cleanup pod-security-restricted invalid-cr gateway-quick-start-smoke"

setup_file() {
  stage_tree "$BATS_FILE_TMPDIR/tree" keystone glance
}

setup() {
  require_tool jq
  TREE="$BATS_TEST_TMPDIR/tree"
  cp -R "$BATS_FILE_TMPDIR/tree" "$TREE"
}

# ---------------------------------------------------------------------------
# Fixture
# ---------------------------------------------------------------------------

# stage_tree <dir> <service>...: write the audit, the files that name all
# services on one line, the fake generator, and each service.
stage_tree() {
  local t="$1" svc packages=''
  shift
  mkdir -p "$t/$(dirname "$AUDIT")" "$t/.github/workflows" "$t/hack"
  cp "$PROJECT_ROOT/$AUDIT" "$t/$AUDIT"
  echo "OPERATORS ?= $*" >"$t/Makefile"
  cat >"$t/.github/workflows/ci.yaml" <<EOF
ALL_OPERATORS: $*
target: [common $*]
target: [integration $*]
for chart in operators/*/helm/*-operator; do
EOF
  for svc in "$@"; do
    packages="$packages,\"$svc\",\"$svc-operator\""
  done
  write_generator "$t" "[${packages#,}]" "[${packages#,}]"
  for svc in "$@"; do
    stage_service "$t" "$svc"
  done
}

# write_generator <dir> <packages> <e2e packages>: the fake that prints both
# lists.
write_generator() {
  printf 'echo %q\n' "cleanup-packages=$2" "cleanup-e2e-packages=$3" \
    >"$1/hack/ci-generate-cleanup-matrix.sh"
}

# stage_service <dir> <service>: write one complete service, all but its
# places in the one-line lists of stage_tree.
stage_service() (
  cd "$1"
  svc="$2"
  kind="$(tr '[:lower:]' '[:upper:]' <<<"${svc:0:1}")${svc:1}"
  op="operators/$svc"
  chart="$op/helm/$svc-operator"
  flux=deploy/bases/operators
  c5c3=operators/c5c3
  mkdir -p "images/$svc" tests/container-images releases/2025.2 releases/2026.1 \
    "$op/dashboards" "$op/api/v1alpha1" "$op/internal/controller" "$chart/crds" "$chart/tests" \
    "tests/e2e/$svc/basic-deployment-2026-1" "$flux/releases" deploy/bases/devstack/base \
    "docs/reference/$svc" "docs/guides/$svc" docs/.vitepress \
    "$CONTROLLER" "$c5c3/api/v1alpha1" "$c5c3/helm/c5c3-operator/templates"

  # P1 and P2
  : >"images/$svc/image.nix"
  : >"tests/container-images/verify_$svc.sh"
  for rel in 2025.2 2026.1; do
    echo "$svc: \"1.0.0\"" >>"releases/$rel/source-refs.yaml"
    echo "$svc: {}" >>"releases/$rel/extra-packages.yaml"
  done
  : >"$op/go.mod"
  printf '\t./%s\n' "$op" >>go.work
  echo '{"vendorHash": "sha256-demo"}' >"$op/vendor.json"

  # P3 and P4; the audit takes the unittest suites of keystone as its reference
  : >"$chart/Chart.yaml"
  : >"$chart/crds/crd.yaml"
  : >"$chart/values.schema.json"
  : >"$chart/tests/deployment_test.yaml"
  : >"$op/dashboards/$svc-operator.json"
  : >"$op/dashboards/dashboard_test.go"

  # P5; the filter of the image only ends in the name of the operator's
  printf '%s\n' "$svc:" "  - '$op/**'" "image_$svc:" "  - 'images/$svc/**'" \
    >>.github/ci-filters.yaml

  # P6, with the targetclusterref fixture of P12
  # shellcheck disable=SC2086 # one directory per word
  (cd "tests/e2e/$svc" && mkdir $CANONICAL_E2E)
  : >"tests/e2e/$svc/invalid-cr/01-targetclusterref-empty-name.yaml"

  # P7, with the mention in each file that makes the audit ask for the
  # un-suspend, the digest target and the ServiceMonitor toggle
  echo "name: $svc-operator-image-digest" >"$flux/releases/$svc-operator.yaml"
  echo "name: $svc-system" >>"$flux/namespaces.yaml"
  echo "  - $svc-operator.yaml" >>"$flux/releases/kustomization.yaml"
  echo "name: $svc-operator" >>deploy/bases/devstack/base/kustomization.yaml
  echo "serviceMonitor:" >"$chart/values.yaml"
  cat >>hack/deploy-infra.sh <<EOF
kubectl patch helmrelease $svc-operator -n $svc-system \\
  --type merge -p '{"spec":{"suspend":false}}'
enable_operator_servicemonitor $svc-operator $svc-system
EOF
  echo "\"$svc-operator|$svc-system|image\"" >>hack/refresh-operator-image-digests.sh

  # P8 and P9
  : >"docs/reference/$svc/index.md"
  : >"docs/reference/$svc/$svc-crd.md"
  : >"docs/reference/$svc/$svc-reconciler.md"
  : >"docs/guides/$svc/enable-$svc-operator-metrics.md"
  : >"docs/guides/$svc/enable-$svc-operator-networkpolicy.md"
  echo "link: '/reference/$svc/'" >>docs/.vitepress/sidebar.ts
  echo "type Service${kind}Spec struct" >>"$c5c3/api/v1alpha1/controlplane_types.go"
  : >"$CONTROLLER/reconcile_$svc.go"
  echo "conditionType${kind}Ready" >>"$CONTROLLER/controlplane_controller.go"
  echo "- $svc.openstack.c5c3.io" >>"$c5c3/helm/c5c3-operator/templates/_rbac-rules.tpl"

  # P10 to P12
  printf '%s\n' DatabaseSpec TargetClusterRef >"$op/api/v1alpha1/${svc}_types.go"
  echo TargetClusterRefImmutable >"$op/api/v1alpha1/${svc}_webhook.go"
  printf '%s\n' job.EnsureCronJob naming.APISelectorLabels naming.ComponentLabels \
    naming.ExcludeJobPods multicluster-runtime/pkg/builder SweepRemoteChildren \
    >"$op/internal/controller/reconcile.go"

  # keystone, the reference, has chaos suites without its name and registers
  # no service for itself.
  if [ "$svc" = keystone ]; then
    mkdir -p tests/e2e-chaos/operator-pod-kill
    return
  fi
  # The rest of P6, and P13
  mkdir -p "tests/e2e-chaos/$svc-pod-kill"
  echo "func desired${kind}Registration" >>"$CONTROLLER/builtin_registrations.go"
  echo "desired${kind}Registration(cp)" >>"$CONTROLLER/reconcile_serviceaccounts.go"
  cat >>"$CONTROLLER/reconcile_$svc.go" <<EOF
reconcileBuiltinRegistration(ctx, cp, desired${kind}Registration(cp))
foldBuiltinRegistrationReady(cp, child, conditionType${kind}Ready)
registration := &c5c3v1alpha1.KeystoneService{
EOF
)

# rewrite <file> <sed script>: edit a file of the tree in place (BSD and GNU
# sed).
rewrite() {
  sed "$2" "$TREE/$1" >"$BATS_TEST_TMPDIR/rewritten"
  mv "$BATS_TEST_TMPDIR/rewritten" "$TREE/$1"
}

# assert_reported <description> <line>: the last run printed this whole line.
assert_reported() {
  assert_contains "$1" $'\n'"$output"$'\n' $'\n'"$2"$'\n'
}

# assert_findings <finding>...: the audit of the tree exits 1, its [FAIL]
# lines are these findings of glance in this order, and its last line counts
# them.
assert_findings() {
  local finding expected=''
  for finding in "$@"; do
    expected="${expected}[FAIL] glance: $finding"$'\n'
  done
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it reports these findings and no other" \
    "${expected}[FAIL] $# service-parity finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a complete keystone and glance pass, with keystone's registration as a recorded deviation" {
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_reported "both services are checked" "[INFO] services: keystone glance "
  assert_reported "keystone registers nothing" \
    "[INFO] keystone: builtin_registrations.go builds desiredKeystoneRegistration — allowed deviation (P13:registration)"
  assert_reported "glance registers itself" \
    "[PASS] glance: builtin_registrations.go builds desiredGlanceRegistration"
  assert_not_contains "nothing fails" "$output" "[FAIL]"
  assert_eq "the last line is the verdict" "[PASS] no service-parity findings" "${lines[${#lines[@]}-1]}"
}

@test "a releases/ that holds no directory fails" {
  rm -r "$TREE/releases"
  mkdir "$TREE/releases"
  : >"$TREE/releases/README.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it reports only this" "[FAIL] no release directories under releases/" "$output"
}

@test "P1 and P2 fail a service without its image layer and its operator module" {
  local rel
  rm "$TREE/images/glance/image.nix" "$TREE/tests/container-images/verify_glance.sh" \
    "$TREE/operators/glance/go.mod"
  # Only the older release can lack the key: the keys of the latest one are
  # the services.
  rewrite releases/2025.2/source-refs.yaml '/glance/d'
  for rel in 2025.2 2026.1; do
    rewrite "releases/$rel/extra-packages.yaml" '/glance/d'
  done
  rewrite go.work '/glance/d'
  rewrite Makefile 's/ glance//'
  echo '{"vendorHash": "md5-demo"}' >"$TREE/operators/glance/vendor.json"
  assert_findings \
    "images/glance/image.nix present" \
    "tests/container-images/verify_glance.sh locks the image contract" \
    "releases/2025.2/source-refs.yaml carries the glance key" \
    "releases/2025.2/extra-packages.yaml carries the glance block" \
    "releases/2026.1/extra-packages.yaml carries the glance block" \
    "operators/glance/ is a Go module" \
    "go.work has a use entry for operators/glance" \
    "Makefile OPERATORS default includes glance" \
    "operators/glance/vendor.json carries a vendor hash"
}

@test "P3 fails a service without its chart and checks no chart file then" {
  rm -r "$TREE/operators/glance/helm"
  # The last finding is the one of P5, whose glob needs the chart's directory.
  assert_findings \
    "operators/glance/helm/glance-operator/Chart.yaml present" \
    "ci.yaml helm-validate loop covers the glance chart"
}

@test "P3 and P4 fail a service without its chart files and its dashboard" {
  local chart=operators/glance/helm/glance-operator
  rm "$TREE/$chart/crds/crd.yaml" "$TREE/$chart/values.schema.json" \
    "$TREE/$chart/tests/deployment_test.yaml" "$TREE/operators/glance/dashboards/"*
  assert_findings \
    "$chart/crds/ carries 0 CRD copy(ies)" \
    "$chart/values.schema.json present (make gen-helm-schema)" \
    "helm-unittest suite deployment_test.yaml at parity with the keystone chart" \
    "operators/glance/dashboards/glance-operator.json present" \
    "dashboard drift test pins panels to registered metrics"
}

@test "P5 fails a service that ci.yaml, ci-filters.yaml and the cleanup lists leave out" {
  # One of the two test matrices still lists glance. Without the glob, the
  # chart loop covers the one chart it names.
  rewrite .github/workflows/ci.yaml '/ALL_OPERATORS/s/ glance//
/integration/s/ glance//
s|operators/\*/helm/\*-operator|operators/keystone/helm/keystone-operator|'
  # The image_glance filter stays and does not count as the glance filter.
  rewrite .github/ci-filters.yaml '/^glance:/d
/operators\/glance/d'
  # Each list still holds one of the two packages, whose names share a prefix.
  write_generator "$TREE" '["keystone","keystone-operator","glance-operator"]' \
    '["keystone","keystone-operator","glance"]'
  assert_findings \
    "ci-filters.yaml watches operators/glance/**" \
    "ci.yaml ALL_OPERATORS lists glance" \
    "ci-filters.yaml declares the glance filter the resolver reads" \
    "every ci.yaml unit/integration test matrix lists glance" \
    "ci.yaml helm-validate loop covers the glance chart" \
    "ci-generate-cleanup-matrix.sh emits glance-operator and glance" \
    "ci-generate-cleanup-matrix.sh emits glance-operator and glance for the e2e sweep"
}

# Above, each list lacks one package. In each of the next two tests, only one
# list does, and it lacks the other package.
@test "P5 fails a service whose operator package only cleanup-packages leaves out" {
  write_generator "$TREE" '["keystone","keystone-operator","glance"]' \
    '["keystone","keystone-operator","glance","glance-operator"]'
  assert_findings "ci-generate-cleanup-matrix.sh emits glance-operator and glance"
}

@test "P5 fails a service whose image package only cleanup-e2e-packages leaves out" {
  write_generator "$TREE" '["keystone","keystone-operator","glance","glance-operator"]' \
    '["keystone","keystone-operator","glance-operator"]'
  assert_findings \
    "ci-generate-cleanup-matrix.sh emits glance-operator and glance for the e2e sweep"
}

@test "P6 fails a service without its e2e suites, its release variant and a chaos suite" {
  local suite
  rm -r "$TREE/tests/e2e/glance/"* "$TREE/tests/e2e-chaos/glance-pod-kill"
  # The variant of the older release counts for none of the suites.
  mkdir "$TREE/tests/e2e/glance/basic-deployment-2025-2"
  set --
  for suite in $CANONICAL_E2E; do
    set -- "$@" "tests/e2e/glance/$suite suite present"
  done
  # The last finding is the one of P12, whose fixture lies in invalid-cr.
  assert_findings "$@" \
    "latest-release variant tests/e2e/glance/basic-deployment-2026-1 present" \
    "at least one chaos suite tests/e2e-chaos/glance-* present (found 0)" \
    "invalid-cr corpus carries a targetclusterref rejection fixture"
}

@test "P7 fails a service without its HelmRelease, its namespace and its kustomization entry" {
  rm "$TREE/deploy/bases/operators/releases/glance-operator.yaml"
  rewrite deploy/bases/operators/namespaces.yaml '/glance/d'
  # A comment still names the file.
  rewrite deploy/bases/operators/releases/kustomization.yaml '/glance/s/-/# -/'
  assert_findings \
    "deploy/bases/operators/releases/glance-operator.yaml present" \
    "deploy/bases/operators/namespaces.yaml declares glance-system" \
    "deploy/bases/operators/releases/kustomization.yaml lists glance-operator.yaml"
}

@test "P7 fails a service that the per-service lists of the deploy scripts leave out" {
  # The patch of glance stays, but suspends.
  rewrite hack/deploy-infra.sh '/patch helmrelease glance/{n
s/false/true/
}
/enable_operator_servicemonitor glance/d'
  rewrite hack/refresh-operator-image-digests.sh '/glance/d'
  assert_findings \
    "hack/deploy-infra.sh un-suspends the glance-operator HelmRelease on the flux ControlPlane path" \
    "hack/refresh-operator-image-digests.sh OPERATOR_DIGEST_TARGETS covers glance-operator" \
    "hack/deploy-infra.sh calls enable_operator_servicemonitor for glance-operator (WITH_PROMETHEUS)"
}

@test "P8 and P9 fail a service without its documentation and its ControlPlane integration" {
  rm "$TREE/docs/reference/glance/"* "$TREE/docs/guides/glance/"* \
    "$TREE/$CONTROLLER/reconcile_glance.go"
  rewrite docs/.vitepress/sidebar.ts '/glance/d'
  rewrite operators/c5c3/api/v1alpha1/controlplane_types.go '/Glance/d'
  rewrite "$CONTROLLER/controlplane_controller.go" '/Glance/d'
  rewrite operators/c5c3/helm/c5c3-operator/templates/_rbac-rules.tpl '/glance/d'
  # The last two findings are those of P13, which reads reconcile_glance.go.
  assert_findings \
    "docs/reference/glance/index.md present" \
    "docs/reference/glance/glance-crd.md present" \
    "docs/reference/glance/glance-reconciler.md present" \
    "docs/guides/glance/enable-glance-operator-metrics.md present" \
    "docs/guides/glance/enable-glance-operator-networkpolicy.md present" \
    "docs/.vitepress/sidebar.ts navigates to /reference/glance/" \
    "ControlPlane ServicesSpec models services.glance" \
    "$CONTROLLER/reconcile_glance.go projects the child" \
    "controlplane_controller.go mirrors a glanceReady condition" \
    "c5c3 chart RBAC helper grants the glance.openstack.c5c3.io group" \
    "reconcile_glance.go projects the registration and folds its readiness into GlanceReady" \
    "deleteOrphanedGlance deletes the KeystoneService registration"
}

@test "P10 to P12 fail a service without its CronJob, its pod labels and its placement" {
  rm "$TREE/tests/e2e/glance/invalid-cr/"*
  rewrite operators/glance/api/v1alpha1/glance_types.go '/TargetClusterRef/d'
  # What an operator without these parts calls instead.
  echo validation.TargetClusterRef >"$TREE/operators/glance/api/v1alpha1/glance_webhook.go"
  printf '%s\n' job.RunJob naming.CommonLabels naming.SelectorLabels \
    controller-runtime/pkg/builder \
    >"$TREE/operators/glance/internal/controller/reconcile.go"
  assert_findings \
    "operator projects at least one recurring-maintenance CronJob (job.EnsureCronJob)" \
    "API Service selector narrows by component (naming.APISelectorLabels)" \
    "pod templates are labelled per component (naming.ComponentLabels)" \
    "API PodDisruptionBudget excludes Job pods (naming.ExcludeJobPods)" \
    "spec.targetClusterRef modelled in operators/glance/api/v1alpha1/glance_types.go" \
    "webhook mirrors targetClusterRef immutability (validation.TargetClusterRefImmutable)" \
    "invalid-cr corpus carries a targetclusterref rejection fixture" \
    "controller wires the multicluster builder (sigs.k8s.io/multicluster-runtime/pkg/builder)" \
    "deletion sweeps remote children (commonreconcile.SweepRemoteChildren)"
}

@test "P10 passes placement without a CronJob as a recorded deviation" {
  rm -r "$TREE"
  stage_tree "$TREE" keystone placement
  rewrite operators/placement/internal/controller/reconcile.go '/EnsureCronJob/d'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_reported "placement has no CronJob" \
    "[INFO] placement: operator projects at least one recurring-maintenance CronJob (job.EnsureCronJob) — allowed deviation (P10:maintenance-cronjob)"
  assert_reported "keystone has one" \
    "[PASS] keystone: operator projects at least one recurring-maintenance CronJob (job.EnsureCronJob)"
  assert_eq "the last line is the verdict" "[PASS] no service-parity findings" "${lines[${#lines[@]}-1]}"
}

@test "P13 fails a service without a registration and checks none of its parts then" {
  rewrite "$CONTROLLER/builtin_registrations.go" '/desiredGlanceRegistration/d'
  rewrite "$CONTROLLER/reconcile_serviceaccounts.go" '/desiredGlanceRegistration/d'
  assert_findings "builtin_registrations.go builds desiredGlanceRegistration"
}

@test "P13 fails a registration that its leg folds but does not project" {
  rewrite "$CONTROLLER/reconcile_glance.go" '/reconcileBuiltinRegistration/d'
  assert_findings \
    "reconcile_glance.go projects the registration and folds its readiness into GlanceReady"
}

@test "P13 fails a registration that nothing folds, aggregates or deletes" {
  # The leg still projects the registration, the other half of its check.
  rewrite "$CONTROLLER/reconcile_glance.go" '/foldBuiltinRegistrationReady/d
/KeystoneService{/d'
  rewrite "$CONTROLLER/reconcile_serviceaccounts.go" '/desiredGlanceRegistration/d'
  assert_findings \
    "reconcile_glance.go projects the registration and folds its readiness into GlanceReady" \
    "reconcile_serviceaccounts.go folds the glance registration into ServiceAccountsReady" \
    "deleteOrphanedGlance deletes the KeystoneService registration"
}
