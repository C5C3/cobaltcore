#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the check-crd-drift audit on fixtures: the layers C1 to C4, the
# inventory line of a CRD, the make target that --full chains, the exit
# status and the number of findings in its summary.
#
# The audit cds to the directory four levels above itself, so setup copies it
# into a temporary tree that holds one operator in sync, alpha: the CRD
# widgets.yaml, its chart copy, which has one more comment line, and the types
# Widget and WidgetList of one file with their DeepCopy code. A test of a
# finding changes the tree and compares every [FAIL] line of the run, the
# summary included. A fake make answers where a test checks that the audit
# calls it or does not.
#
# The audit and its fixtures need Bash, awk, sed, grep, diff, find and the
# coreutils. Left out is the target itself, make verify-crd-sync.
#
# Usage: bin/bats tests/unit/ci/check_crd_drift_audit.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

AUDIT=".claude/skills/check-crd-drift/scripts/audit-crd-drift.sh"

# stage_operator <name> <crd>: an operator in sync with the CRD <crd>.yaml.
stage_operator() {
  local op="$TREE/operators/$1" crd="$2.yaml"
  mkdir -p "$op/api/v1alpha1" "$op/config/crd/bases" "$op/helm/$1-operator/crds"
  cat >"$op/api/v1alpha1/widget_types.go" <<'EOF'
// +kubebuilder:object:root=true

type Widget struct {

// +kubebuilder:object:root=true

type WidgetList struct {
EOF
  cat >"$op/api/v1alpha1/zz_generated.deepcopy.go" <<'EOF'
func (in *Widget) DeepCopyInto(out *Widget) {
func (in *WidgetList) DeepCopyInto(out *WidgetList) {
EOF
  cat >"$op/config/crd/bases/$crd" <<'EOF'
# The audit compares neither this line nor the one above it in the chart copy.
kind: CustomResourceDefinition
spec:
  versions:
  - name: v1alpha1
    additionalPrinterColumns:
    - jsonPath: .status.phase
    x-kubernetes-validations: []
EOF
  {
    echo "# SOURCE: operators/$1/config/crd/bases/$crd"
    cat "$op/config/crd/bases/$crd"
  } >"$op/helm/$1-operator/crds/$crd"
}

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  API="$TREE/operators/alpha/api/v1alpha1"
  BASES="$TREE/operators/alpha/config/crd/bases"
  CRDS="$TREE/operators/alpha/helm/alpha-operator/crds"
  mkdir -p "$TREE/${AUDIT%/*}"
  cp "$PROJECT_ROOT/$AUDIT" "$TREE/$AUDIT"
  stage_operator alpha widgets
}

@test "an operator in sync passes every check, exits 0 and calls no make" {
  stub_on make '*'
  run with_stubs bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "each check passes, with the comments left out" \
    "[PASS] alpha: 1 CRD base(s) under operators/alpha/config/crd/bases
[PASS] alpha: widgets.yaml mirrors base (modulo comments)
[PASS] alpha: helm widgets.yaml traces back to a base
[PASS] alpha: Widget has DeepCopy block
[PASS] alpha: WidgetList has DeepCopy block
[PASS] no CRD-drift findings" "$(grep '^\[PASS\]' <<<"$output")"
  assert_eq "the inventory describes the CRD" \
    "[INFO] alpha/widgets.yaml: versions=[v1alpha1] printer-cols=1 cel-rules=1 non-comment-lines base=7 helm=7 delta=0" \
    "$(grep 'versions=' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
  assert_eq "make is not called" "" "$(stub_calls make)"
}

@test "a tree without an api/ directory is one finding and exits 1" {
  rm -r "$TREE/operators/alpha/api"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it prints nothing but the finding" \
    "[FAIL] no operators with api/ found under operators/" "$output"
}

# Both C1 tests remove the chart copy too, which C3 would report as an orphan.
@test "C1 fails on an operator without a bases directory" {
  rm -r "$BASES" "$CRDS/widgets.yaml"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the missing directory is the only finding" \
    "[FAIL] alpha: missing operators/alpha/config/crd/bases (run: make manifests OPERATOR=alpha)
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "C1 fails on a bases directory without a CRD" {
  rm "$BASES/widgets.yaml" "$CRDS/widgets.yaml"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the empty directory is the only finding" \
    "[FAIL] alpha: operators/alpha/config/crd/bases has no CRD YAML (run: make manifests OPERATOR=alpha)
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

# The line is no comment, so the # in it must not hide it from the audit.
@test "C2 fails on a chart copy that differs from its base" {
  echo '    served: true # in the copy alone' >>"$CRDS/widgets.yaml"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the copy is the only finding" \
    "[FAIL] alpha: widgets.yaml drifts from base — run: make sync-crds OPERATOR=alpha
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "C2 fails on a base without a chart copy" {
  rm "$CRDS/widgets.yaml"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the missing copy is the only finding" \
    "[FAIL] alpha: widgets.yaml present in bases/ but missing under helm/alpha-operator/crds/
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "C2 fails on a chart without a crds directory" {
  rm -r "$CRDS"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the missing directory is the only finding" \
    "[FAIL] alpha: missing operators/alpha/helm/alpha-operator/crds
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "C3 fails on a chart CRD without a base" {
  echo 'kind: CustomResourceDefinition' >"$CRDS/gadgets.yaml"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the orphan is the only finding" \
    "[FAIL] alpha: orphan gadgets.yaml in helm/alpha-operator/crds/ — no base under operators/alpha/config/crd/bases/
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

# The function of WidgetList, whose name starts with Widget, stays.
@test "C4 fails on a root type without a DeepCopy function" {
  echo 'func (in *WidgetList) DeepCopyInto(out *WidgetList) {' >"$API/zz_generated.deepcopy.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the type is the only finding" \
    "[FAIL] alpha: Widget marked as CRD root but no DeepCopy in operators/alpha/api/v1alpha1/zz_generated.deepcopy.go — run: make generate OPERATOR=alpha
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "C4 fails on an operator without zz_generated.deepcopy.go" {
  rm "$API/zz_generated.deepcopy.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the missing file is the only finding" \
    "[FAIL] alpha: missing operators/alpha/api/v1alpha1/zz_generated.deepcopy.go — run: make generate OPERATOR=alpha
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "C4 reports a root marker without a struct after it with exit 0" {
  printf '%s\n' 'type Gadget struct {' '// +kubebuilder:object:root=true' >"$API/gadget_types.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "an [INFO] line gives the place of the marker" \
    "[INFO] alpha: marker at operators/alpha/api/v1alpha1/gadget_types.go:2 has no struct directly after it" \
    "$(grep 'marker at' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "--full passes when make verify-crd-sync exits 0" {
  stub_on make '*'
  run with_stubs bash "$TREE/$AUDIT" --full
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the target passes" "[PASS] make verify-crd-sync: clean" \
    "$(grep 'make verify-crd-sync:' <<<"$output")"
  assert_eq "make runs that target alone" "verify-crd-sync" "$(stub_calls make)"
}

@test "--full fails when make verify-crd-sync exits 1" {
  stub_on make '*' --rc 1
  run with_stubs bash "$TREE/$AUDIT" --full
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the target is the only finding" \
    "[FAIL] make verify-crd-sync: drift detected (see output above)
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
  assert_eq "make runs that target alone" "verify-crd-sync" "$(stub_calls make)"
}

# Their CRDs have different names, so a check that reads the directory of the
# wrong operator does not find its file.
@test "of two operators only the drifting one fails" {
  stage_operator beta gadgets
  echo '    served: true' >>"$TREE/operators/beta/helm/beta-operator/crds/gadgets.yaml"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the copy of beta is the only finding" \
    "[FAIL] beta: gadgets.yaml drifts from base — run: make sync-crds OPERATOR=beta
[FAIL] 1 CRD-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
  assert_eq "alpha passes every check, and beta all but that one" \
    "[PASS] alpha: 1 CRD base(s) under operators/alpha/config/crd/bases
[PASS] beta: 1 CRD base(s) under operators/beta/config/crd/bases
[PASS] alpha: widgets.yaml mirrors base (modulo comments)
[PASS] alpha: helm widgets.yaml traces back to a base
[PASS] beta: helm gadgets.yaml traces back to a base
[PASS] alpha: Widget has DeepCopy block
[PASS] alpha: WidgetList has DeepCopy block
[PASS] beta: Widget has DeepCopy block
[PASS] beta: WidgetList has DeepCopy block" "$(grep '^\[PASS\]' <<<"$output")"
}
