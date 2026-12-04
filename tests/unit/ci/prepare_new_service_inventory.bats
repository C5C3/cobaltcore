#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify inventory-touchpoints.sh of the prepare-new-service skill: its
# argument check, a failed search for the repository, the counts of its
# summary, the checks that match a name (the release keys, the word-bounded
# OPERATORS list, the filters of ci-filters.yaml and the Go builder), and its
# warnings.
#
# The script cds to the directory that git rev-parse --show-toplevel prints,
# so it runs where it lies, and a git fake prints a tree under
# $BATS_TEST_TMPDIR. The tree starts empty, and a test adds the files of its
# case for the service nova. The script is an inventory, so it exits 0 for an
# open touch point too. Where it reads a file that the tree does not hold, its
# grep says so on stderr, which the tests keep apart.
#
# Of the touch points that only look for a file, the tests stage one, which
# proves the count. Needs no tool beyond the ones every test uses.
#
# Usage: bin/bats tests/unit/ci/prepare_new_service_inventory.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/.claude/skills/prepare-new-service/scripts/inventory-touchpoints.sh"
CI_YAML=".github/workflows/ci.yaml"
CI_FILTERS=".github/ci-filters.yaml"
REGISTRATIONS="operators/c5c3/internal/controller/builtin_registrations.go"

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir "$TREE"
  stub_on git 'rev-parse --show-toplevel' --out "$TREE"
}

# inventory [<argument>...]: runs the script with stderr in $stderr.
inventory() {
  run --separate-stderr with_stubs bash "$SCRIPT" "$@"
}

# add_lines <file> <line>...: writes the lines to a file of the tree.
add_lines() {
  local file="$TREE/$1"
  shift
  mkdir -p "$(dirname "$file")"
  printf '%s\n' "$@" >"$file"
}

# lines_with <string>: the lines of the last run that hold the string.
lines_with() {
  grep -F -- "$1" <<<"$output" || true
}

check_usage() {
  inventory "$@"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "stderr holds the usage line" \
    "usage: $SCRIPT <service>   (lowercase, e.g. horizon)" "$stderr"
  assert_eq "nothing is inventoried" "" "$output"
}
bats_test_function --description "no argument exits 2 with the usage line" -- check_usage
bats_test_function --description "two arguments exit 2 with the usage line" -- check_usage nova glance
bats_test_function --description "Nova exits 2 with the usage line" -- check_usage Nova
bats_test_function --description "1x exits 2 with the usage line" -- check_usage 1x

@test "a git that exits 128 ends the script with that status and no inventory" {
  stub_on git '*' --err 'the fake finds no repository' --rc 128
  inventory nova
  assert_eq "the script exits 128" 128 "$status"
  assert_eq "the error of git is the only output" "the fake finds no repository" "$stderr"
  assert_eq "stdout is empty" "" "$output"
  assert_eq "git was asked for the repository" "rev-parse --show-toplevel" "$(stub_calls git)"
}

@test "an empty tree has 63 open touch points and no warning" {
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "the summary follows the header of the warnings" "$output" \
    "== Gotcha warnings ==

Summary: 0 done, 63 todo (inventory only — todo is expected for a fresh service)"
  assert_eq "each open touch point has its line" 63 "$(lines_with '  [TODO] ' | wc -l | tr -d ' ')"
}

@test "one file moves one touch point from open to done" {
  add_lines images/nova/image.nix '{ }'
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the touch point of the file is the one that is done" \
    "  [DONE] images/nova/image.nix (the Nix-built image; nix/lib/service-image.nix)" \
    "$(lines_with '[DONE]')"
  assert_eq "the summary counts it" \
    "Summary: 1 done, 62 todo (inventory only — todo is expected for a fresh service)" \
    "$(lines_with Summary)"
}

@test "the naming test of the service counts under its bats name" {
  local stem=tests/unit/docs/nova_crd_naming_convention
  add_lines "$stem.bats" '#'
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the bats file of the naming test is the touch point that is done" \
    "  [DONE] tests/unit/docs/nova_crd_naming_convention.bats" "$(lines_with '[DONE]')"

  rm "$TREE/$stem.bats"
  add_lines "${stem}_test.sh" '#'
  inventory nova
  assert_eq "the script exits 0 with only the old name" 0 "$status"
  assert_eq "the old name counts for nothing" "" "$(lines_with '[DONE]')"
}

@test "the key in source-refs.yaml is checked for each release" {
  add_lines releases/2026.1/source-refs.yaml 'nova: "33.0.0"'
  add_lines releases/2026.2/source-refs.yaml 'glance: "32.0.0" # nova: follows'
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the release with the key is done, the other one is open" \
    "  [DONE] releases/2026.1/source-refs.yaml: 'nova:' key
  [TODO] releases/2026.2/source-refs.yaml: 'nova:' key" "$(lines_with /source-refs.yaml)"
}

# check_operators <verdict> <operators>: OPERATORS of the Makefile lists the
# operators. Another line always names nova.
check_operators() {
  add_lines Makefile "OPERATORS ?= $2" 'IMAGES ?= nova'
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the touch point of OPERATORS is [$1]" \
    "  [$1] Makefile OPERATORS includes 'nova'" "$(lines_with 'Makefile OPERATORS')"
}
bats_test_function --description "OPERATORS with the word nova is done" -- \
  check_operators DONE 'keystone nova c5c3'
bats_test_function --description "OPERATORS with nova as a part of a word only is open" -- \
  check_operators TODO 'keystone renovate novaclient'

# check_ci_filters <operator verdict> <image and e2e verdict> <filter>...:
# ci-filters.yaml defines the filters. The second touch point needs two.
check_ci_filters() {
  local operator="$1" pair="$2"
  shift 2
  add_lines "$CI_FILTERS" "$@"
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the operator filter is [$operator], the image and e2e filters are [$pair]" \
    "  [$operator] ci-filters.yaml 'nova:' paths filter (the resolver reads it by name)
  [$pair] ci-filters.yaml image_nova / tests_e2e_nova filters" \
    "$(lines_with '] ci-filters.yaml ')"
}
bats_test_function --description "the checks of ci-filters.yaml are done with all three filters" -- \
  check_ci_filters DONE DONE nova: image_nova: tests_e2e_nova:
bats_test_function --description "the image and e2e filters are open without the e2e filter" -- \
  check_ci_filters DONE TODO nova: image_nova:
bats_test_function --description "the image and e2e filters are open without the image filter" -- \
  check_ci_filters DONE TODO nova: tests_e2e_nova:
bats_test_function --description "a filter whose name only ends in nova leaves the operator filter open" -- \
  check_ci_filters TODO DONE image_nova: tests_e2e_nova:

# check_builder <verdict> <function>: the Go file defines the function.
check_builder() {
  add_lines "$REGISTRATIONS" "func $2(cp *c5c3v1alpha1.ControlPlane) registration {"
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the touch point of the builder is [$1]" \
    "  [$1] desiredNovaRegistration builder in builtin_registrations.go (skip if the service has neither a catalog entry nor a service user)" \
    "$(lines_with 'builder in')"
}
bats_test_function --description "the builder named with a capital N is done" -- \
  check_builder DONE desiredNovaRegistration
bats_test_function --description "a builder named with a small n is open" -- \
  check_builder TODO desirednovaRegistration

@test "a pin of the service in the upper constraints prints a warning" {
  add_lines releases/2026.1/upper-constraints.txt 'nova===33.0.0' 'supernova===1.0.0'
  add_lines releases/2026.2/upper-constraints.txt 'supernova===1.0.0'
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the one warning names the file and the pin of nova itself" \
    "  [WARN] releases/2026.1/upper-constraints.txt pins nova===33.0.0 — source install must match the pin or strip it via overrides/<release>/constraints.txt" \
    "$(lines_with '[WARN]')"
}

@test "an operator that ALL_OPERATORS does not name prints a warning" {
  mkdir -p "$TREE/operators/nova"
  add_lines "$CI_YAML" '  ALL_OPERATORS: "keystone renovate"' '  SERVICE_OPERATORS: "nova"'
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the one warning names the operator" \
    "  [WARN] operators/nova exists but ci.yaml ALL_OPERATORS does not name it — its tests and e2e leg never run in CI" \
    "$(lines_with '[WARN]')"
}

@test "an operator that ALL_OPERATORS names prints no warning" {
  mkdir -p "$TREE/operators/nova"
  add_lines "$CI_YAML" '  ALL_OPERATORS: "keystone nova"'
  inventory nova
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the touch point of ALL_OPERATORS is done" \
    "  [DONE] ci.yaml ALL_OPERATORS includes 'nova'" "$(lines_with "ALL_OPERATORS includes")"
  assert_eq "there is no warning" "" "$(lines_with '[WARN]')"
}
