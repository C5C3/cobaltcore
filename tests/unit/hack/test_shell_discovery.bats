#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the `make test-shell` recipe and hack/test-shell.sh behind it: it
# finds every *.bats file under tests/unit/ by discovery, symlinks included,
# and runs the files in LC_ALL=C sort order of their paths, a failing test
# does not stop the run, a .sh file under tests/unit/ fails the target before
# any test runs, a *_test.sh script of the old form with a message that names
# the .bats file it becomes, and an empty tree, a symlink whose target is
# missing, or a directory find cannot read fails the target instead of
# passing with tests unrun. The chaos preflight test went unrun in CI for
# both reasons at once: it sat in a directory the old fixed list of globs did
# not name, and its test_*.sh name matched no *_test.sh glob.
#
# It also verifies what the bats runner adds: the output of a red test and
# not of a green one, the list of failed tests at the end of a red run, the
# JUnit report and the directory it lands in, the same with parallel workers,
# the checks of TEST_SHELL_JOBS and of the tools parallel workers need, and
# the messages for a missing bats and for a bats that fails without a failed
# test. Each test of a file has its own TAP line, TEST_SHELL_FILTER selects
# files by their path, TEST_SHELL_NAME runs the tests of that name in the
# files selected, and a name filter that matches nothing, an invalid
# TEST_SHELL_FILTER and a missing helper library fail with their messages. A
# file that fails before its tests run is listed among the failed tests.
#
# The Makefile and hack/test-shell.sh are copied into a scratch tree beside
# stub test files, so no repository test runs. A stub has one test that
# appends the tests/unit/ path it was found under to $RUN_LOG; a file of
# add_native has a test per name, each of which appends its path and test
# name. Neither loads a helper. The scratch tree runs the bats the outer run
# exported as BATS, or bin/bats, through a bin/ of its own whose stamps match
# the BATS_COMMIT and the library *_COMMIT values the command line passes, so
# its install-bats never fetches and never touches the repository's bin/.
#
# Usage: bin/bats tests/unit/hack/test_shell_discovery.bats

load '../../lib/bats/common'

MAKEFILE="$PROJECT_ROOT/Makefile"

# The bats of the outer run: make test-shell exports BATS, and a direct run
# takes the one make install-bats links.
BATS_BIN="${BATS:-$PROJECT_ROOT/bin/bats}"
# Any 40-character ID does: the scratch install-bats compares it with the
# stamp make_tree writes.
SCRATCH_COMMIT=0000000000000000000000000000000000000000

setup() {
  TREE=''
  if [ ! -f "$BATS_BIN" ] || [ ! -x "$BATS_BIN" ]; then
    skip "$BATS_BIN is not an executable bats; run make install-bats"
  fi
}

# One test sets the mode of a directory to 000. bats could not remove it if
# the test ended before it set the mode back.
teardown() {
  if [ -n "$TREE" ] && [ -d "$TREE/tests/unit/locked" ]; then
    chmod 755 "$TREE/tests/unit/locked"
  fi
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_tree
# Creates a scratch tree in $TREE holding the real Makefile, hack/test-shell.sh
# and an empty tests/unit/newdir/, a directory name no glob of the old fixed
# list named, so a test found there proves discovery rather than the list.
# Its bin/ links bats to $BATS_BIN beside the stamp of $SCRATCH_COMMIT, and
# holds a load.bash and the same stamp for each helper library.
make_tree() {
  TREE="$(mktemp -d "$BATS_TEST_TMPDIR/tree.XXXXXX")"
  mkdir -p "$TREE/tests/unit/newdir" "$TREE/hack" "$TREE/bin/bats-core"
  cp "$MAKEFILE" "$TREE/Makefile"
  cp -p "$PROJECT_ROOT/hack/test-shell.sh" "$TREE/hack/test-shell.sh"
  ln -s "$BATS_BIN" "$TREE/bin/bats"
  echo "$SCRATCH_COMMIT" > "$TREE/bin/bats-core/.bats-commit"
  local lib
  for lib in bats-support bats-assert bats-file; do
    mkdir -p "$TREE/bin/$lib"
    : > "$TREE/bin/$lib/load.bash"
    echo "$SCRATCH_COMMIT" > "$TREE/bin/$lib/.bats-commit"
  done
}

# add_stub <path under the tree> <exit-code> [<line>]
# Writes a bats file with one test named <path>, which appends the
# tests/unit/ path the file was found under to $RUN_LOG, prints <line> when
# given, and returns <exit-code>. bats keeps the tests/unit/ path of a
# symlinked file in BATS_TEST_FILENAME.
add_stub() {
  local path="$1" code="$2" line="${3:-}"
  mkdir -p "$TREE/$(dirname "$path")"
  {
    echo '#!/usr/bin/env bats'
    echo "@test \"$path\" {"
    cat <<'STUB'
  echo "tests/unit/${BATS_TEST_FILENAME#*/tests/unit/}" >> "$RUN_LOG"
STUB
    [ -z "$line" ] || echo "  echo '$line'"
    echo "  return $code"
    echo '}'
  } > "$TREE/$path"
}

# add_native <path under the tree> <test name>...
# Writes a native bats file with one test per name. Each test appends
# "<path>: <name>" to $RUN_LOG and passes.
add_native() {
  local path="$1" name
  shift
  mkdir -p "$TREE/$(dirname "$path")"
  {
    echo '#!/usr/bin/env bats'
    for name in "$@"; do
      printf '@test "%s" {\n  echo "%s: %s" >> "$RUN_LOG"\n}\n' "$name" "$path" "$name"
    done
  } > "$TREE/$path"
}

# run_target [VAR=value ...]
# Runs `make test-shell` in the scratch tree, writes its stdout and stderr to
# $TREE/stdout and $TREE/stderr, and echoes make's exit code. The variables
# go on the command line, where they win over the environment and over the
# MAKEFLAGS of the outer run, so a value set for that run does not reach
# this one; a later VAR=value argument overrides an earlier one.
run_target() {
  local exit_code=0
  : > "$TREE/run.log"
  RUN_LOG="$TREE/run.log" make -C "$TREE" test-shell \
    LOCALBIN="$TREE/bin" BATS="$TREE/bin/bats" BATS_COMMIT="$SCRATCH_COMMIT" \
    BATS_SUPPORT_COMMIT="$SCRATCH_COMMIT" BATS_ASSERT_COMMIT="$SCRATCH_COMMIT" \
    BATS_FILE_COMMIT="$SCRATCH_COMMIT" \
    TEST_SHELL_JOBS=1 TEST_SHELL_FILTER= TEST_SHELL_NAME= \
    TEST_SHELL_EXECUTED=off TEST_SHELL_REPORT_DIR="$TREE/report" \
    "$@" >"$TREE/stdout" 2>"$TREE/stderr" || exit_code=$?
  echo "$exit_code"
}

# run_script <bats> [<library directory>]
# Runs hack/test-shell.sh of the scratch tree directly with BATS=<bats> and
# TEST_SHELL_BATS_LIBS=<library directory> (default: the tree's bin/),
# without make, whose install-bats would install a bats in place of a bogus
# one and a library in place of a missing one. Writes stdout and stderr like
# run_target and echoes the exit code.
run_script() {
  local exit_code=0
  : > "$TREE/run.log"
  RUN_LOG="$TREE/run.log" BATS="$1" TEST_SHELL_BATS_LIBS="${2:-$TREE/bin}" \
    TEST_SHELL_JOBS=1 TEST_SHELL_FILTER='' TEST_SHELL_NAME='' \
    TEST_SHELL_EXECUTED=off TEST_SHELL_REPORT_DIR="$TREE/report" "$TREE/hack/test-shell.sh" \
    >"$TREE/stdout" 2>"$TREE/stderr" || exit_code=$?
  echo "$exit_code"
}

# path_without <tool>
# Echoes $PATH with every directory that holds <tool> replaced by
# $TREE/path, which links every other entry of those directories, so <tool>
# is not found and every other command still is.
path_without() {
  local tool="$1" dir="$TREE/path" d path=""
  local IFS=:
  mkdir -p "$dir"
  for d in $PATH; do
    if [ -n "$d" ] && [ -e "$d/$tool" ]; then
      # A name in two such directories keeps the link of the first.
      ln -s "$d"/* "$dir"/ 2>/dev/null
      d="$dir"
    fi
    path="${path:+$path:}$d"
  done
  rm -f "$dir/$tool"
  echo "$path"
}

# assert_tap_line <description> <file> <line>
# Passes when <file> holds the TAP line <line>, alone or followed by the
# " # in <n> ms" bats appends. A substring match would take "not ok 1 x"
# for "ok 1 x".
assert_tap_line() {
  local description="$1" file="$2" line="$3"
  if ! awk -v l="$line" '$0 == l || index($0, l " # ") == 1 { found = 1 } END { exit !found }' "$file"; then
    echo "    expected the line: $line"
    sed 's/^/    /' "$file"
    fail "$description"
  fi
}

# assert_no_plan_line <description> <file>
# Passes when <file> holds no TAP plan line, so bats never started counting.
assert_no_plan_line() {
  local description="$1" file="$2"
  if grep -q '^1\.\.' "$file"; then
    sed 's/^/    /' "$file"
    fail "$description"
  fi
}

# run_count
# Echoes how many stub tests ran in the last run_target.
run_count() {
  wc -l < "$TREE/run.log" | tr -d ' '
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "test-shell runs a test in a directory the old list never named" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  code="$(run_target)"

  assert_eq "the target exits 0" "0" "$code"
  assert_tap_line "stdout reports the test as ok" \
    "$TREE/stdout" "ok 1 tests/unit/newdir/alpha.bats"
  assert_eq "the test ran once" "1" "$(run_count)"
}

@test "test-shell runs every test in LC_ALL=C sort order of its path" {
  local code lc_all=C
  make_tree
  # The six newdir/ tests are created neither in sorted order nor in its
  # reverse, so a find listing in creation order or its reverse cannot pass
  # unsorted, and one in directory-hash order (ext4) rarely does.
  # Zeta.bats sorts first only under C collation.
  add_stub tests/unit/newdir/delta.bats 0
  add_stub tests/unit/newdir/Zeta.bats 0
  add_stub tests/unit/newdir/gamma.bats 0
  add_stub tests/unit/newdir/alpha.bats 0
  add_stub tests/unit/newdir/epsilon.bats 0
  add_stub tests/unit/newdir/beta.bats 0
  add_stub tests/unit/another/alpha.bats 0
  # make runs under a locale that sorts Zeta.bats last, so a recipe that
  # sorts without LC_ALL=C fails here.
  if [ "$(printf 'a\nZ\n' | LC_ALL=en_US.UTF-8 sort | head -n 1)" = a ]; then
    lc_all=en_US.UTF-8
  fi
  code="$(LC_ALL="$lc_all" run_target)"

  assert_eq "the target exits 0" "0" "$code"
  assert_eq "the tests ran in LC_ALL=C sorted path order" \
    "$(printf 'tests/unit/%s\n' another/alpha.bats newdir/Zeta.bats \
      newdir/alpha.bats newdir/beta.bats newdir/delta.bats \
      newdir/epsilon.bats newdir/gamma.bats)" \
    "$(cat "$TREE/run.log")"
  if [ "$lc_all" = C ]; then
    skip "no en_US.UTF-8 collation, so the LC_ALL=C pin goes unchecked"
  fi
}

@test "test-shell treats a symlink under tests/unit like the file it points to" {
  local code
  make_tree
  # The targets sit outside tests/unit, so only the symlinks can be found.
  add_stub hack/shared.bats 0
  echo true >"$TREE/hack/helper.sh"
  ln -s ../../../hack/shared.bats "$TREE/tests/unit/newdir/shared.bats"
  code="$(run_target)"

  assert_eq "the target exits 0" "0" "$code"
  assert_eq "the symlinked test ran under its tests/unit path" \
    "tests/unit/newdir/shared.bats" "$(cat "$TREE/run.log")"

  ln -s ../../../hack/helper.sh "$TREE/tests/unit/newdir/helper.sh"
  code="$(run_target)"

  assert_nonzero_exit "a symlinked .sh fails the target" "$code"
  assert_contains "stderr names the symlinked .sh" \
    "$(cat "$TREE/stderr")" \
    "test-shell: tests/unit/newdir/helper.sh is no bats file and would never run; write a test as a .bats file, or move a helper under tests/lib/"
}

@test "test-shell walks a directory symlink under tests/unit like the directory it points to" {
  local code
  make_tree
  # The target directory sits outside tests/unit, so only the walk through
  # the symlink can find its tests. A second test keeps the empty-discovery
  # guard from catching a find that does not follow the link.
  add_stub tests/unit/newdir/alpha.bats 0
  add_stub hack/linked/inner.bats 0
  ln -s ../../hack/linked "$TREE/tests/unit/linked"
  code="$(run_target)"

  assert_eq "the target exits 0" "0" "$code"
  assert_contains "the test behind the directory symlink ran under its tests/unit path" \
    "$(cat "$TREE/run.log")" "tests/unit/linked/inner.bats"

  echo true >"$TREE/hack/linked/helper.sh"
  code="$(run_target)"

  assert_nonzero_exit "a .sh behind the directory symlink fails the target" "$code"
  assert_contains "stderr names the .sh behind the directory symlink" \
    "$(cat "$TREE/stderr")" \
    "test-shell: tests/unit/linked/helper.sh is no bats file and would never run; write a test as a .bats file, or move a helper under tests/lib/"
}

@test "a symlink under tests/unit whose target is missing fails test-shell instead of dropping what it pointed to" {
  local code
  make_tree
  # find -L lists a dangling link as a plain entry and exits 0, and the
  # link's name matches neither *.sh nor *.bats, so only a check for the
  # dangling link itself can catch it.
  add_stub tests/unit/newdir/alpha.bats 0
  ln -s ../../hack/gone "$TREE/tests/unit/gone"
  code="$(run_target)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr names the dangling symlink" \
    "$(cat "$TREE/stderr")" \
    "test-shell: tests/unit/gone is a symlink whose target does not exist"
  assert_eq "no test ran" "0" "$(run_count)"
}

@test "a failing test does not stop test-shell from running the rest" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 1
  add_stub tests/unit/newdir/beta.bats 0
  code="$(run_target)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_eq "both tests ran" "2" "$(run_count)"
  assert_tap_line "stdout reports the failing test as not ok" \
    "$TREE/stdout" "not ok 1 tests/unit/newdir/alpha.bats"
  assert_tap_line "stdout reports the test after it as ok" \
    "$TREE/stdout" "ok 2 tests/unit/newdir/beta.bats"
}

@test "a .sh under tests/unit that is no test fails test-shell before any test runs" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  echo true >"$TREE/tests/unit/newdir/test_stray.sh"
  code="$(run_target)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr names the .sh" \
    "$(cat "$TREE/stderr")" \
    "test-shell: tests/unit/newdir/test_stray.sh is no bats file and would never run; write a test as a .bats file, or move a helper under tests/lib/"
  assert_eq "no test ran" "0" "$(run_count)"
  assert_no_plan_line "stdout names no test" "$TREE/stdout"
}

@test "an empty tests/unit tree fails test-shell instead of passing with nothing run" {
  local code
  make_tree
  code="$(run_target)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr says no test was found" \
    "$(cat "$TREE/stderr")" "test-shell: no *.bats test found under tests/unit"
  assert_no_plan_line "stdout names no test" "$TREE/stdout"
}

@test "a directory under tests/unit that find cannot read fails test-shell instead of skipping its tests" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  add_stub tests/unit/locked/beta.bats 0
  chmod 000 "$TREE/tests/unit/locked"
  if [ -r "$TREE/tests/unit/locked" ]; then
    chmod 755 "$TREE/tests/unit/locked"
    skip "a mode-000 directory stays readable to this user"
  fi
  code="$(run_target)"
  chmod 755 "$TREE/tests/unit/locked"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr says find could not walk the tree" \
    "$(cat "$TREE/stderr")" "test-shell: find could not walk tests/unit"
  assert_eq "no test ran" "0" "$(run_count)"
}

@test "test-shell prints the output of a failing test under its not ok line and hides a passing test's" {
  local code block
  make_tree
  add_stub tests/unit/newdir/alpha.bats 1 "alpha-output"
  add_stub tests/unit/newdir/beta.bats 0 "beta-output"
  code="$(run_target)"
  block="$(sed -n '/^not ok 1 /,/^ok 2 /p' "$TREE/stdout")"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_eq "both tests ran" "2" "$(run_count)"
  assert_contains "the failing test's output follows its not ok line" \
    "$block" "# alpha-output"
  assert_not_contains "stdout holds no output of the passing test" \
    "$(cat "$TREE/stdout")" "beta-output"
}

@test "a red test-shell run ends with the list of failed tests on stderr" {
  local code stderr
  make_tree
  add_stub tests/unit/newdir/alpha.bats 1
  add_stub tests/unit/newdir/beta.bats 0
  code="$(run_target)"
  stderr="$(cat "$TREE/stderr")"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr counts the failed tests" \
    "$stderr" "test-shell: 1 of 2 tests failed:"
  assert_contains "stderr names the failed test without its timing" \
    "$stderr" "test-shell:   tests/unit/newdir/alpha.bats"$'\n'
  assert_not_contains "stderr does not name the passing test" \
    "$stderr" "beta.bats"
}

@test "TEST_SHELL_FILTER runs the tests whose path matches it" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  add_stub tests/unit/newdir/beta.bats 0
  add_stub tests/unit/other/gamma.bats 0
  code="$(run_target TEST_SHELL_FILTER=beta)"

  assert_eq "the target exits 0" "0" "$code"
  assert_eq "only the matching test ran" \
    "tests/unit/newdir/beta.bats" "$(cat "$TREE/run.log")"
  assert_tap_line "stdout plans one test" "$TREE/stdout" "1..1"
  assert_tap_line "stdout reports the matching test as ok" \
    "$TREE/stdout" "ok 1 tests/unit/newdir/beta.bats"

  code="$(run_target TEST_SHELL_FILTER=other/)"

  assert_eq "the target exits 0 with a directory as the filter" "0" "$code"
  assert_eq "only the test under the matching directory ran" \
    "tests/unit/other/gamma.bats" "$(cat "$TREE/run.log")"
  assert_tap_line "stdout plans one test with a directory as the filter" \
    "$TREE/stdout" "1..1"
}

@test "a TEST_SHELL_FILTER that matches no test fails test-shell" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  code="$(run_target TEST_SHELL_FILTER=matches-nothing)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr says the filter matches nothing" \
    "$(cat "$TREE/stderr")" \
    "test-shell: TEST_SHELL_FILTER 'matches-nothing' matches no test file"
  assert_eq "no test ran" "0" "$(run_count)"
  assert_no_plan_line "stdout names no test" "$TREE/stdout"
}

@test "test-shell writes a JUnit report with a testcase per test and a failure per failed one" {
  local code report
  make_tree
  add_stub tests/unit/newdir/alpha.bats 1
  add_stub tests/unit/newdir/beta.bats 0
  code="$(run_target)"
  report="$TREE/report/report.xml"

  assert_nonzero_exit "the target exits non-zero" "$code"
  if [ ! -f "$report" ]; then
    fail "$report was not written"
  fi
  assert_eq "the report holds a testcase per test" \
    "2" "$(grep -c '<testcase' "$report")"
  assert_file_contains_fixed "the failed test's testcase is named by its path" \
    "$report" 'name="tests/unit/newdir/alpha.bats"'
  assert_file_contains_fixed "the passing test's testcase is named by its path" \
    "$report" 'name="tests/unit/newdir/beta.bats"'
  assert_eq "the report holds one failure" \
    "1" "$(grep -c '<failure' "$report")"
}

@test "a TEST_SHELL_JOBS that is not a positive integer fails test-shell before any test runs" {
  local code value
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  for value in abc 0; do
    code="$(run_target TEST_SHELL_JOBS="$value")"
    soft assert_nonzero_exit "TEST_SHELL_JOBS=$value fails the target" "$code"
    soft assert_contains "stderr says TEST_SHELL_JOBS=$value is no positive integer" \
      "$(cat "$TREE/stderr")" \
      "test-shell: TEST_SHELL_JOBS must be a positive integer, got '$value'"
    soft assert_eq "no test ran with TEST_SHELL_JOBS=$value" "0" "$(run_count)"
  done
}

@test "TEST_SHELL_JOBS above 1 without GNU parallel fails test-shell before any test runs" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  code="$(PATH="$(path_without parallel)" run_target TEST_SHELL_JOBS=2)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr names the missing tool" \
    "$(cat "$TREE/stderr")" \
    "test-shell: TEST_SHELL_JOBS=2 needs parallel, which is not installed"
  assert_eq "no test ran" "0" "$(run_count)"
}

@test "an unset TEST_SHELL_JOBS without GNU parallel runs every test serially with a notice" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  add_stub tests/unit/newdir/beta.bats 0
  code="$(PATH="$(path_without parallel)" run_target TEST_SHELL_JOBS=)"

  assert_eq "the target exits 0" "0" "$code"
  assert_eq "every test ran" "2" "$(run_count)"
  assert_contains "stderr says the run is serial and why" \
    "$(cat "$TREE/stderr")" "test-shell: running serially, parallel is not installed"
}

@test "TEST_SHELL_JOBS=2 with GNU parallel runs every test exactly once" {
  local code
  if ! command -v parallel >/dev/null 2>&1 ||
    { ! command -v flock >/dev/null 2>&1 && ! command -v shlock >/dev/null 2>&1; }; then
    skip "GNU parallel or flock/shlock is not installed, so two workers cannot run"
  fi
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  add_stub tests/unit/newdir/beta.bats 0
  add_stub tests/unit/newdir/gamma.bats 0
  add_stub tests/unit/newdir/delta.bats 0
  code="$(run_target TEST_SHELL_JOBS=2)"

  assert_eq "the target exits 0" "0" "$code"
  assert_eq "four tests ran" "4" "$(run_count)"
  assert_eq "no test ran twice" "4" "$(sort -u "$TREE/run.log" | wc -l | tr -d ' ')"
}

@test "TEST_SHELL_JOBS=2 shows a red test's output, lists it at the end and records its failure in the report" {
  local code stdout stderr report block
  if ! command -v parallel >/dev/null 2>&1 ||
    { ! command -v flock >/dev/null 2>&1 && ! command -v shlock >/dev/null 2>&1; }; then
    skip "GNU parallel or flock/shlock is not installed, so two workers cannot run"
  fi
  make_tree
  add_stub tests/unit/newdir/alpha.bats 1 "alpha-output"
  add_stub tests/unit/newdir/beta.bats 0 "beta-output"
  add_stub tests/unit/newdir/gamma.bats 0
  add_stub tests/unit/newdir/delta.bats 0
  code="$(run_target TEST_SHELL_JOBS=2)"
  stdout="$(cat "$TREE/stdout")"
  stderr="$(cat "$TREE/stderr")"
  report="$TREE/report/report.xml"

  # The files run side by side, so the TAP numbers can come in another order.
  block="$(awk '/^not ok [0-9]+ tests\/unit\/newdir\/alpha\.bats( |$)/ { on = 1; next }
    /^(not )?ok / { on = 0 } on' "$TREE/stdout")"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_file_matches "stdout reports the red test as not ok" \
    "$TREE/stdout" '^not ok [0-9][0-9]* tests/unit/newdir/alpha\.bats'
  assert_contains "the red test's output follows its not ok line" \
    "$block" "# alpha-output"
  assert_not_contains "stdout holds no output of a passing test" \
    "$stdout" "beta-output"
  assert_contains "stderr counts the failed tests" \
    "$stderr" "test-shell: 1 of 4 tests failed:"
  assert_contains "stderr names the failed test without its timing" \
    "$stderr" "test-shell:   tests/unit/newdir/alpha.bats"$'\n'
  assert_eq "the report holds a testcase per test" \
    "4" "$(grep -c '<testcase' "$report" 2>/dev/null)"
  assert_eq "the report holds one failure" \
    "1" "$(grep -c '<failure' "$report" 2>/dev/null)"
}

@test "a BATS that names no file fails test-shell with a pointer to make install-bats" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  code="$(run_script "$TREE/nonexistent")"

  assert_eq "the runner exits 1" "1" "$code"
  assert_contains "stderr names the bats and the target that installs it" \
    "$(cat "$TREE/stderr")" \
    "test-shell: $TREE/nonexistent is not an executable bats; run make install-bats"
  assert_eq "no test ran" "0" "$(run_count)"
}

@test "a bats that fails without a failed test ends test-shell with its exit code" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  printf '#!/bin/sh\nexit 3\n' > "$TREE/broken-bats"
  chmod +x "$TREE/broken-bats"
  code="$(run_script "$TREE/broken-bats")"

  assert_eq "the runner exits with the code of bats" "3" "$code"
  assert_contains "stderr says bats failed without a failed test" \
    "$(cat "$TREE/stderr")" "test-shell: bats exited 3 without a failed test"
}

@test "a TEST_SHELL_REPORT_DIR that cannot be created fails test-shell before any test runs" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  # A regular file as parent makes mkdir -p fail for any user, root included.
  : > "$TREE/blocker"
  code="$(run_target TEST_SHELL_REPORT_DIR="$TREE/blocker/report")"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr names the directory" \
    "$(cat "$TREE/stderr")" "test-shell: could not create $TREE/blocker/report"
  assert_eq "no test ran" "0" "$(run_count)"
}

@test "test-shell writes report.xml to _output/test-shell under the root by default and resolves a relative TEST_SHELL_REPORT_DIR against the root" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  code="$(run_target TEST_SHELL_REPORT_DIR=)"

  assert_eq "the target exits 0 without TEST_SHELL_REPORT_DIR" "0" "$code"
  assert_eq "the report lands in _output/test-shell under the root" "yes" \
    "$([ -f "$TREE/_output/test-shell/report.xml" ] && echo yes || echo no)"
  # upload-artifact only warns on a missing file, so a drift between the two
  # paths would leave the job green without its report.
  assert_file_contains_fixed "the test-shell job uploads that path" \
    "$PROJECT_ROOT/.github/workflows/ci.yaml" "path: _output/test-shell/report.xml"

  # make starts the script from the root, so a run from a subdirectory is
  # what shows the relative value is not resolved against the caller's.
  mkdir -p "$TREE/sub"
  code=0
  # A name filter of the run this test is part of must not reach the script.
  unset TEST_SHELL_NAME
  (cd "$TREE/sub" && RUN_LOG="$TREE/run.log" BATS="$TREE/bin/bats" \
    TEST_SHELL_JOBS=1 TEST_SHELL_FILTER='' TEST_SHELL_EXECUTED=off \
    TEST_SHELL_REPORT_DIR=rel/report \
    "$TREE/hack/test-shell.sh") >"$TREE/stdout" 2>"$TREE/stderr" || code=$?

  assert_eq "the runner exits 0 with a relative TEST_SHELL_REPORT_DIR" "0" "$code"
  assert_eq "the relative report dir resolves against the root" "yes" \
    "$([ -f "$TREE/rel/report/report.xml" ] && echo yes || echo no)"
}

@test "test-shell finds a native .bats file and reports each of its tests on its own TAP line" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  add_native tests/unit/newdir/beta.bats "first case" "second case"
  code="$(run_target)"

  assert_eq "the target exits 0" "0" "$code"
  assert_tap_line "stdout plans the test file and both native tests" "$TREE/stdout" "1..3"
  assert_tap_line "stdout reports the test file as ok" \
    "$TREE/stdout" "ok 1 tests/unit/newdir/alpha.bats"
  assert_tap_line "stdout reports the first native test as ok" \
    "$TREE/stdout" "ok 2 first case"
  assert_tap_line "stdout reports the second native test as ok" \
    "$TREE/stdout" "ok 3 second case"
  assert_eq "the test file and both native tests ran" "3" "$(run_count)"
}

@test "a *_test.sh under tests/unit fails test-shell before any test runs with the old-form message" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  echo true >"$TREE/tests/unit/newdir/old_test.sh"
  echo true >"$TREE/tests/unit/newdir/helper.sh"
  code="$(run_target)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr names the .sh, then the old script and the file it becomes, in C order" \
    "$(cat "$TREE/stderr")" \
    "test-shell: tests/unit/newdir/helper.sh is no bats file and would never run; write a test as a .bats file, or move a helper under tests/lib/"$'\n'"test-shell: tests/unit/newdir/old_test.sh is a test script in the old form, which no longer runs; port it to tests/unit/newdir/old.bats (docs/contributing/shell-unit-tests.md)"
  assert_eq "no test ran" "0" "$(run_count)"
  assert_no_plan_line "stdout names no test" "$TREE/stdout"
}

@test "TEST_SHELL_NAME runs the tests of that name and no other" {
  local code
  make_tree
  add_native tests/unit/newdir/beta.bats "first case" "second case"
  add_native tests/unit/other/gamma.bats "third case"
  code="$(run_target TEST_SHELL_NAME=second)"

  assert_eq "the target exits 0" "0" "$code"
  assert_eq "only the named test ran" \
    "tests/unit/newdir/beta.bats: second case" "$(cat "$TREE/run.log")"
  assert_tap_line "stdout plans one test" "$TREE/stdout" "1..1"
  assert_tap_line "stdout reports the named test as ok" \
    "$TREE/stdout" "ok 1 second case"
}

@test "TEST_SHELL_NAME runs only the named tests of the files TEST_SHELL_FILTER selects" {
  local code
  make_tree
  add_native tests/unit/newdir/beta.bats "first case" "second case"
  add_native tests/unit/other/gamma.bats "first case"
  code="$(run_target TEST_SHELL_FILTER=other/ TEST_SHELL_NAME=first)"

  assert_eq "the target exits 0" "0" "$code"
  assert_eq "only the named test of the selected file ran" \
    "tests/unit/other/gamma.bats: first case" "$(cat "$TREE/run.log")"
  assert_tap_line "stdout plans one test" "$TREE/stdout" "1..1"

  code="$(run_target TEST_SHELL_FILTER=other/ TEST_SHELL_NAME=second)"

  assert_nonzero_exit "a name only a filtered-out file holds fails the target" "$code"
  assert_contains "stderr says the name matches no test" \
    "$(cat "$TREE/stderr")" "test-shell: TEST_SHELL_NAME 'second' matches no test"
  assert_eq "no test ran" "0" "$(run_count)"
}

@test "a TEST_SHELL_NAME that matches no test fails test-shell with its message" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  add_native tests/unit/newdir/beta.bats "first case"
  code="$(run_target TEST_SHELL_NAME=matches-nothing)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr says the name matches no test" \
    "$(cat "$TREE/stderr")" \
    "test-shell: TEST_SHELL_NAME 'matches-nothing' matches no test"
  assert_eq "no test ran" "0" "$(run_count)"
}

@test "a TEST_SHELL_FILTER that is no valid extended regular expression fails test-shell before any test runs" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  add_native tests/unit/newdir/beta.bats "first case"
  code="$(run_target "TEST_SHELL_FILTER=(")"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr says the expression is invalid" \
    "$(cat "$TREE/stderr")" \
    "test-shell: TEST_SHELL_FILTER '(' is not a valid extended regular expression"
  assert_eq "no test ran" "0" "$(run_count)"
  assert_no_plan_line "stdout names no test" "$TREE/stdout"
}

@test "a selected native file with a missing helper library fails test-shell before any test runs" {
  local code
  make_tree
  add_stub tests/unit/newdir/alpha.bats 0
  add_native tests/unit/newdir/beta.bats "first case"
  mkdir -p "$TREE/libs/bats-support" "$TREE/libs/bats-file"
  : > "$TREE/libs/bats-support/load.bash"
  : > "$TREE/libs/bats-file/load.bash"
  code="$(run_script "$TREE/bin/bats" "$TREE/libs")"

  assert_eq "the runner exits 1" "1" "$code"
  assert_contains "stderr names the missing library and the target that installs it" \
    "$(cat "$TREE/stderr")" \
    "test-shell: $TREE/libs/bats-assert/load.bash is missing; run make install-bats"
  assert_eq "no test ran" "0" "$(run_count)"
  assert_no_plan_line "stdout names no test" "$TREE/stdout"
}

@test "a native file that fails before its tests run is listed as a failed test" {
  local code
  make_tree
  add_native tests/unit/newdir/alpha.bats "good case"
  printf 'source /no/such/helper\n@test "never" { true; }\n' >"$TREE/tests/unit/newdir/beta.bats"
  code="$(run_target)"

  assert_nonzero_exit "the target exits non-zero" "$code"
  assert_contains "stderr counts the failed load" \
    "$(cat "$TREE/stderr")" "test-shell: 1 of 1 tests failed:"
  assert_contains "stderr names the failed load" \
    "$(cat "$TREE/stderr")" "test-shell:   bats-gather-tests"$'\n'
  assert_contains "stderr shows the cause bats reported" \
    "$(cat "$TREE/stderr")" "/no/such/helper"

  code="$(run_target TEST_SHELL_NAME=good)"

  assert_nonzero_exit "the target exits non-zero with a name filter" "$code"
  assert_not_contains "stderr does not blame a name that matches" \
    "$(cat "$TREE/stderr")" "matches no test"
}
