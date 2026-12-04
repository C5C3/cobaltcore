#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/test-shell.sh: run the shell unit tests under tests/unit/ through
# bats. A test is either a native bats file, any *.bats there, or an old
# *_test.sh script, which runs as one bats test that
# tests/unit/legacy_scripts.bats registers. `make test-shell` calls it after
# `make install-bats`. docs/contributing/shell-unit-tests.md says how a
# native file is written.
#
# Before any test runs, it fails on a symlink under tests/unit/ whose target
# is missing, on a .sh file there whose name does not end in _test.sh, on a
# tree find cannot walk, on a tree without any test, on a filter that
# selects nothing, and on a missing helper library while a native file is
# selected.
#
# Environment:
#   BATS                   the bats to run; default bin/bats under the
#                          repository root, which make install-bats links
#   TEST_SHELL_JOBS        parallel workers; default the number of online
#                          CPUs. Each runs one file at a time, its tests
#                          one after the other. Above 1 bats needs GNU
#                          parallel and flock or shlock. Unset or empty, a
#                          missing tool makes the run serial with a
#                          notice; set above 1, it fails the run before
#                          any test runs.
#   TEST_SHELL_FILTER      extended regular expression matched against the
#                          path of each native file and each script, such as
#                          renovate/; unset or empty selects every file
#   TEST_SHELL_NAME        expression bats matches against the test names
#                          (bats --filter); set, it runs the matching tests
#                          of the selected native files and no script, which
#                          has no test names; unset or empty runs every test
#   TEST_SHELL_BATS_LIBS   directory that holds bats-support, bats-assert
#                          and bats-file, exported for
#                          tests/lib/bats/common.bash; default bin/ under the
#                          repository root, where make install-bats puts them
#   TEST_SHELL_REPORT_DIR  directory of the JUnit report report.xml and of
#                          executed.txt; default _output/test-shell, a
#                          relative value resolved against the repository root
#   TEST_SHELL_EXECUTED    the executed-script check: auto (also unset or
#                          empty) runs it when it can run and says on stderr
#                          why when it cannot, require fails the run before
#                          any test runs when it cannot, and off leaves it
#                          out, with BASH_ENV and TEST_SHELL_EXECUTED_LOG as
#                          they are
#
# The executed-script check fails a full run when a shell script of the
# repository is neither run by a test nor listed in
# tests/unit/not-executed.txt. It covers every *.sh file that git tracks or
# would add, outside tests/unit/, tests/lib/, tests/container-images/ and
# tests/scripts/. It needs Bash 4.1, no TEST_SHELL_FILTER and no
# TEST_SHELL_NAME, git, and a directory for temporary files that takes a
# FIFO. hack/test-shell-trace.bash, which replaces a BASH_ENV of the caller,
# makes every Bash write its trace into that FIFO, and a reader keeps each
# distinct file and directory. A script counts as run when one of these paths
# is the script, or ends in its repository-relative path, as a copy in a
# temporary directory does. The check runs after a green run only. A clean
# one prints a summary and writes the scripts that ran to executed.txt.
#
# stdout carries the TAP stream of bats: an "ok" line per green test, and a
# "not ok" line followed by the test's output per red one. A native file
# brings one test per @test, a script is one test. The stderr of bats
# follows once bats is done; it holds the "not ok" line of a native file
# that fails before its tests run. A red run ends with the list of failed
# tests on stderr. The exit status is the one of bats, or 1 when the
# executed-script check fails.
#
# The script runs under Bash 3.2: it builds the bats arguments with `set --`,
# because an empty array under `set -u` is an unbound variable there.
#
# Usage: hack/test-shell.sh

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1

executed="${TEST_SHELL_EXECUTED:-auto}"
case "$executed" in
  auto | require | off) ;;
  *)
    echo "test-shell: TEST_SHELL_EXECUTED must be auto, require or off, got '$executed'" >&2
    exit 1
    ;;
esac

# ---------------------------------------------------------------------------
# Pre-run checks: each fails the run before any test runs.
# ---------------------------------------------------------------------------

broken="$(find -L tests/unit -type l)" || { echo 'test-shell: find could not walk tests/unit' >&2; exit 1; }
broken="$(printf '%s\n' "$broken" | LC_ALL=C sort)"
if [ -n "$broken" ]; then
  printf '%s\n' "$broken" | sed 's|^|test-shell: |; s|$| is a symlink whose target does not exist, so nothing behind it would run|' >&2
  exit 1
fi
stray="$(find -L tests/unit ! -type d -name '*.sh' ! -name '*_test.sh')" || { echo 'test-shell: find could not walk tests/unit' >&2; exit 1; }
stray="$(printf '%s\n' "$stray" | LC_ALL=C sort)"
if [ -n "$stray" ]; then
  printf '%s\n' "$stray" | sed 's|^|test-shell: |; s|$| does not end in _test.sh and would never run; rename it, or move a helper under tests/lib/|' >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Selection: the scripts and the native files, then the two filters.
# ---------------------------------------------------------------------------

legacy="$(find -L tests/unit ! -type d -name '*_test.sh')" || { echo 'test-shell: find could not walk tests/unit' >&2; exit 1; }
native="$(find -L tests/unit ! -type d -name '*.bats' ! -path tests/unit/legacy_scripts.bats)" || { echo 'test-shell: find could not walk tests/unit' >&2; exit 1; }
native="$(printf '%s\n' "$native" | LC_ALL=C sort)"
if [ -z "$legacy" ] && [ -z "$native" ]; then
  echo 'test-shell: no *_test.sh and no *.bats test found under tests/unit' >&2
  exit 1
fi

# filter_paths <list> prints the lines of <list> that match TEST_SHELL_FILTER
# and returns the status of grep: 1 for no match, 2 for an invalid
# expression, which grep reports before it reads a line.
filter_paths() {
  printf '%s\n' "$1" | grep -E -- "$TEST_SHELL_FILTER"
}

if [ -n "${TEST_SHELL_FILTER:-}" ]; then
  rc=0
  legacy="$(filter_paths "$legacy")" || rc=$?
  [ "$rc" -le 1 ] && { native="$(filter_paths "$native")" || rc=$?; }
  if [ "$rc" -gt 1 ]; then
    echo "test-shell: TEST_SHELL_FILTER '$TEST_SHELL_FILTER' is not a valid extended regular expression" >&2
    exit 1
  fi
  if [ -z "$legacy" ] && [ -z "$native" ]; then
    echo "test-shell: TEST_SHELL_FILTER '$TEST_SHELL_FILTER' matches no test file" >&2
    exit 1
  fi
fi
# tests/unit/legacy_scripts.bats applies the same filter to its own list.
export TEST_SHELL_FILTER

# A script has no test names, so a name filter runs native tests only.
if [ -n "${TEST_SHELL_NAME:-}" ]; then
  legacy=
  if [ -z "$native" ]; then
    echo "test-shell: TEST_SHELL_NAME '$TEST_SHELL_NAME' matches no test" >&2
    exit 1
  fi
fi

# tests/lib/bats/common.bash loads the three libraries from this directory,
# which a relative value names below the root.
TEST_SHELL_BATS_LIBS="${TEST_SHELL_BATS_LIBS:-$ROOT/bin}"
case "$TEST_SHELL_BATS_LIBS" in
  /*) ;;
  *) TEST_SHELL_BATS_LIBS="$ROOT/$TEST_SHELL_BATS_LIBS" ;;
esac
export TEST_SHELL_BATS_LIBS
if [ -n "$native" ]; then
  for lib in bats-support bats-assert bats-file; do
    if [ ! -f "$TEST_SHELL_BATS_LIBS/$lib/load.bash" ]; then
      echo "test-shell: $TEST_SHELL_BATS_LIBS/$lib/load.bash is missing; run make install-bats" >&2
      exit 1
    fi
  done
fi

# ---------------------------------------------------------------------------
# bats and its options
# ---------------------------------------------------------------------------

bats="${BATS:-$ROOT/bin/bats}"
if [ ! -f "$bats" ] || [ ! -x "$bats" ]; then
  echo "test-shell: $bats is not an executable bats; run make install-bats" >&2
  exit 1
fi

# bats runs more than one worker only with GNU parallel and a lock tool.
missing=
if ! command -v parallel >/dev/null 2>&1; then
  missing=parallel
elif ! command -v flock >/dev/null 2>&1 && ! command -v shlock >/dev/null 2>&1; then
  missing=flock
fi

if [ -z "${TEST_SHELL_JOBS:-}" ]; then
  jobs="$(getconf _NPROCESSORS_ONLN 2>/dev/null)" || jobs=1
  case "$jobs" in
    '' | 0* | *[!0-9]*) jobs=1 ;;
  esac
  if [ -n "$missing" ]; then
    echo "test-shell: running serially, $missing is not installed" >&2
    jobs=1
  fi
else
  jobs="$TEST_SHELL_JOBS"
  case "$jobs" in
    0* | *[!0-9]*)
      echo "test-shell: TEST_SHELL_JOBS must be a positive integer, got '$jobs'" >&2
      exit 1
      ;;
  esac
  if [ "$jobs" -gt 1 ] && [ -n "$missing" ]; then
    echo "test-shell: TEST_SHELL_JOBS=$jobs needs $missing, which is not installed" >&2
    exit 1
  fi
fi

# bats takes the worker count and the report file name from these when its
# flags do not set them. TEST_SHELL_JOBS alone sets the workers here, and
# the report is always report.xml.
unset BATS_NUMBER_OF_PARALLEL_JOBS BATS_REPORT_FILENAME

report_dir="${TEST_SHELL_REPORT_DIR:-_output/test-shell}"
if ! mkdir -p "$report_dir"; then
  echo "test-shell: could not create $report_dir" >&2
  exit 1
fi
# Only a clean check writes it, so one of an earlier run must not stay.
rm -f "$report_dir/executed.txt"

set -- --formatter tap --report-formatter junit --output "$report_dir"
if [ "$jobs" -gt 1 ]; then
  # The tests of one file run one after the other, and only the files run
  # side by side. A test that runs beside others of its file needs a free
  # worker first, and while all are busy bats waits a full second before it
  # looks again. Most tests take a fraction of that, so with four workers
  # the suite took about two minutes longer.
  set -- "$@" --jobs "$jobs" --no-parallelize-within-files
fi
if [ -n "${TEST_SHELL_NAME:-}" ]; then
  set -- "$@" --filter "$TEST_SHELL_NAME"
fi
if [ -n "$legacy" ]; then
  set -- "$@" tests/unit/legacy_scripts.bats
fi
# The files that took more than 40 s in the CI run 46275515492, the slowest
# first. They start first, so that at the end of a run with several workers
# no long file runs alone while the other workers have nothing left. With
# its times on four workers, this shortens the run by about 30 s. A file that
# is not selected or no longer exists is left out.
slow_files='tests/unit/ci/chaos_workload.bats
tests/unit/hack/teardown_infra_external_cluster.bats
tests/unit/lab/bgp_fabric_lab_runner.bats
tests/unit/hack/chaos_random.bats
tests/unit/hack/dizzy_soak_runner.bats
tests/unit/hack/ci_resolve_e2e_images.bats
tests/unit/ci/chaos_random_catalogue.bats
tests/unit/hack/nix_lock.bats'
# Both greps take one pattern per line. The first keeps the order of its
# input, the list.
native="$(grep -xF -- "$native" <<<"$slow_files")
$(grep -vxF -- "$slow_files" <<<"$native")"
# A here-document, not a process substitution, keeps the loop in this shell.
while IFS= read -r file; do
  [ -z "$file" ] || set -- "$@" "$file"
done <<EOF
$native
EOF

log="$(mktemp "${TMPDIR:-/tmp}/test-shell.XXXXXX")" || {
  echo "test-shell: could not create a temporary log" >&2
  exit 1
}
trace_dir=
reader=
cleanup() {
  # The reader has a process group of its own, so an interrupt that ends this
  # run does not reach it.
  [ -z "$reader" ] || kill -- "-$reader" 2>/dev/null
  rm -f "$log" "$log.err" "$log.trace" "$log.scripts"
  [ -z "$trace_dir" ] || rm -rf "$trace_dir" "$trace_dir.gone"
}
trap cleanup EXIT

# ---------------------------------------------------------------------------
# The executed-script check: whether it can run, its trace and its findings
# ---------------------------------------------------------------------------

not_executed=tests/unit/not-executed.txt

# executed_skip <reason>
# Leaves the check out and says why, or ends the run for require.
executed_skip() {
  if [ "$executed" = require ]; then
    echo "test-shell: TEST_SHELL_EXECUTED=require, but $1" >&2
    exit 1
  fi
  echo "test-shell: executed-script check skipped: $1" >&2
  executed=off
}

# start_trace
# Starts the reader of the FIFO, opens the FIFO for this shell as descriptor
# 9, and exports the hook. Writes a distinct "<source>|<directory>" line per
# pair to $log.trace.
#
# The reader ends when it reads end_token, not at the end of the FIFO, which
# a process that a test left behind can hold open. sed finds the token and
# the records anywhere in a line: xtrace writes a line above 4096 bytes in
# pieces, and with several workers the line of another process lands between
# two of them. sed also comes first because mawk handles no line before its
# whole input buffer is full.
#
# A Bash that opens the FIFO without a reader would block for good. Once the
# reader has ended, for whatever reason, its subshell opens the FIFO for
# reading and writing, which lets every blocked Bash go on, and moves the
# directory away in one step, so that a later one cannot open it and runs
# untraced. The status of the subshell is 0 only when the reader saw the
# token, because this shell holds descriptor 9 until it wrote it.
start_trace() {
  end_token="test-shell-end-$$-$RANDOM$RANDOM"
  # Job control gives the reader a process group, so that one kill ends it all.
  set -m
  (
    set +m
    LC_ALL=C sed -n -e '/+test-shell-executed|/p' -e "/$end_token/q" "$trace_dir/log" |
      LC_ALL=C awk '{
        n = split($0, part, /[+]test-shell-executed[|]/)
        for (i = 2; i <= n; i++)
          if (split(part[i], field, "|") >= 3 && !seen[field[1] "|" field[2]]++)
            print field[1] "|" field[2]
      }' >"$log.trace"
    rc=$?
    { mv "$trace_dir" "$trace_dir.gone" && rm -rf "$trace_dir.gone"; } 8<>"$trace_dir/log"
    exit "$rc"
  ) </dev/null >/dev/null 2>&1 &
  reader=$!
  set +m
  exec 9>"$trace_dir/log"
  export BASH_ENV="$ROOT/hack/test-shell-trace.bash"
  export TEST_SHELL_EXECUTED_LOG="$trace_dir/log"
  # One traced Bash, so that an empty trace means the hook did not load, also
  # when no test starts a Bash.
  bash -c : 9>&-
}

# stop_trace
# Ends the reader and sets trace_status to its status. A reader that has not
# ended after 10 seconds is killed.
stop_trace() {
  local n=0
  # A command of this shell can be a Bash script, such as a wrapper of sleep,
  # and it would block on a FIFO that sed no longer reads.
  unset BASH_ENV TEST_SHELL_EXECUTED_LOG
  # In a subshell of its own: without a reader the write ends the shell that
  # makes it, and behind a stalled one it blocks.
  (printf '%s\n' "$end_token" >&9) 2>/dev/null &
  exec 9>&-
  while kill -0 "$reader" 2>/dev/null && [ "$n" -lt 100 ]; do
    sleep 0.1
    n=$((n + 1))
  done
  ! kill -0 "$reader" 2>/dev/null || kill -- "-$reader" 2>/dev/null
  wait "$reader" 2>/dev/null
  trace_status=$?
  reader=
}

# executed_scripts
# Prints each script of $log.scripts that $log.trace says Bash ran. It
# resolves a relative source against its directory, removes the "." and ".."
# segments, and looks every suffix of the path up among the scripts.
executed_scripts() {
  LC_ALL=C awk '
    FILENAME == ARGV[1] { script[$0] = 1; next }
    {
      bar = index($0, "|")
      path = substr($0, 1, bar - 1)
      if (path == "") next
      if (path !~ /^\//) path = substr($0, bar + 1) "/" path
      n = split(path, part, "/")
      depth = 0
      for (i = 1; i <= n; i++) {
        if (part[i] == "..") { if (depth > 0) depth-- }
        else if (part[i] != "" && part[i] != ".") kept[++depth] = part[i]
      }
      suffix = ""
      for (i = depth; i > 0; i--) {
        suffix = kept[i] (suffix == "" ? "" : "/" suffix)
        if (suffix in script) ran[suffix] = 1
      }
    }
    END { for (path in ran) print path }' "$log.scripts" "$log.trace" | LC_ALL=C sort
}

# check_executed
# Compares the scripts, the ones that ran and the list. Prints one line per
# finding and returns 1 when there is one; a clean check prints the summary
# and writes executed.txt.
check_executed() {
  local ran script line path skipped listed='' number=0 total=0 count=0 entries=0 clean=1
  if [ "$trace_status" -ne 0 ]; then
    echo 'test-shell: the trace reader failed, so no script counts as run' >&2
    return 1
  fi
  if [ ! -s "$log.trace" ]; then
    echo 'test-shell: the trace recorded nothing, so no script counts as run' >&2
    return 1
  fi

  while IFS= read -r script; do
    case "$script" in
      '' | tests/unit/* | tests/lib/* | tests/container-images/* | tests/scripts/*) ;;
      *) [ ! -f "$script" ] || printf '%s\n' "$script" ;;
    esac
  done >"$log.scripts" <<EOF
$scripts
EOF
  ran="$(executed_scripts)"

  if [ ! -f "$not_executed" ]; then
    echo "test-shell: $not_executed is missing" >&2
    clean=0
  else
    # The second test reads a last line without a newline.
    while IFS= read -r line || [ -n "$line" ]; do
      number=$((number + 1))
      case "$line" in
        '#'*) continue ;;
        *[![:space:]]*) ;;
        *) continue ;;
      esac
      path="${line%%:*}"
      line="${line#"$path"}"
      case "${line#:}" in
        *[![:space:]]*) ;;
        *)
          echo "test-shell: $not_executed line $number has no reason" >&2
          clean=0
          ;;
      esac
      if grep -qxF -- "$path" <<<"$listed"; then
        echo "test-shell: $not_executed lists $path twice" >&2
        clean=0
        continue
      fi
      listed="$listed
$path"
      entries=$((entries + 1))
      if ! grep -qxF -- "$path" "$log.scripts"; then
        echo "test-shell: $not_executed lists $path, which is no script in scope" >&2
        clean=0
      elif grep -qxF -- "$path" <<<"$ran"; then
        echo "test-shell: $not_executed lists $path, but a test runs it; remove the entry" >&2
        clean=0
      fi
    done <"$not_executed"
  fi

  # A skipped test runs nothing, so after one a script without a test cannot
  # be told from a script whose test was skipped.
  skipped="$(grep -cE '^ok [0-9]+ .* # skip( |$)' "$log")"
  while IFS= read -r script; do
    total=$((total + 1))
    if grep -qxF -- "$script" <<<"$ran"; then
      count=$((count + 1))
    elif grep -qxF -- "$script" <<<"$listed"; then
      :
    elif [ "$executed" = auto ] && [ "$skipped" -gt 0 ]; then
      echo "test-shell: note: $script is run by no test ($skipped tests were skipped, so this run cannot tell)" >&2
    else
      echo "test-shell: $script is run by no test and has no entry in $not_executed" >&2
      clean=0
    fi
  done <"$log.scripts"
  [ "$clean" -eq 1 ] || return 1

  # Not "if ! { ... } >file": Bash does not negate a failed redirection.
  { [ -z "$ran" ] || printf '%s\n' "$ran"; } >"$report_dir/executed.txt" || {
    echo "test-shell: could not write $report_dir/executed.txt" >&2
    return 1
  }
  echo "test-shell: $total scripts, $count run by a test, $entries listed in $not_executed" >&2
}

if [ "$executed" != off ]; then
  if [ "${BASH_VERSINFO[0]}" -lt 4 ] ||
    { [ "${BASH_VERSINFO[0]}" -eq 4 ] && [ "${BASH_VERSINFO[1]}" -lt 1 ]; }; then
    executed_skip "Bash ${BASH_VERSINFO[0]}.${BASH_VERSINFO[1]} is older than 4.1"
  elif [ -n "${TEST_SHELL_FILTER:-}${TEST_SHELL_NAME:-}" ]; then
    executed_skip 'TEST_SHELL_FILTER or TEST_SHELL_NAME selects part of the suite'
  # -z, because git quotes a name that is not ASCII, and the quoted name
  # would be no file. sort drops the copies an unmerged file has.
  elif ! scripts="$(git ls-files -z --cached --others --exclude-standard -- '*.sh' 2>/dev/null |
    tr '\0' '\n' | LC_ALL=C sort -u)"; then
    executed_skip "git ls-files failed in $ROOT"
  elif ! trace_dir="$(mktemp -d "${TMPDIR:-/tmp}/test-shell-trace.XXXXXX")"; then
    echo 'test-shell: could not create a temporary directory' >&2
    exit 1
  elif ! mkfifo "$trace_dir/log" 2>/dev/null; then
    executed_skip "mkfifo $trace_dir/log failed"
  fi
fi

# ---------------------------------------------------------------------------
# The run
# ---------------------------------------------------------------------------

[ "$executed" = off ] || start_trace

# bats reports a file that fails before its tests run on stderr only, so
# the list of failed tests reads both streams. Neither program inherits
# descriptor 9, so no test does.
"$bats" "$@" 2>"$log.err" 9>&- | tee "$log" 9>&-
status=${PIPESTATUS[0]}
cat "$log.err" >&2
[ "$executed" = off ] || stop_trace

if [ "$status" -ne 0 ]; then
  # The JUnit report makes bats time every test and append " # in <n> ms"
  # to its TAP line, which the list leaves out.
  failed="$(sed -n '/^not ok [0-9][0-9]* /{s///;s/ # in [0-9][0-9]* ms$//;p;}' "$log" "$log.err")"
  if [ -n "$failed" ]; then
    total="$(sed -n 's/^1\.\.\([0-9][0-9]*\)$/\1/p' "$log" "$log.err" | sed -n 1p)"
    count="$(printf '%s\n' "$failed" | wc -l | tr -d ' ')"
    {
      echo "test-shell: $count of $total tests failed:"
      printf '%s\n' "$failed" | sed 's/^/test-shell:   /'
    } >&2
  elif ! grep -Eq '^(not )?ok ' "$log" "$log.err" && [ -n "${TEST_SHELL_NAME:-}" ]; then
    # bats ends its own "Found no tests" message without a newline.
    printf '\ntest-shell: TEST_SHELL_NAME %s matches no test\n' "'$TEST_SHELL_NAME'" >&2
  else
    echo "test-shell: bats exited $status without a failed test" >&2
  fi
elif [ "$executed" != off ]; then
  # After a red run the set of scripts that ran is not complete.
  check_executed || status=1
fi

exit "$status"
