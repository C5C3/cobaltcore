#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the check-validation-parity audit: the verdicts of V2 to V5 and the
# exit status they lead to, the six anchor categories and the two notes of
# V3, the fixture count of V1, and the temporary directory.
#
# The audit cds to the directory four levels above itself, so setup copies it,
# with the awk helper beside it, into a tree under $BATS_TEST_TMPDIR. The tree
# holds one operator, demo, that passes every check, and each test changes
# what its case is about. The audit runs with TMPDIR set to an empty directory.
#
# Left out, because they never change the exit status: the marker and webhook
# helper counts of V1, the notes about an operator without a webhook, and the
# notes of V5 about a resource without a CRD or without a fixture. Needs no
# tool beyond the ones every test uses.
#
# Usage: bin/bats tests/unit/ci/check_validation_parity_audit.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SKILL_DIR=".claude/skills/check-validation-parity/scripts"
API="operators/demo/api/v1alpha1"
CORPUS="tests/e2e/demo/invalid-cr"
COMMON_TYPES="internal/common/types/types.go"

# write_suite <substring>...: the suite of the corpus, which applies its one
# fixture and asserts each substring of the error.
write_suite() {
  local substring
  {
    printf -- '- create:\n    file: 00-region.yaml\n    expect:\n'
    for substring in "$@"; do
      printf "    - check:\n        (contains(\$error, '%s')): true\n" "$substring"
    done
  } >"$TREE/$CORPUS/chainsaw-test.yaml"
}

# The operator carries one source for each anchor category but server-phrase:
# a literal, a format string, a MinLength boundary and a json tag in its Go
# files, and a name that only the fixture holds. The fixture has no region
# key, because field-path would take that key in place of the json tag.
setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  AUDIT_TMP="$BATS_TEST_TMPDIR/audit-tmp"
  mkdir -p "$AUDIT_TMP" "$TREE/$SKILL_DIR" "$TREE/$API" "$TREE/$CORPUS" \
    "$TREE/operators/demo/config/crd/bases" "$TREE/operators/demo/config/webhook" \
    "$TREE/$(dirname "$COMMON_TYPES")"
  cp "$PROJECT_ROOT/$SKILL_DIR/audit-validation-parity.sh" \
    "$PROJECT_ROOT/$SKILL_DIR/anchor-error-substrings.awk" "$TREE/$SKILL_DIR/"
  cat >"$TREE/$API/demo_types.go" <<'EOF'
package v1alpha1

// +kubebuilder:validation:XValidation:rule="self.replicas > 0",message="replicas must be positive"
type DemoSpec struct {
	// +kubebuilder:validation:MinLength=1
	Region string `json:"region"`
}
EOF
  cat >"$TREE/$API/demo_webhook.go" <<'EOF'
package v1alpha1

func (d *Demo) validate() {
	field.Invalid(path, d.Spec.Region, "region must name a data center")
	field.Invalid(path, n, fmt.Sprintf("replicas must be at most %d per zone", limit))
}
EOF
  echo 'package v1alpha1' >"$TREE/$API/demo_webhook_test.go"
  # With no Go file here, the audit ends on an empty array under Bash 3.2.
  echo 'package types' >"$TREE/$COMMON_TYPES"
  printf '  names:\n    kind: Demo\n    plural: demos\n' \
    >"$TREE/operators/demo/config/crd/bases/demos.yaml"
  cat >"$TREE/operators/demo/config/webhook/manifests.yaml" <<'EOF'
kind: ValidatingWebhookConfiguration
webhooks:
- rules:
  - operations: [CREATE]
    resources:
    - demos
EOF
  printf 'kind: Demo\nmetadata:\n  name: antarctica\n' >"$TREE/$CORPUS/00-region.yaml"
  write_suite 'region must name a data center'
}

# run_audit: runs the staged audit with its temporary files in $AUDIT_TMP.
run_audit() {
  run with_stubs env TMPDIR="$AUDIT_TMP" bash "$TREE/$SKILL_DIR/audit-validation-parity.sh"
}

# verdicts <verdict>: the lines of the last run that start with [<verdict>].
verdicts() {
  grep "^\[$1\]" <<<"$output" || true
}

@test "a complete operator passes every check and the audit exits 0" {
  run_audit
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "each check passes once" \
    "[PASS] demo: demo_webhook.go is paired with demo_webhook_test.go
[PASS] demo invalid-cr: 1/1 anchored (go 1)
[PASS] all 1 XValidation rule(s) carry a message=
[PASS] demo: $CORPUS/chainsaw-test.yaml wires 1 fixture reference(s)
[PASS] demo: validated resource demos (Demo) is applied by a rejection corpus
[PASS] no validation-parity findings" "$(verdicts PASS)"
  assert_eq "nothing fails" "" "$(verdicts FAIL)"
}

@test "a tree without an operator that has api/ exits 1 before the first check" {
  rm -r "$TREE/operators/demo/api"
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the finding is the only line" \
    "[FAIL] no operators with api/ found under operators/" "$output"
}

@test "V2 fails a webhook without its unit-test file" {
  rm "$TREE/$API/demo_webhook_test.go"
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the finding names the webhook and the missing file" \
    "[FAIL] demo: $API/demo_webhook.go has no paired $API/demo_webhook_test.go
[FAIL] 1 validation-parity finding(s)" "$(verdicts FAIL)"
}

@test "V3 fails an error substring that nothing carries" {
  write_suite 'region must name a data center' 'tags need an owner'
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the finding names the substring and its suite" \
    "[FAIL] demo invalid-cr: contains(\$error, 'tags need an owner') — no Go literal or marker, fmt template, schema/server phrase, field path, or fixture value carries it; stale assertion? ($CORPUS/chainsaw-test.yaml)
[FAIL] 1 validation-parity finding(s)" "$(verdicts FAIL)"
  assert_contains "the summary of the suite counts the anchored one alone" \
    "$(verdicts INFO)" "[INFO] demo invalid-cr: 1/2 anchored (go 1)"
}

@test "V3 fails a schema phrase whose boundary no marker and no CRD carries" {
  write_suite 'should be at least 2 chars long'
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the finding names the stale boundary" \
    "[FAIL] demo invalid-cr: contains(\$error, 'should be at least 2 chars long') — boundary minLength=2 is carried by no marker or CRD value; stale boundary? ($CORPUS/chainsaw-test.yaml)
[FAIL] 1 validation-parity finding(s)" "$(verdicts FAIL)"
  assert_contains "the summary of the suite counts no anchored one" \
    "$(verdicts INFO)" "[INFO] demo invalid-cr: 0/1 anchored (none)"
}

@test "V3 anchors one substring in each of the six categories" {
  write_suite 'region must name a data center' 'replicas must be at most 5 per zone' \
    'should be at least 1 chars long' 'Duplicate value' 'spec.region' 'antarctica'
  run_audit
  assert_eq "the audit exits 0" 0 "$status"
  assert_contains "the pass line counts each category once" "$(verdicts PASS)" \
    "[PASS] demo invalid-cr: 6/6 anchored (go 1, template 1, schema-phrase 1, server-phrase 1, field-path 1, fixture 1)"
}

@test "V3 notes a suite that asserts Required value and the audit exits 0" {
  write_suite 'Required value'
  run_audit
  assert_eq "the audit exits 0" 0 "$status"
  assert_contains "the note says why the assertion is doubtful" "$(verdicts INFO)" \
    "[INFO] demo invalid-cr: asserts 'Required value' — on a cluster the defaulting webhook writes an omitted non-pointer field back as {} / \"\" and the next rule answers; confirm the field is a pointer or the webhook's own field.Required ($CORPUS/chainsaw-test.yaml)"
  assert_contains "the substring still counts as anchored" "$(verdicts PASS)" \
    "[PASS] demo invalid-cr: 1/1 anchored (server-phrase 1)"
}

@test "V3 notes a suite that asserts no error substring and the audit exits 0" {
  write_suite
  run_audit
  assert_eq "the audit exits 0" 0 "$status"
  assert_contains "the note names the suite" "$(verdicts INFO)" \
    "[INFO] demo invalid-cr: $CORPUS/chainsaw-test.yaml asserts no \$error substrings"
  assert_not_contains "the suite gets no anchored line" "$output" "anchored ("
}

@test "V4 fails a CEL rule without a message" {
  printf 'package types\n\n// +kubebuilder:validation:XValidation:rule="self.zones < 4"\n' \
    >"$TREE/$COMMON_TYPES"
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the finding names the file and the line" \
    "[FAIL] XValidation rule without message= — $COMMON_TYPES:3
[FAIL] 1 validation-parity finding(s)" "$(verdicts FAIL)"
  assert_not_contains "V4 prints no pass line beside the finding" \
    "$(verdicts PASS)" "carry a message="
}

@test "V5 fails a corpus without a suite" {
  # A corpus of one kind, beside the complete invalid-cr.
  mkdir "$TREE/tests/e2e/demo/invalid-zone-cr"
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the finding names the corpus" \
    "[FAIL] demo: tests/e2e/demo/invalid-zone-cr/ exists but has no chainsaw-test.yaml — fixtures are unreachable
[FAIL] 1 validation-parity finding(s)" "$(verdicts FAIL)"
}

@test "V5 fails a suite that references no numbered fixture" {
  echo "(contains(\$error, 'region must name a data center')): true" \
    >"$TREE/$CORPUS/chainsaw-test.yaml"
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the finding names the suite" \
    "[FAIL] demo: $CORPUS/chainsaw-test.yaml references no [0-9][0-9][0-9]?-*.yaml fixture
[FAIL] 1 validation-parity finding(s)" "$(verdicts FAIL)"
}

@test "V5 reports a validating webhook without a corpus as a GAP and the audit exits 0" {
  rm -r "${TREE:?}/$CORPUS"
  run_audit
  assert_eq "the audit exits 0" 0 "$status"
  assert_contains "the note names both places a corpus can be" "$(verdicts INFO)" \
    "[INFO] demo: GAP — validating webhook registered but no tests/e2e/demo/invalid-cr/ or invalid-*-cr/ rejection corpus (grade per the skill report)"
  assert_contains "the gap is no finding" "$(verdicts PASS)" "[PASS] no validation-parity findings"
}

@test "V1 counts the fixtures with two and with three digits" {
  local name
  for name in 1-one-digit 100-three-digits 1000-four-digits zone; do
    cp "$TREE/$CORPUS/00-region.yaml" "$TREE/$CORPUS/$name.yaml"
  done
  run_audit
  assert_eq "the audit exits 0" 0 "$status"
  assert_contains "00-region.yaml and 100-three-digits.yaml count" "$(verdicts INFO)" \
    "[INFO] corpus  $CORPUS: 2 rejection fixture(s)"
}

@test "the audit removes the directory it made under TMPDIR" {
  # The call log proves that the directory was there.
  stub_on mktemp '*' --exec "exec '$(command -v mktemp)' \"\$@\""
  run_audit
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the audit made one directory, under TMPDIR" \
    "-d $AUDIT_TMP/validation-parity.XXXXXX" "$(stub_calls mktemp)"
  assert_eq "the directory TMPDIR names is empty" "" "$(ls -A "$AUDIT_TMP")"
}
