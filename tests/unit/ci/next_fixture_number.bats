#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify .claude/skills/add-validation-rule/scripts/next-fixture-number.sh:
# the next free prefix of an invalid-cr corpus, the checks of its wiring (the
# count pin, the three files beside the fixtures and the make target), and,
# for an operator, the walk over its corpora and the symbols of its API that
# the ControlPlane uses.
#
# The script changes to the directory four levels above itself, so each test
# copies it into a temporary tree with a Makefile, the operator demo and the
# three files of the ControlPlane API that the script reads. add_corpus adds a
# corpus whose wiring is complete, and a test changes what it is about. Most
# tests compare the whole output. Those with a prefix of 98 or more check
# single lines, because the script lists up to 99 unused prefixes there. The
# tests need find. Left out are an absolute corpus path and the operator c5c3,
# whose own API is the ControlPlane.
#
# Usage: bin/bats tests/unit/ci/next_fixture_number.bats

load '../../lib/bats/common'

SCRIPT=".claude/skills/add-validation-rule/scripts/next-fixture-number.sh"
CORPUS="tests/e2e/demo/invalid-cr"
WIRED="[PASS] make verify-invalid-cr-fixtures runs both _generate.py --check and test_generate.py"

# A line of the generator and two of its test that accept two digits only.
NARROW_PATTERN='_FIXTURE_FILENAME_PATTERN = re.compile(r"^[0-9]{2}-.+\.yaml$")'
NARROW_SLICE='prefix = fixture.filename[:2]'
NARROW_STEP='_APPLIED_FILE_PATTERN = re.compile(r"file: ([0-9]{2}-.+\.yaml)")'

setup() {
  require_tool find
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/${SCRIPT%/*}" "$TREE/operators/demo" "$TREE/operators/c5c3/api/v1alpha1"
  cp "$PROJECT_ROOT/$SCRIPT" "$TREE/$SCRIPT"
  echo "verify-invalid-cr-fixtures:" >"$TREE/Makefile"
  add_api_file types '// demov1alpha1.OnlyInAComment is a symbol the file does not use.' \
    'Service demov1alpha1.ServiceSpec' 'Cache demov1alpha1.CacheSpec' 'Other demov1alpha1.ServiceSpec'
  add_api_file webhook 'demov1alpha1.ValidateCache(cache)'
  add_api_file extraconfig 'demov1alpha1.OwnedOptions()'
}

# add_api_file <name> <line>...: controlplane_<name>.go of the ControlPlane
# API, which imports the API of the operator demo and has these lines.
add_api_file() {
  local file="$TREE/operators/c5c3/api/v1alpha1/controlplane_$1.go"
  shift
  printf '\t%s\n' 'demov1alpha1 "github.com/c5c3/cobaltcore/operators/demo/api/v1alpha1"' "$@" >"$file"
}

# add_corpus <directory> <fixture>...: a corpus with these fixtures, whose
# generator, count pin and recipe lines agree. Its commands join the target
# at the end of the Makefile.
add_corpus() {
  local dir="$1" name
  shift
  mkdir -p "$TREE/$dir"
  for name in "$@"; do
    : >"$TREE/$dir/$name"
    echo "Fixture(filename=\"$name\")" >>"$TREE/$dir/_generate.py"
  done
  echo "_EXPECTED_FIXTURE_COUNT = $#" >"$TREE/$dir/test_generate.py"
  : >"$TREE/$dir/chainsaw-test.yaml"
  printf '\t@python3 %s/_generate.py --check\n\t@python3 %s/test_generate.py\n' "$dir" "$dir" \
    >>"$TREE/Makefile"
}

# run_script [<argument>...]: runs the staged script through run, with a
# fixed sort order.
run_script() {
  run env LC_ALL=C bash "$TREE/$SCRIPT" "$@"
}

# assert_report <status> <report>: compares the status and the whole output
# of the last run over the corpus. <report> starts after the header line. A
# line that ends with a list ends with a space, which is removed before the
# comparison.
assert_report() {
  assert_eq "the script exits $1" "$1" "$status"
  assert_eq "the script reports on the corpus" "
=== $CORPUS ===
$2" "$(sed 's/ $//' <<<"$output")"
}

# pin_line <count>: the line about a count pin that agrees with the generator.
pin_line() {
  echo "[PASS] _EXPECTED_FIXTURE_COUNT = $1 matches the $1 FIXTURES entries; a new fixture bumps it to $(($1 + 1))"
}

# prefix_line <fixtures> <prefix>: the line about the next free prefix.
prefix_line() {
  echo "[INFO] $1 fixture(s) on disk; next free prefix: $2 -> $CORPUS/$2-<rule>.yaml"
}

@test "a wired corpus passes every check and gets the next prefix" {
  add_corpus "$CORPUS" 00-image.yaml 01-replicas.yaml
  run_script "$CORPUS"
  assert_report 0 "[INFO] 2 fixture(s) on disk; next free prefix: 02 -> $CORPUS/02-<rule>.yaml
[PASS] _EXPECTED_FIXTURE_COUNT = 2 matches the 2 FIXTURES entries; a new fixture bumps it to 3
[PASS] make verify-invalid-cr-fixtures runs both _generate.py --check and test_generate.py

no failures"
}

@test "a count pin that disagrees with the generator fails" {
  add_corpus "$CORPUS" 00-image.yaml 01-replicas.yaml
  echo "_EXPECTED_FIXTURE_COUNT = 3" >"$TREE/$CORPUS/test_generate.py"
  run_script "$CORPUS"
  assert_report 1 "$(prefix_line 2 02)
[FAIL] _EXPECTED_FIXTURE_COUNT = 3 in $CORPUS/test_generate.py, but $CORPUS/_generate.py declares 2 fixture(s)
$WIRED

1 failure(s)"
}

@test "a corpus without _generate.py fails, and the other checks are left out" {
  add_corpus "$CORPUS" 00-image.yaml 01-replicas.yaml
  rm "$TREE/$CORPUS/_generate.py"
  run_script "$CORPUS"
  assert_report 1 "$(prefix_line 2 02)
[FAIL] $CORPUS/_generate.py missing: the corpus has no generator

1 failure(s)"
}

@test "a corpus without test_generate.py fails" {
  add_corpus "$CORPUS" 00-image.yaml 01-replicas.yaml
  rm "$TREE/$CORPUS/test_generate.py"
  run_script "$CORPUS"
  assert_report 1 "$(prefix_line 2 02)
[FAIL] $CORPUS/test_generate.py missing: nothing pins the fixture count or the chainsaw cross-reference
$WIRED

1 failure(s)"
}

@test "a corpus without chainsaw-test.yaml fails" {
  add_corpus "$CORPUS" 00-image.yaml 01-replicas.yaml
  rm "$TREE/$CORPUS/chainsaw-test.yaml"
  run_script "$CORPUS"
  assert_report 1 "$(prefix_line 2 02)
$(pin_line 2)
[FAIL] $CORPUS/chainsaw-test.yaml missing: no step applies the fixtures
$WIRED

1 failure(s)"
}

@test "a test_generate.py without a count pin is reported and does not fail" {
  add_corpus "$CORPUS" 00-image.yaml 01-replicas.yaml
  echo "# _EXPECTED_FIXTURE_COUNT = 2 in a comment is no pin." >"$TREE/$CORPUS/test_generate.py"
  run_script "$CORPUS"
  assert_report 0 "$(prefix_line 2 02)
[INFO] $CORPUS/test_generate.py carries no _EXPECTED_FIXTURE_COUNT pin
$WIRED

no failures"
}

# check_unwired <command>...: the make target runs these commands, and the
# next target runs the two that the script looks for.
check_unwired() {
  add_corpus "$CORPUS" 00-image.yaml 01-replicas.yaml
  {
    echo "verify-invalid-cr-fixtures:"
    printf '\t@python3 %s\n' "$@"
    echo "other:"
    printf '\t@python3 %s\n' "$CORPUS/_generate.py --check" "$CORPUS/test_generate.py"
  } >"$TREE/Makefile"
  run_script "$CORPUS"
  assert_report 1 "$(prefix_line 2 02)
$(pin_line 2)
[FAIL] make verify-invalid-cr-fixtures does not run both 'python3 $CORPUS/_generate.py --check' and 'python3 $CORPUS/test_generate.py'

1 failure(s)"
}
bats_test_function --description "a make target that runs _generate.py without --check fails" -- \
  check_unwired "$CORPUS/_generate.py" "$CORPUS/test_generate.py"
bats_test_function --description "a make target that does not run test_generate.py fails" -- \
  check_unwired "$CORPUS/_generate.py --check"

@test "shared and unused prefixes are listed and do not fail" {
  add_corpus "$CORPUS" 01-image.yaml 01-replicas.yaml 03-cache.yaml
  run_script "$CORPUS"
  assert_report 0 "$(prefix_line 3 04)
[INFO] shared prefixes (hand-numbered history; give the new fixture a unique one): 01
[INFO] unused prefixes below the highest (reuse one only to keep a rule family together): 00 02
$(pin_line 3)
$WIRED

no failures"
}

@test "a three-digit fixture fails on each two-digit pattern and slice" {
  add_corpus "$CORPUS" 00-image.yaml 100-cache.yaml
  echo "$NARROW_PATTERN" >>"$TREE/$CORPUS/_generate.py"
  printf '%s\n' "$NARROW_SLICE" "$NARROW_STEP" >>"$TREE/$CORPUS/test_generate.py"
  run_script "$CORPUS"
  assert_eq "the script exits 1" 1 "$status"
  assert_line "$(prefix_line 2 101)"
  assert_eq "the two patterns and the slice are the only failures" \
    "[FAIL] two-digit prefix assumption with NNN- fixtures on disk: $CORPUS/_generate.py:3:$NARROW_PATTERN
[FAIL] two-digit prefix assumption with NNN- fixtures on disk: $CORPUS/test_generate.py:2:$NARROW_SLICE
[FAIL] two-digit prefix assumption with NNN- fixtures on disk: $CORPUS/test_generate.py:3:$NARROW_STEP" \
    "$(grep '^\[FAIL\]' <<<"$output")"
  assert_line "3 failure(s)"
}

@test "a corpus at prefix 99 is told to widen the two-digit pattern and does not fail" {
  add_corpus "$CORPUS" 98-cache.yaml
  echo "$NARROW_PATTERN" >>"$TREE/$CORPUS/_generate.py"
  run_script "$CORPUS"
  assert_eq "the script exits 0 at prefix 98" 0 "$status"
  assert_line "$(prefix_line 1 99)"
  assert_not_contains "prefix 98 needs no wider pattern" "$output" "widen"

  mv "$TREE/$CORPUS/98-cache.yaml" "$TREE/$CORPUS/99-cache.yaml"
  run_script "$CORPUS"
  assert_eq "the script exits 0 at prefix 99" 0 "$status"
  assert_line "$(prefix_line 1 100)"
  assert_line "[INFO] widen to [0-9]{2,3} before adding prefix 100: $CORPUS/_generate.py:2:$NARROW_PATTERN"
  assert_line "no failures"
}

@test "a generator and a test that accept three digits pass" {
  add_corpus "$CORPUS" 00-image.yaml 100-cache.yaml
  echo '_FIXTURE_FILENAME_PATTERN = re.compile(r"^[0-9]{2,3}-.+\.yaml$")' >>"$TREE/$CORPUS/_generate.py"
  run_script "$CORPUS"
  assert_eq "the script exits 0" 0 "$status"
  assert_line "$(prefix_line 2 101)"
  assert_line "[PASS] generator and unit test accept three-digit prefixes"
  assert_line "no failures"
}

@test "an operator without a corpus is told how to start one" {
  mkdir "$TREE/operators/fresh"
  run_script fresh
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the script names the files to copy and finds no use by the ControlPlane" "
=== tests/e2e/fresh/invalid-cr ===
[INFO] no corpus yet: copy _generate.py, test_generate.py and chainsaw-test.yaml from a sibling corpus
[INFO] (tests/e2e/nova/invalid-cr is the newest single-kind one), start at prefix 00, and add
[INFO] 'python3 tests/e2e/fresh/invalid-cr/_generate.py --check' and 'python3 tests/e2e/fresh/invalid-cr/test_generate.py' to make verify-invalid-cr-fixtures

=== ControlPlane reach of operators/fresh/api/v1alpha1 ===
[INFO] the ControlPlane API does not reference fresh's API package

no failures" "$output"
}

@test "an operator name walks every corpus and lists the symbols the ControlPlane uses" {
  add_corpus "$CORPUS" 00-image.yaml 01-replicas.yaml
  add_corpus tests/e2e/demo/invalid-backend-cr 00-pool.yaml
  run_script demo
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the script reports on both corpora, then on the symbols of each file" "
=== tests/e2e/demo/invalid-backend-cr ===
[INFO] 1 fixture(s) on disk; next free prefix: 01 -> tests/e2e/demo/invalid-backend-cr/01-<rule>.yaml
$(pin_line 1)
$WIRED

=== tests/e2e/demo/invalid-cr ===
$(prefix_line 2 02)
$(pin_line 2)
$WIRED

=== ControlPlane reach of operators/demo/api/v1alpha1 ===
[INFO] controlplane_types.go uses: CacheSpec ServiceSpec
[INFO] controlplane_webhook.go uses: ValidateCache
[INFO] controlplane_extraconfig.go uses: OwnedOptions
[INFO] a rule on an embedded type regenerates into c5c3.io_controlplanes.yaml; a rule on a
[INFO] projected field needs a c5c3 webhook twin and a tests/e2e/c5c3/invalid-cr fixture

no failures" "$(sed 's/ $//' <<<"$output")"
}

check_usage() {
  run --separate-stderr bash "$TREE/$SCRIPT" "$@"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "stderr holds the usage line alone" \
    "usage: $TREE/$SCRIPT <operator>|<corpus-dir> [...]" "$stderr"
  assert_eq "stdout is empty" "" "$output"
}
bats_test_function --description "no argument prints the usage line and exits 2" -- check_usage
bats_test_function --description "--help prints the usage line and exits 2" -- check_usage --help
