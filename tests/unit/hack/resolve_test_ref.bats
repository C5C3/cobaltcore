#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/resolve-test-ref.sh, which prints the version a test-refs.yaml
# pins for a key:
#   - it prints the value alone, also for a key with dashes
#   - an absent key, a null and an empty value exit 1 with the key and the
#     file on stderr and nothing on stdout
#   - a missing argument prints the usage line, and a file that does not
#     exist fails with nothing on stdout
#   - the test-refs.yaml of every release resolves tempest
#
# All but the last test read a small fixture file. The tests need the
# mikefarah yq.
#
# Usage: bin/bats tests/unit/hack/resolve_test_ref.bats

load '../../lib/bats/common'

SCRIPT="$PROJECT_ROOT/hack/resolve-test-ref.sh"
USAGE="Usage: hack/resolve-test-ref.sh <test-refs.yaml> <key>"

setup() {
  require_mikefarah_yq
  REFS="$BATS_TEST_TMPDIR/test-refs.yaml"
  cat >"$REFS" <<'YAML'
# Version pins.
tempest: "46.3.0"
keystone-tempest-plugin: "0.22.0"
no-value: null
empty-value: ""
YAML
}

@test "it prints the pinned value alone" {
  run --separate-stderr bash "$SCRIPT" "$REFS" tempest
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it prints the value" "46.3.0" "$output"
  assert_eq "it prints nothing on stderr" "" "$stderr"
}

@test "a key with dashes resolves" {
  run --separate-stderr bash "$SCRIPT" "$REFS" keystone-tempest-plugin
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it prints the value" "0.22.0" "$output"
}

# assert_unresolved <key>
# The script exits 1 for the key, names it on stderr and prints nothing.
assert_unresolved() {
  run --separate-stderr bash "$SCRIPT" "$REFS" "$1"
  assert_eq "the script exits 1 for $1" 1 "$status"
  assert_eq "it names $1 and the file on stderr" "ERROR: No '$1' found in $REFS" "$stderr"
  assert_eq "it prints nothing on stdout for $1" "" "$output"
}

@test "an absent key exits 1" {
  assert_unresolved nova-tempest-plugin
}

@test "a null value exits 1" {
  assert_unresolved no-value
}

@test "an empty value exits 1" {
  assert_unresolved empty-value
}

# Bash starts its own message with the number of the missing argument.
@test "a run without arguments prints the usage line" {
  run --separate-stderr bash "$SCRIPT"
  assert_nonzero_exit "the script fails" "$status"
  assert_contains "it prints the usage line for the first argument" "$stderr" "1: $USAGE"
  assert_eq "it prints nothing on stdout" "" "$output"
}

@test "a run without a key prints the usage line" {
  run --separate-stderr bash "$SCRIPT" "$REFS"
  assert_nonzero_exit "the script fails" "$status"
  assert_contains "it prints the usage line for the second argument" "$stderr" "2: $USAGE"
  assert_eq "it prints nothing on stdout" "" "$output"
}

@test "a file that does not exist fails with nothing on stdout" {
  run --separate-stderr bash "$SCRIPT" "$BATS_TEST_TMPDIR/absent.yaml" tempest
  assert_nonzero_exit "the script fails" "$status"
  assert_not_empty "yq says why on stderr" "$stderr"
  assert_eq "it prints nothing on stdout" "" "$output"
}

# check_tempest_pin <file>
# The script prints the version that the tempest line of the file pins.
check_tempest_pin() {
  run --separate-stderr bash "$SCRIPT" "$1" tempest
  assert_eq "$1 resolves tempest" 0 "$status"
  assert_contains "the script prints the pin of $1" "$(grep '^tempest:' "$1")" "\"$output\""
}

@test "the test-refs.yaml of every release resolves tempest" {
  local file
  # Without a release the pattern itself is the one file, which fails.
  for file in "$PROJECT_ROOT"/releases/*/test-refs.yaml; do
    soft check_tempest_pin "$file"
  done
}
