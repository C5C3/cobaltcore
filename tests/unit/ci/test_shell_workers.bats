#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify how hack/test-shell.sh spreads the suite over its workers: with more
# than one, bats runs whole files side by side and the tests of one file one
# after the other, and with one it gets neither flag. While all workers are
# busy, bats waits a full second before it looks for a free one, and most
# tests take a fraction of that. Run side by side, the tests of each file
# made the suite take about two minutes longer with four workers, close to
# the 10 minutes of the test-shell job.
#
# The runner calls a bats that only prints its arguments.
#
# Usage: bin/bats tests/unit/ci/test_shell_workers.bats

load '../../lib/bats/common'

setup() {
  FAKE_BATS="$BATS_TEST_TMPDIR/bats"
  # shellcheck disable=SC2016 # expands when the fake runs
  printf '%s\n' '#!/bin/bash' 'echo "args: $*"' >"$FAKE_BATS"
  chmod +x "$FAKE_BATS"
}

# runner_args <jobs>
# Prints the arguments that hack/test-shell.sh gives bats for <jobs> workers.
runner_args() {
  env -u TEST_SHELL_NAME BATS="$FAKE_BATS" TEST_SHELL_JOBS="$1" TEST_SHELL_FILTER='unit/ci/test_shell_workers' \
    TEST_SHELL_REPORT_DIR="$BATS_TEST_TMPDIR/report" "$PROJECT_ROOT/hack/test-shell.sh"
}

@test "with several workers, bats runs whole files side by side" {
  require_tool parallel flock
  run runner_args 2
  assert_eq "the runner exits 0" 0 "$status"
  assert_contains "it passes the number of workers" "$output" "--jobs 2 "
  assert_contains "it runs the tests of one file one after the other" "$output" "--no-parallelize-within-files "
}

@test "with one worker, bats gets no flag of a parallel run" {
  run runner_args 1
  assert_eq "the runner exits 0" 0 "$status"
  assert_contains "it runs the selected file" "$output" "tests/unit/ci/test_shell_workers.bats"
  assert_not_contains "it passes no number of workers" "$output" "--jobs"
  # bats stops with an error when it gets this flag for one worker.
  assert_not_contains "and no flag that needs several" "$output" "--no-parallelize"
}
