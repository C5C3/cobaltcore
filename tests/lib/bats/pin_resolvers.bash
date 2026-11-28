# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The helpers of the native bats files that test the scripts which resolve a
# pin, loaded after common.bash:
#
#   load '../../lib/bats/pin_resolvers'
#
# Loaded by ci_resolve_hvo_commit, ci_resolve_kna_commit and
# ci_resolve_ovn_version under tests/unit/hack/. assert_fails reads RC,
# STDERR and STDOUT, the result of the last run of the resolver.
#
# Runs under Bash 3.2, like every native test file.

# fixture <name> <content>
# Writes the content and a newline to a file under the directory of the test
# and prints its path.
fixture() {
  printf '%s\n' "$2" >"$BATS_TEST_TMPDIR/$1"
  echo "$BATS_TEST_TMPDIR/$1"
}

# assert_fails <description> <expected ::error:: line>
# Checks that the last run exited 1, printed <expected> on stderr and nothing
# on stdout. A failed check returns at once, because errexit, which would end
# the function there, is off under run.
assert_fails() {
  assert_eq "$1 exits 1" "1" "$RC" || return 1
  assert_eq "$1 prints the annotation" "$2" "$STDERR" || return 1
  assert_eq "$1 prints nothing on stdout" "" "$STDOUT"
}
