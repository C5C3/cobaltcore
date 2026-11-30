#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the check-fixture-drift audit on a staged tree.
#
# The audit cds to the directory four levels above itself, so each case runs a
# copy of it, with its helper check_fixture_schema.py, in a temporary tree.
# The tree holds one CRD, one Chainsaw suite with one fixture, one invalid-cr
# corpus whose two Python files are empty, and a Makefile that names both. A
# case changes one of them and asserts the exit status, every [FAIL] line and
# the summary that counts them.
#
# make is a fake. The helper runs for real, so every case is skipped without
# python3 and PyYAML. The last three cases check what the audit does with the
# helper, or without it: they fake python3 or run the audit with a PATH that
# does not hold it. The inventories at the end of the output are left out.
#
# Usage: bin/bats tests/unit/ci/check_fixture_drift_audit.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SKILL_DIR=".claude/skills/check-fixture-drift/scripts"
AUDIT="$SKILL_DIR/audit-fixture-drift.sh"

CRD="operators/keystone/config/crd/bases/keystone.openstack.c5c3.io_keystones.yaml"
SUITE="tests/e2e/keystone/basic"
CORPUS="tests/e2e/keystone/invalid-cr"
V1ALPHA1="keystone.openstack.c5c3.io/v1alpha1"

# In setup_file, because the import would take 40 ms of every test.
setup_file() {
  python3 -c 'import yaml' 2>/dev/null || skip "python3 with PyYAML is not installed"
}

# setup: the tree without drift. The CRD still declares v1alpha0, which it no
# longer serves. A comment of chainsaw-test.yaml names 01-comment.yaml, which
# does not exist and which the audit must not take for a reference.
setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/$SKILL_DIR" "$TREE/${CRD%/*}" "$TREE/$SUITE" "$TREE/$CORPUS"
  cp "$PROJECT_ROOT/$AUDIT" "$PROJECT_ROOT/$SKILL_DIR/check_fixture_schema.py" "$TREE/$SKILL_DIR/"
  cat >"$TREE/$CRD" <<'EOF'
spec:
  group: keystone.openstack.c5c3.io
  names:
    kind: Keystone
  versions:
    - name: v1alpha0
      served: false
    - name: v1alpha1
      served: true
      schema:
        openAPIV3Schema:
          properties:
            spec:
              properties:
                replicas: {type: integer}
                image:
                  properties:
                    tag: {type: string}
                routes:
                  items:
                    properties:
                      host: {type: string}
EOF
  cat >"$TREE/$SUITE/chainsaw-test.yaml" <<'EOF'
spec:
  steps:
    # A step with 01-comment.yaml would need a second Keystone.
    - apply: {file: ./00-keystone.yaml}
EOF
  write_cr "$V1ALPHA1" Keystone >"$TREE/$SUITE/00-keystone.yaml"
  : >"$TREE/$CORPUS/_generate.py"
  : >"$TREE/$CORPUS/test_generate.py"
  printf 'verify-invalid-cr-fixtures:\n\t@python3 %s\n\t@python3 %s\n\nhelp:\n' \
    "$CORPUS/_generate.py --check" "$CORPUS/test_generate.py" >"$TREE/Makefile"
  stub_on make '*'
}

# write_cr <apiVersion> <kind>: print a YAML document whose spec, its last
# key, holds two fields of the CRD.
write_cr() {
  printf -- '---\napiVersion: %s\nkind: %s\nspec:\n  image: {tag: 29.0.0}\n  replicas: 1\n' "$1" "$2"
}

# run_audit [<argument>...]: run the staged audit with the declared fakes.
# PYTHONUTF8 is set because the helper prints dashes that are not ASCII.
run_audit() {
  run with_stubs env LC_ALL=C PYTHONUTF8=1 bash "$TREE/$AUDIT" "$@"
}

# assert_clean: the audit exited 0, its last line says so, and it printed no
# [FAIL] line.
assert_clean() {
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the summary is the last line" "[PASS] no fixture-drift findings" "${lines[${#lines[@]} - 1]}"
  assert_not_contains "no [FAIL] line" "$output" "[FAIL]"
}

# assert_findings <finding>...: the audit exited 1, and its [FAIL] lines are
# the findings in this order and the summary with their number.
assert_findings() {
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the [FAIL] lines are the findings and their count" \
    "$(printf '[FAIL] %s\n' "$@" "$# fixture-drift finding(s)")" \
    "$(grep '^\[FAIL\]' <<<"$output")"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a tree whose fixtures match the CRD passes every check and exits 0" {
  run_audit
  assert_clean
  assert_line "[PASS] all 1 CobaltCore OpenStack CR document(s) use a known kind on a served apiVersion"
  assert_line "[PASS] all 1 document(s) with a spec block validate against their CRD schema"
  assert_line "[PASS] $SUITE/00-keystone.yaml: referenced from chainsaw-test.yaml"
  assert_line "[PASS] $SUITE: chainsaw step 00-keystone.yaml exists"
  assert_line "[INFO] skipped (run with --full to chain make verify-invalid-cr-fixtures)"
  assert_line "[PASS] $CORPUS/_generate.py: run with --check by the make target"
  assert_line "[PASS] $CORPUS/test_generate.py: run by the make target"
  assert_line "[PASS] make target path $CORPUS/_generate.py exists"
  assert_eq "make is not called without --full" "" "$(stub_calls make)"
}

@test "a tree without a CRD base is one [FAIL] and exit 1" {
  rm "$TREE/$CRD"
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it stops after the missing CRDs" \
    "[FAIL] no CRDs under operators/*/config/crd/bases/ — run: make manifests" "$output"
}

@test "X1 fails on a kind that no CRD declares" {
  write_cr "$V1ALPHA1" Keystoen >"$TREE/$SUITE/00-keystone.yaml"
  run_audit
  assert_findings \
    "$SUITE/00-keystone.yaml: kind 'Keystoen' matches no CRD under operators/*/config/crd/bases/"
}

@test "X1 fails on a version that the CRD no longer serves" {
  write_cr keystone.openstack.c5c3.io/v1alpha0 Keystone >"$TREE/$SUITE/00-keystone.yaml"
  run_audit
  assert_findings \
    "$SUITE/00-keystone.yaml: apiVersion 'keystone.openstack.c5c3.io/v1alpha0' is not served for kind Keystone (served: $V1ALPHA1)"
}

# A group counts as a typo of a repo group when it ends in .openstack.c5c3.io
# or when its first label is the one of a repo group.
@test "X1 fails on an undeclared group that reads like a group of the repo" {
  {
    write_cr keystoen.openstack.c5c3.io/v1alpha1 Keystone
    write_cr keystone.opnestack.c5c3.io/v1alpha1 Keystone
  } >"$TREE/$SUITE/00-keystone.yaml"
  run_audit
  assert_findings \
    "$SUITE/00-keystone.yaml: API group 'keystoen.openstack.c5c3.io' is declared by no CRD under operators/*/config/crd/bases/ — a typo of a repo group, or a CRD make manifests has not generated" \
    "$SUITE/00-keystone.yaml (document 2): API group 'keystone.opnestack.c5c3.io' is declared by no CRD under operators/*/config/crd/bases/ — a typo of a repo group, or a CRD make manifests has not generated"
}

@test "X1 reports the group of an external operator and exits 0" {
  write_cr memcached.c5c3.io/v1beta1 Memcached >"$TREE/$SUITE/00-keystone.yaml"
  run_audit
  assert_clean
  assert_line "[INFO] memcached.c5c3.io: 1 document(s) in 1 file(s) (Memcached) — external operator's CRD, not a repo CRD; X1/X2 skip it"
  assert_line "[PASS] all 0 CobaltCore OpenStack CR document(s) use a known kind on a served apiVersion"
}

@test "X2 names the file and each spec field that the CRD lacks, also in an object and a list" {
  printf '%s\n' "apiVersion: $V1ALPHA1" 'kind: Keystone' \
    'spec: {image: {tga: 29.0.0}, routes: [{host: a}, {hots: b}]}' >"$TREE/$SUITE/00-keystone.yaml"
  run_audit
  assert_findings "$SUITE/00-keystone.yaml: Keystone field 'spec.image.tga' is not in $CRD" \
    "$SUITE/00-keystone.yaml: Keystone field 'spec.routes[1].hots' is not in $CRD"
}

@test "X2 names the second document of a file as (document 2)" {
  {
    write_cr "$V1ALPHA1" Keystone
    printf '  replcias: 3\n'
  } >>"$TREE/$SUITE/00-keystone.yaml"
  run_audit
  assert_findings "$SUITE/00-keystone.yaml (document 2): Keystone field 'spec.replcias' is not in $CRD"
}

@test "X3 fails on a fixture that chainsaw-test.yaml names in a comment only or not at all" {
  : >"$TREE/$SUITE/01-comment.yaml"
  : >"$TREE/$SUITE/100-unnamed.yaml"
  run_audit
  assert_findings \
    "$SUITE/01-comment.yaml: orphan — not referenced from chainsaw-test.yaml" \
    "$SUITE/100-unnamed.yaml: orphan — not referenced from chainsaw-test.yaml"
  assert_line "[PASS] $SUITE/00-keystone.yaml: referenced from chainsaw-test.yaml"
}

@test "X4 fails on a step whose file is missing and passes the one that exists" {
  printf '    - apply: {file: 100-missing.yaml}\n' >>"$TREE/$SUITE/chainsaw-test.yaml"
  run_audit
  assert_findings "$SUITE: chainsaw step 100-missing.yaml referenced but missing on disk"
  assert_line "[PASS] $SUITE: chainsaw step 00-keystone.yaml exists"
}

@test "X5 runs make verify-invalid-cr-fixtures with --full" {
  run_audit --full
  assert_clean
  assert_line "[PASS] make verify-invalid-cr-fixtures: clean"
  assert_eq "make runs the target once" "verify-invalid-cr-fixtures" "$(stub_calls make)"
}

@test "X5 fails with --full when make does" {
  stub_on make 'verify-invalid-cr-fixtures' --rc 2
  run_audit --full
  assert_findings "make verify-invalid-cr-fixtures: drift detected"
}

# The make target runs the generator of tests/e2e/unwired without --check, and
# only another target runs it with --check, so nothing checks that corpus.
@test "X6 fails on a generator without a --check call or a test, and on a missing path in the make target" {
  mkdir "$TREE/tests/e2e/unwired"
  : >"$TREE/tests/e2e/unwired/_generate.py"
  {
    printf 'verify-invalid-cr-fixtures:\n'
    printf '\t@python3 %s\n' "$CORPUS/_generate.py --check" "$CORPUS/test_generate.py" \
      tests/e2e/unwired/_generate.py tests/e2e/gone/_generate.py
    printf '\nother:\n\t@python3 tests/e2e/unwired/_generate.py --check\n'
  } >"$TREE/Makefile"
  run_audit
  assert_findings \
    "tests/e2e/unwired/_generate.py: exists but the make target never runs it — the corpus has no drift gate" \
    "tests/e2e/unwired: has _generate.py but no test_generate.py" \
    "make target runs tests/e2e/gone/_generate.py, which does not exist on disk"
}

@test "X6 fails on a Makefile without the recipe" {
  printf 'help:\n\t@echo help\n' >"$TREE/Makefile"
  run_audit
  assert_findings "no verify-invalid-cr-fixtures recipe found in Makefile"
}

@test "without PyYAML X1 and X2 are skipped with an [INFO]" {
  stub_on python3 '-c import yaml' --rc 1
  run_audit
  assert_clean
  assert_line "[INFO] PyYAML not importable — X1/X2 skipped (pip install pyyaml)"
  assert_line "[PASS] $SUITE/00-keystone.yaml: referenced from chainsaw-test.yaml"
  assert_eq "the helper does not run" "-c import yaml" "$(stub_calls python3)"
}

@test "the [FAIL] lines of the helper are printed and counted" {
  stub_on python3 '-c import yaml'
  stub_on python3 "*/$SKILL_DIR/check_fixture_schema.py" \
    --out $'[FAIL] first canned finding\n[INFO] a note that names [FAIL]\n[FAIL] second canned finding' --rc 1
  run_audit
  assert_findings "first canned finding" "second canned finding"
  assert_line "[INFO] a note that names [FAIL]"
}

@test "without python3 X1 and X2 are skipped, and so is X5 with --full" {
  local tool
  # Every tool the audit runs but python3. make is the fake.
  mkdir "$BATS_TEST_TMPDIR/bin"
  for tool in awk basename bash dirname find grep sed sort tr wc; do
    ln -s "$(command -v "$tool")" "$BATS_TEST_TMPDIR/bin/$tool"
  done
  run env LC_ALL=C PATH="$STUB_DIR/bin:$BATS_TEST_TMPDIR/bin" bash "$TREE/$AUDIT" --full
  assert_clean
  assert_line "[INFO] python3 not on PATH — X1/X2 skipped"
  assert_line "[INFO] python3 not on PATH — skipping X5"
  assert_line "[PASS] $SUITE/00-keystone.yaml: referenced from chainsaw-test.yaml"
  assert_eq "make is not called" "" "$(stub_calls make)"
}
