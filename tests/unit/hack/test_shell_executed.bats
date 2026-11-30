#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the executed-script check of hack/test-shell.sh: a full run fails
# when a shell script is neither run by a test nor listed in
# tests/unit/not-executed.txt. The tests cover
#   - the ways a run counts and the ones that do not: a script started with
#     bash, one a test body sources with and without trace_test_body, a copy
#     at its repository-relative path, one reached through a relative source,
#     one nobody names, one a test only reads, one started with sh, with and
#     without mark_executed, and the command fakes, which the hook leaves out
#   - which scripts are in scope
#   - the list: each finding about it, and the entries that are fine
#   - a tree without a script, and a run whose hook did not load
#   - auto, require, off and an unknown value, with each reason the check
#     cannot run
#   - skipped tests and a red run
#   - the reader of the trace: records and its end token in the middle of a
#     line, a process that a test leaves behind with the trace open, a reader
#     that dies or stalls, and two workers.
#
# Each test builds a scratch git tree with the real runner, the real hook and
# the real tests/lib/bats/common.bash, and runs the bats the outer run
# exported as BATS, or bin/bats. The copied runner is in the exclude file of
# the tree, or it would be a script in scope. Every run names its
# TEST_SHELL_EXECUTED, because CI exports require for the outer one.
#
# Usage: bin/bats tests/unit/hack/test_shell_executed.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

# A git hook exports these, and they would point the git calls of a test and
# of its runner at the outer repository.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY

BATS_BIN="${BATS:-$PROJECT_ROOT/bin/bats}"
LIST=tests/unit/not-executed.txt

setup() {
  require_tool git
  if [ ! -f "$BATS_BIN" ] || [ ! -x "$BATS_BIN" ]; then
    skip "$BATS_BIN is not an executable bats; run make install-bats"
  fi
  if [ "${BASH_VERSINFO[0]}" -lt 4 ] ||
    { [ "${BASH_VERSINFO[0]}" -eq 4 ] && [ "${BASH_VERSINFO[1]}" -lt 1 ]; }; then
    skip "the check needs Bash 4.1, this is $BASH_VERSION"
  fi
  # A scratch tree without a .git must not find a repository above it.
  export GIT_CEILING_DIRECTORIES="$BATS_TEST_TMPDIR"
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/hack" "$TREE/tests/unit" "$TREE/tests/lib/bats" "$BATS_TEST_TMPDIR/tmp"
  git init -q "$TREE"
  echo '/hack/test-shell.sh' >>"$TREE/.git/info/exclude"
  cp -p "$PROJECT_ROOT/hack/test-shell.sh" "$PROJECT_ROOT/hack/test-shell-trace.bash" "$TREE/hack/"
  cp "$PROJECT_ROOT/tests/lib/bats/common.bash" "$TREE/tests/lib/bats/"
  echo '# The scripts no test runs.' >"$TREE/$LIST"
}

teardown() {
  # The process that the test of a leftover process starts.
  if [ -s "$BATS_TEST_TMPDIR/left.pid" ]; then
    kill "$(cat "$BATS_TEST_TMPDIR/left.pid")" 2>/dev/null || true
  fi
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# add_script <path>
# Writes a script that prints its name at the top level.
add_script() {
  mkdir -p "$TREE/$(dirname "$1")"
  echo "echo 'this is $1'" >"$TREE/$1"
}

# add_test <name> <body> [<file-level line>]
# Writes tests/unit/<name>.bats with one test, named after the file, and the
# line after its load line.
add_test() {
  {
    echo '#!/usr/bin/env bats'
    echo "load '../lib/bats/common'"
    echo "${3:-}"
    printf '@test "%s" {\n%s\n}\n' "$1" "$2"
  } >"$TREE/tests/unit/$1.bats"
}

# run_tree <mode> [<variable>=<value>]...
# Runs the runner of the tree with TEST_SHELL_EXECUTED=<mode> and the
# variables, the declared fakes first on PATH. Sets status, output (stdout)
# and STDERR, the path of its stderr.
run_tree() {
  local mode="$1"
  shift
  STDERR="$BATS_TEST_TMPDIR/stderr"
  run tree_runner TEST_SHELL_EXECUTED="$mode" "$@"
}

# tree_runner [<variable>=<value>]...
# Starts the runner for run_tree. A later variable wins over an earlier one.
tree_runner() {
  with_stubs env -u BASH_ENV -u TEST_SHELL_EXECUTED_LOG \
    BATS="$BATS_BIN" TEST_SHELL_BATS_LIBS="${TEST_SHELL_BATS_LIBS:-$PROJECT_ROOT/bin}" \
    TEST_SHELL_JOBS=1 TEST_SHELL_FILTER= TEST_SHELL_NAME= \
    TEST_SHELL_REPORT_DIR="$BATS_TEST_TMPDIR/report" TMPDIR="$BATS_TEST_TMPDIR/tmp" \
    "$@" "$TREE/hack/test-shell.sh" 2>"$STDERR"
}

# assert_clean <scripts> <run> <listed>
# The last run passed, and its stderr ends with this summary.
assert_clean() {
  assert_eq "the run exits 0 ($(cat "$STDERR"))" 0 "$status"
  assert_eq "stderr ends with the summary" \
    "test-shell: $1 scripts, $2 run by a test, $3 listed in $LIST" "$(tail -n 1 "$STDERR")"
}

# assert_finding <line>
# The last run had only green tests and failed with this line on stderr and
# without a summary.
assert_finding() {
  assert_eq "the run exits 1" 1 "$status"
  assert_not_contains "every test is green" "$output" "not ok "
  assert_eq "stderr holds the finding" "test-shell: $1" \
    "$(grep -xF -- "test-shell: $1" "$STDERR" || cat "$STDERR")"
  assert_file_not_matches "stderr holds no summary" "$STDERR" ' scripts, .* run by a test'
}

# assert_before_any_test <line>
# The last run failed with this line on stderr and ran no test.
assert_before_any_test() {
  assert_eq "the run exits 1" 1 "$status"
  assert_eq "stderr holds the reason alone" "test-shell: $1" "$(cat "$STDERR")"
  assert_eq "no test ran" '' "$output"
}

# untested <script>
# Prints the finding for a script that no test runs, without its prefix.
untested() {
  echo "$1 is run by no test and has no entry in $LIST"
}

# ---------------------------------------------------------------------------
# What counts as a run
# ---------------------------------------------------------------------------

@test "a script a test runs with bash counts and is in executed.txt" {
  add_script hack/tool.sh
  add_test direct 'bash "$PROJECT_ROOT/hack/tool.sh"'
  run_tree require
  assert_clean 1 1 0
  assert_eq "executed.txt holds its path" hack/tool.sh "$(cat "$BATS_TEST_TMPDIR/report/executed.txt")"
  assert_eq "the runner leaves no temporary file" '' "$(find "$BATS_TEST_TMPDIR/tmp" -name 'test-shell*')"
}

@test "a script a test body sources counts only with trace_test_body" {
  add_script hack/lib.sh
  add_test body 'source "$PROJECT_ROOT/hack/lib.sh"'
  run_tree require
  assert_finding "$(untested hack/lib.sh)"

  add_test body 'source "$PROJECT_ROOT/hack/lib.sh"' trace_test_body
  run_tree require
  assert_clean 1 1 0
}

@test "an unchanged copy at its repository-relative path counts" {
  add_script hack/deep/tool.sh
  add_test copy '
    mkdir -p "$BATS_TEST_TMPDIR/copy/hack/deep"
    cp "$PROJECT_ROOT/hack/deep/tool.sh" "$BATS_TEST_TMPDIR/copy/hack/deep/"
    bash "$BATS_TEST_TMPDIR/copy/hack/deep/tool.sh"'
  run_tree require
  assert_clean 1 1 0

  # The same name in another directory is no copy of it.
  add_test copy '
    mkdir -p "$BATS_TEST_TMPDIR/copy/deep"
    cp "$PROJECT_ROOT/hack/deep/tool.sh" "$BATS_TEST_TMPDIR/copy/deep/"
    bash "$BATS_TEST_TMPDIR/copy/deep/tool.sh"'
  run_tree require
  assert_finding "$(untested hack/deep/tool.sh)"
}

@test "a script reached only through a relative source of another script counts" {
  add_script lib/part.sh
  mkdir -p "$TREE/hack"
  # shellcheck disable=SC2016 # expanded when the script runs
  printf '%s\n' 'cd "$(dirname "$0")" || exit 1' '. ./../lib/./part.sh' >"$TREE/hack/main.sh"
  add_test relative 'bash "$PROJECT_ROOT/hack/main.sh"'
  run_tree require
  assert_clean 2 2 0
}

@test "a script no test names is a finding" {
  add_script hack/tool.sh
  add_test other 'true'
  run_tree require
  assert_finding "$(untested hack/tool.sh)"
}

@test "a script a test only reads is a finding" {
  add_script hack/tool.sh
  add_test reads 'grep -q "this is" "$PROJECT_ROOT/hack/tool.sh"'
  run_tree require
  assert_finding "$(untested hack/tool.sh)"
}

@test "a script run with sh counts only after mark_executed" {
  add_script hack/tool.sh
  add_test posix 'sh "$PROJECT_ROOT/hack/tool.sh"'
  run_tree require
  assert_finding "$(untested hack/tool.sh)"

  add_test posix 'sh "$PROJECT_ROOT/hack/tool.sh"; mark_executed hack/tool.sh'
  run_tree require
  assert_clean 1 1 0
}

@test "the hook leaves a command fake out and traces a Bash that it starts" {
  local log="$BATS_TEST_TMPDIR/trace" child="$BATS_TEST_TMPDIR/child.sh"
  echo true >"$child"
  : >"$log"
  stub_on tool alone
  stub_on tool child --exec "bash '$child'"

  with_stubs env BASH_ENV="$PROJECT_ROOT/hack/test-shell-trace.bash" TEST_SHELL_EXECUTED_LOG="$log" tool alone
  assert_size_zero "$log"
  with_stubs env BASH_ENV="$PROJECT_ROOT/hack/test-shell-trace.bash" TEST_SHELL_EXECUTED_LOG="$log" tool child
  assert_eq "the trace holds the child alone" "$child" "$(cut -d '|' -f 2 "$log" | sort -u)"
}

# ---------------------------------------------------------------------------
# Which scripts are in scope
# ---------------------------------------------------------------------------

@test "test code, ignored files and deleted files are not in scope" {
  add_script tests/lib/helper.sh
  add_script tests/container-images/verify.sh
  add_script tests/scripts/tool.sh
  add_script tests/unit/old/old_test.sh
  cp "$PROJECT_ROOT/tests/unit/legacy_scripts.bats" "$TREE/tests/unit/"
  add_script scratch/ignored.sh
  echo '/scratch/' >"$TREE/.gitignore"
  add_script hack/gone.sh
  git -C "$TREE" add hack/gone.sh
  rm "$TREE/hack/gone.sh"
  add_test other 'true'
  run_tree require
  assert_clean 0 0 0
}

@test "a script whose name is not ASCII is in scope" {
  add_script hack/prüfung.sh
  add_test other 'true'
  run_tree require
  assert_finding "$(untested hack/prüfung.sh)"
}

# ---------------------------------------------------------------------------
# The list
# ---------------------------------------------------------------------------

@test "a listed script nobody runs passes and is counted" {
  add_script hack/listed.sh
  add_script hack/tool.sh
  # Without a newline at the end, read alone would drop the entry.
  printf 'hack/listed.sh: needs a cluster' >>"$TREE/$LIST"
  add_test direct 'bash "$PROJECT_ROOT/hack/tool.sh"'
  run_tree require
  assert_clean 2 1 1
  assert_eq "executed.txt holds the script that ran alone" hack/tool.sh \
    "$(cat "$BATS_TEST_TMPDIR/report/executed.txt")"
}

@test "a listed script a test runs is a finding" {
  add_script hack/tool.sh
  echo 'hack/tool.sh: needs a cluster' >>"$TREE/$LIST"
  add_test direct 'bash "$PROJECT_ROOT/hack/tool.sh"'
  run_tree require
  assert_finding "$LIST lists hack/tool.sh, but a test runs it; remove the entry"
}

@test "a listed path that is no script in scope is a finding" {
  local path
  for path in hack/gone.sh tests/lib/helper.sh; do
    add_script tests/lib/helper.sh
    echo "$path: no longer here" >"$TREE/$LIST"
    add_test other 'true'
    run_tree require
    assert_finding "$LIST lists $path, which is no script in scope"
  done
}

@test "a line of the list without a reason is a finding with its number" {
  local entry
  add_script hack/listed.sh
  add_test other 'true'
  for entry in 'hack/listed.sh' 'hack/listed.sh:' 'hack/listed.sh:  '; do
    printf '# a comment\n\n%s\n' "$entry" >"$TREE/$LIST"
    run_tree require
    assert_finding "$LIST line 3 has no reason"
    assert_eq "it is the only finding for '$entry'" 1 "$(grep -c '^test-shell: ' "$STDERR")"
  done
}

@test "a script listed twice is a finding" {
  add_script hack/listed.sh
  printf 'hack/listed.sh: one\nhack/listed.sh: two\n' >"$TREE/$LIST"
  add_test other 'true'
  run_tree require
  assert_finding "$LIST lists hack/listed.sh twice"
}

@test "a missing list is a finding" {
  add_script hack/tool.sh
  rm "$TREE/$LIST"
  add_test direct 'bash "$PROJECT_ROOT/hack/tool.sh"'
  run_tree require
  assert_finding "$LIST is missing"
}

@test "an empty list passes when every script runs" {
  add_script hack/tool.sh
  : >"$TREE/$LIST"
  add_test direct 'bash "$PROJECT_ROOT/hack/tool.sh"'
  run_tree require
  assert_clean 1 1 0
}

# ---------------------------------------------------------------------------
# Empty inputs
# ---------------------------------------------------------------------------

@test "a tree with no script in scope passes" {
  add_test other 'true'
  run_tree require
  assert_clean 0 0 0
  assert_size_zero "$BATS_TEST_TMPDIR/report/executed.txt"
}

@test "a green run whose hook did not load is a finding" {
  add_script hack/tool.sh
  rm "$TREE/hack/test-shell-trace.bash"
  add_test direct 'bash "$PROJECT_ROOT/hack/tool.sh"'
  run_tree require
  assert_finding 'the trace recorded nothing, so no script counts as run'
  assert_eq "it is the only finding" 1 "$(grep -c '^test-shell: ' "$STDERR")"
}

# ---------------------------------------------------------------------------
# The modes
# ---------------------------------------------------------------------------

# check_selection <variable> <value> <status>
# A run that selects part of the suite skips the check under auto and fails
# before any test under require. The status of the auto run is the one of
# bats.
check_selection() {
  local reason='TEST_SHELL_FILTER or TEST_SHELL_NAME selects part of the suite'
  add_script hack/tool.sh
  add_test green 'true'
  add_test red 'false'
  run_tree auto "$1=$2"
  assert_eq "auto exits with the status of bats" "$3" "$status"
  assert_eq "auto says why it skips the check" "test-shell: executed-script check skipped: $reason" \
    "$(head -n 1 "$STDERR")"
  assert_contains "auto runs the selected test" "$output" "ok 1 $2"
  assert_file_not_exist "$BATS_TEST_TMPDIR/report/executed.txt"

  run_tree require "$1=$2"
  assert_before_any_test "TEST_SHELL_EXECUTED=require, but $reason"
}
for variable in TEST_SHELL_FILTER TEST_SHELL_NAME; do
  bats_test_function --description "with $variable set, auto skips the check and require fails" -- \
    check_selection "$variable" green 0
done
bats_test_function --description "with a red test selected, auto skips the check and fails as bats does" -- \
  check_selection TEST_SHELL_NAME red 1

@test "outside a git work tree, auto skips the check and require fails" {
  rm -rf "$TREE/.git"
  add_script hack/tool.sh
  add_test other 'true'
  run_tree auto
  assert_eq "auto exits 0" 0 "$status"
  assert_eq "auto says why it skips the check" \
    "test-shell: executed-script check skipped: git ls-files failed in $TREE" "$(cat "$STDERR")"

  run_tree require
  assert_before_any_test "TEST_SHELL_EXECUTED=require, but git ls-files failed in $TREE"
}

@test "without a FIFO, auto skips the check and require fails" {
  local path
  stub_on mkfifo '*' --rc 1
  add_script hack/tool.sh
  add_test other 'true'
  run_tree auto
  path="$(stub_calls mkfifo)"
  assert_eq "auto exits 0" 0 "$status"
  assert_starts_with "the FIFO lies in the temporary directory" "$path" "$BATS_TEST_TMPDIR/tmp/"
  assert_eq "auto says why it skips the check" \
    "test-shell: executed-script check skipped: mkfifo $path failed" "$(cat "$STDERR")"

  stub_calls_clear
  run_tree require
  assert_before_any_test "TEST_SHELL_EXECUTED=require, but mkfifo $(stub_calls mkfifo) failed"
  assert_eq "no run leaves a temporary file" '' "$(find "$BATS_TEST_TMPDIR/tmp" -name 'test-shell*')"
}

@test "off leaves the check out and keeps the caller's BASH_ENV and log" {
  add_script hack/tool.sh
  : >"$BATS_TEST_TMPDIR/caller-env"
  add_test env 'echo "$BASH_ENV|$TEST_SHELL_EXECUTED_LOG" >"$SEEN"'
  run_tree off SEEN="$BATS_TEST_TMPDIR/seen" BASH_ENV="$BATS_TEST_TMPDIR/caller-env" \
    TEST_SHELL_EXECUTED_LOG="$BATS_TEST_TMPDIR/caller-log"
  assert_eq "off exits 0" 0 "$status"
  assert_eq "off prints nothing on stderr" '' "$(cat "$STDERR")"
  assert_eq "the test sees both variables as the caller set them" \
    "$BATS_TEST_TMPDIR/caller-env|$BATS_TEST_TMPDIR/caller-log" "$(cat "$BATS_TEST_TMPDIR/seen")"
}

@test "while the check runs, the hook replaces a BASH_ENV of the caller" {
  add_test env 'echo "$BASH_ENV" >"$SEEN"'
  run_tree require SEEN="$BATS_TEST_TMPDIR/seen" BASH_ENV="$BATS_TEST_TMPDIR/caller-env"
  assert_clean 0 0 0
  assert_eq "the test sees the hook" "$TREE/hack/test-shell-trace.bash" "$(cat "$BATS_TEST_TMPDIR/seen")"
}

@test "an unknown value fails before any test" {
  add_test other 'true'
  run_tree sometimes
  assert_before_any_test "TEST_SHELL_EXECUTED must be auto, require or off, got 'sometimes'"
}

@test "an empty value means auto" {
  add_test other 'true'
  run_tree '' TEST_SHELL_NAME=other
  assert_eq "the run exits 0" 0 "$status"
  assert_file_contains_fixed "it skips the check with a notice" "$STDERR" \
    'test-shell: executed-script check skipped: '
}

# ---------------------------------------------------------------------------
# Skipped and red tests, executed.txt
# ---------------------------------------------------------------------------

@test "after a skipped test, auto only notes a script no test runs and require fails" {
  add_script hack/tool.sh
  add_test skips 'skip "no tool"'
  run_tree auto
  assert_eq "auto exits 0" 0 "$status"
  assert_file_contains_fixed "auto notes the script" "$STDERR" \
    'test-shell: note: hack/tool.sh is run by no test (1 tests were skipped, so this run cannot tell)'
  assert_eq "auto ends with the summary" \
    "test-shell: 1 scripts, 0 run by a test, 0 listed in $LIST" "$(tail -n 1 "$STDERR")"

  run_tree require
  assert_finding "$(untested hack/tool.sh)"
}

@test "a skip without a reason counts as a skipped test" {
  add_script hack/tool.sh
  add_test skips 'skip'
  run_tree auto
  assert_eq "auto exits 0" 0 "$status"
  assert_file_contains_fixed "auto notes the script" "$STDERR" '(1 tests were skipped,'
}

@test "after a skipped test, a finding about the list still fails auto" {
  add_script hack/tool.sh
  echo 'hack/gone.sh: no longer here' >>"$TREE/$LIST"
  add_test skips 'skip "no tool"'
  run_tree auto
  assert_finding "$LIST lists hack/gone.sh, which is no script in scope"
}

@test "without a skipped test, auto fails on a script no test runs" {
  add_script hack/tool.sh
  # The name holds the words of a skip, and no skip is what it is.
  add_test other-skip-is-none 'true'
  run_tree auto
  assert_finding "$(untested hack/tool.sh)"
}

@test "a red test leaves the check out" {
  add_script hack/tool.sh
  add_test red 'false'
  run_tree require
  assert_eq "the run exits with the status of bats" 1 "$status"
  assert_contains "the test is red" "$output" "not ok 1 red"
  assert_eq "stderr lists the failed test and nothing else" \
    "$(printf 'test-shell: 1 of 1 tests failed:\ntest-shell:   red')" "$(cat "$STDERR")"
}

@test "a run without a clean check leaves no executed.txt of an earlier run" {
  local mode
  add_test other 'true'
  for mode in off require; do
    mkdir -p "$BATS_TEST_TMPDIR/report"
    echo hack/old.sh >"$BATS_TEST_TMPDIR/report/executed.txt"
    [ "$mode" = off ] || add_script hack/tool.sh
    run_tree "$mode"
    assert_file_not_exist "$BATS_TEST_TMPDIR/report/executed.txt"
  done
}

@test "an executed.txt that cannot be written fails the run" {
  add_test other 'true'
  mkdir -p "$BATS_TEST_TMPDIR/report/executed.txt"
  run_tree require
  assert_finding "could not write $BATS_TEST_TMPDIR/report/executed.txt"
}

# ---------------------------------------------------------------------------
# The reader of the trace
# ---------------------------------------------------------------------------

@test "a record and the end token count in the middle of a line" {
  add_script hack/tool.sh
  # What two writers leave behind when their lines mix: a record behind part
  # of a long line, and a last line without its end.
  add_test mixed '
    printf "part of a long line+test-shell-executed|%s|/| x\n" hack/tool.sh >>"$TEST_SHELL_EXECUTED_LOG"
    printf "a line without an end" >>"$TEST_SHELL_EXECUTED_LOG"'
  run_tree require
  assert_clean 1 1 0
}

@test "a process that holds the trace open does not hold up the run" {
  add_script hack/tool.sh
  # The traced Bash becomes the sleep, which keeps its descriptors.
  add_test leaves '
    bash -c "echo \$\$ >\"$LEFT\"; exec sleep 60" </dev/null >/dev/null 2>&1 3>&- &
    while [ ! -s "$LEFT" ]; do sleep 0.1; done
    bash "$PROJECT_ROOT/hack/tool.sh"'
  SECONDS=0
  run_tree require LEFT="$BATS_TEST_TMPDIR/left.pid"
  assert_clean 1 1 0
  if [ "$SECONDS" -ge 15 ]; then
    fail "the run took $SECONDS s"
  fi
  run kill -0 "$(cat "$BATS_TEST_TMPDIR/left.pid")"
  assert_eq "the process is still there" 0 "$status"
}

# fake_reader <sed or awk> <body>
# Declares a fake whose body answers the call that reads the trace. Every
# other call goes to the real command.
fake_reader() {
  stub_on "$1" '*' --exec "exec $(command -v "$1") \"\$@\""
  stub_on "$1" '*test-shell-executed*' --exec "$2"
}

# The body of a sed that reads one record from the FIFO, its last argument,
# and dies. Every Bash that opens the FIFO after that has no reader.
# shellcheck disable=SC2016 # expanded in the fake
DIES_MID_RUN='for fifo; do :; done; read -r _ <"$fifo"; exit 1'

# check_dead_reader <sed or awk> <body> [<trap command>]
# A reader that dies fails a green run, and no Bash that starts later blocks.
# The run starts with the given trap.
check_dead_reader() {
  add_script hack/tool.sh
  add_test direct '
    for i in 1 2 3; do bash "$PROJECT_ROOT/hack/tool.sh"; done'
  fake_reader "$1" "$2"
  run_dead() {
    eval "$1"
    tree_runner TEST_SHELL_EXECUTED=auto
  }
  STDERR="$BATS_TEST_TMPDIR/stderr"
  run run_dead "${3:-}"
  assert_finding 'the trace reader failed, so no script counts as run'
  assert_contains "the test after the death of the reader runs" "$output" "ok 1 direct"
  assert_eq "the runner leaves no temporary file" '' "$(find "$BATS_TEST_TMPDIR/tmp" -name 'test-shell*')"
}
bats_test_function --description "a reader that dies during the run fails it" -- \
  check_dead_reader sed "$DIES_MID_RUN"
# GitHub's runner ignores SIGPIPE, and a shell cannot set it back to default.
bats_test_function --description "a reader that dies during the run fails it with SIGPIPE ignored" -- \
  check_dead_reader sed "$DIES_MID_RUN" "trap '' PIPE"
bats_test_function --description "a reader that never opens the trace fails the run" -- \
  check_dead_reader sed 'exit 1'
bats_test_function --description "a reader that loses its second half fails the run" -- \
  check_dead_reader awk 'exit 1'

@test "a Bash that waits for a dead reader goes on" {
  add_script hack/tool.sh
  add_test direct 'bash "$PROJECT_ROOT/hack/tool.sh"'
  fake_reader sed "$DIES_MID_RUN"
  # Half a second between the death of the reader and the removal of the
  # FIFO, in which the Bash of the test opens it.
  stub_on mv '*' --exec "$(command -v sleep) 0.5; exec $(command -v mv) \"\$@\""
  run_tree require
  assert_finding 'the trace reader failed, so no script counts as run'
}

@test "a red run with a dead reader keeps the status of bats" {
  add_test red 'false'
  fake_reader sed "$DIES_MID_RUN"
  run_tree require
  assert_eq "the run exits 1" 1 "$status"
  assert_eq "stderr lists the failed test and nothing else" \
    "$(printf 'test-shell: 1 of 1 tests failed:\ntest-shell:   red')" "$(cat "$STDERR")"
}

@test "a reader that stalls is killed after 100 waits and fails a green run" {
  local pid
  add_script hack/tool.sh
  add_test direct 'bash "$PROJECT_ROOT/hack/tool.sh"'
  fake_reader awk "echo \$\$ >\"\$STUB_DIR/state/pid\"; exec $(command -v sleep) 600"
  stub_on sleep '*'
  run_tree require
  assert_finding 'the trace reader failed, so no script counts as run'
  assert_eq "the runner waited 100 times" 100 "$(stub_calls sleep | grep -cx '0.1')"
  # A killed process stays a zombie until its parent reaps it, and kill -0
  # still finds it.
  pid="$(cat "$STUB_DIR/state/pid")"
  run ps -o stat= -p "$pid"
  case "$output" in
    '' | Z*) check_passed "the stalled reader is gone" ;;
    *) fail "the stalled reader $pid still runs (state $output)" ;;
  esac
  assert_eq "the runner leaves no temporary file" '' "$(find "$BATS_TEST_TMPDIR/tmp" -name 'test-shell*')"
}

@test "TEST_SHELL_JOBS=2 finds the scripts that both files run" {
  if ! command -v parallel >/dev/null 2>&1 ||
    { ! command -v flock >/dev/null 2>&1 && ! command -v shlock >/dev/null 2>&1; }; then
    skip "GNU parallel or flock/shlock is not installed, so two workers cannot run"
  fi
  add_script hack/one.sh
  add_script hack/two.sh
  add_test one 'bash "$PROJECT_ROOT/hack/one.sh"'
  add_test two 'bash "$PROJECT_ROOT/hack/two.sh"'
  run_tree require TEST_SHELL_JOBS=2
  assert_clean 2 2 0
  assert_eq "executed.txt holds both, sorted" "$(printf 'hack/one.sh\nhack/two.sh')" \
    "$(cat "$BATS_TEST_TMPDIR/report/executed.txt")"
}
