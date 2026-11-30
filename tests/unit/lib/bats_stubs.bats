#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/lib/bats/stubs.bash, the rule-driven command fakes: a rule
# answers with stdout, stderr and a status, the newest matching rule wins, a
# --times rule falls back to the older one once used up, --out '' prints
# nothing and --out-raw no newline, --out-file prints the file as it was at
# declaration, --exec sees the arguments and $STUB_DIR/state, an unmatched
# call exits 99 with its message, stub_calls lists every call and nothing
# for an unknown command, stub_script runs its body and logs the call,
# calls.log holds the calls to every fake in their order but those a
# --no-log rule or fake answered, stub_calls_matching prints its matching
# lines, stub_calls_clear empties the logs and keeps the rules, a fake
# answers with the environment cleared, with_stubs leaves the PATH of the
# test alone, stub_clock moves the clock of date on with each +%s call and
# passes every other call on, and every usage error has its message.
#
# Usage: bin/bats tests/unit/lib/bats_stubs.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

@test "a rule answers with stdout, stderr and its status" {
  stub_on kubectl 'get pods *' --out 'pod-a' --err 'warning: old' --rc 3

  run --separate-stderr with_stubs kubectl get pods -n chaos
  assert_failure 3
  assert_output 'pod-a'
  assert_equal "$stderr" 'warning: old'
}

@test "the newest matching rule wins and an older one answers what it does not match" {
  stub_on kubectl '*' --out 'default'
  stub_on kubectl 'get pods *' --out 'pods'

  run with_stubs kubectl get pods -n x
  assert_output 'pods'
  run with_stubs kubectl get nodes
  assert_output 'default'
}

@test "a --times rule answers its calls, then the older rule answers" {
  stub_on kubectl 'get events *' --out 'later'
  stub_on kubectl 'get events *' --out 'first' --times 2

  run with_stubs kubectl get events -A
  assert_output 'first'
  run with_stubs kubectl get events -A
  assert_output 'first'
  run with_stubs kubectl get events -A
  assert_output 'later'
}

@test "--out '' prints nothing and --out-raw prints no newline" {
  stub_on kubectl 'empty' --out ''
  stub_on kubectl 'raw' --out-raw 'no newline'
  stub_on kubectl 'lines' --out "$(printf 'one\ntwo')"

  with_stubs kubectl empty >"$BATS_TEST_TMPDIR/empty"
  assert_size_zero "$BATS_TEST_TMPDIR/empty"
  with_stubs kubectl raw >"$BATS_TEST_TMPDIR/raw"
  assert_equal "$(od -An -c "$BATS_TEST_TMPDIR/raw" | tr -s ' ')" ' n o n e w l i n e'
  run with_stubs kubectl lines
  assert_output "$(printf 'one\ntwo')"
}

@test "--out-file prints the file as it was at declaration" {
  printf 'first\n\n' >"$BATS_TEST_TMPDIR/answer"
  stub_on kubectl '*' --out-file "$BATS_TEST_TMPDIR/answer"
  echo changed >"$BATS_TEST_TMPDIR/answer"

  with_stubs kubectl get >"$BATS_TEST_TMPDIR/out"
  assert_equal "$(od -An -c "$BATS_TEST_TMPDIR/out" | tr -s ' ')" ' f i r s t \n \n'
}

@test "--exec sees the arguments and keeps state under STUB_DIR/state" {
  # shellcheck disable=SC2016
  stub_on kubectl 'get *' --exec '
    n=0
    [ ! -f "$STUB_DIR/state/n" ] || read -r n <"$STUB_DIR/state/n"
    n=$((n + 1))
    echo "$n" >"$STUB_DIR/state/n"
    echo "call $n: $2"
    [ "$n" -lt 2 ] || exit 7'

  run with_stubs kubectl get pods
  assert_success
  assert_output 'call 1: pods'
  run with_stubs kubectl get nodes
  assert_failure 7
  assert_output 'call 2: nodes'
}

@test "an unmatched call exits 99 with its message" {
  stub_on kubectl 'get pods'

  run --separate-stderr with_stubs kubectl delete pod x
  assert_failure 99
  assert_output ''
  assert_equal "$stderr" 'stub kubectl: no rule matches: delete pod x'
}

@test "stub_calls lists every call and nothing for an unknown command" {
  stub_on kubectl '*'
  with_stubs kubectl get pods -n "a b"
  with_stubs kubectl delete pod x

  run stub_calls kubectl
  assert_success
  assert_output "$(printf 'get pods -n a b\ndelete pod x')"
  run stub_calls helm
  assert_success
  assert_output ''
}

@test "stub_script runs its body with the arguments and logs the call" {
  stub_script docker <<'BODY'
echo "docker saw $# arguments: $*"
exit 4
BODY

  run with_stubs docker build -t x .
  assert_failure 4
  assert_output 'docker saw 4 arguments: build -t x .'
  run stub_calls docker
  assert_output 'build -t x .'
}

@test "stub_calls without an argument prints the calls to every fake in call order" {
  stub_on kubectl '*'
  stub_script docker <<'BODY'
exit 0
BODY
  with_stubs kubectl get pods
  with_stubs docker build -t "a b" .
  with_stubs kubectl
  run with_stubs kubectl get nodes

  run stub_calls
  assert_success
  # A call without arguments keeps the blank after its command, as the line
  # of echo "kubectl $*" does.
  assert_output "$(printf 'kubectl get pods\ndocker build -t a b .\nkubectl \nkubectl get nodes')"
  # The log of a command holds its arguments alone.
  assert_equal "$(stub_calls docker)" 'build -t a b .'
}

@test "stub_calls without an argument prints nothing before the first call" {
  run stub_calls
  assert_success
  assert_output ''

  stub_on kubectl '*'
  assert_file_exists "$STUB_DIR/calls.log"
  assert_size_zero "$STUB_DIR/calls.log"
  run stub_calls
  assert_success
  assert_output ''
}

@test "an unmatched call shows in calls.log, and a call is logged before its answer" {
  # shellcheck disable=SC2016
  stub_on kubectl 'get *' --exec 'cat "$STUB_DIR/calls.log"'

  run with_stubs kubectl delete pod x
  assert_failure 99
  run with_stubs kubectl get pods
  assert_output "$(printf 'kubectl delete pod x\nkubectl get pods')"
}

@test "a --no-log rule and a --no-log fake leave calls.log to their body" {
  # shellcheck disable=SC2016
  stub_on kubectl 'apply *' --no-log --exec 'echo "kubectl $* [kinds: $(cat)]" >>"$STUB_DIR/calls.log"'
  stub_on kubectl 'get *' --out pod-a --no-log
  stub_on kubectl 'delete *'
  # shellcheck disable=SC2016
  stub_script --no-log docker <<'BODY'
[ "$1" != load ] || echo "docker load <<< $(cat)" >>"$STUB_DIR/calls.log"
BODY

  with_stubs kubectl apply -f - <<<Pod
  run with_stubs kubectl get pods
  assert_output pod-a
  with_stubs docker load <<<image
  with_stubs docker tag a b
  with_stubs kubectl delete pod x

  run stub_calls
  assert_output "$(printf 'kubectl apply -f - [kinds: Pod]\ndocker load <<< image\nkubectl delete pod x')"
  # The log of the command itself holds every call.
  assert_equal "$(stub_calls kubectl)" "$(printf 'apply -f -\nget pods\ndelete pod x')"
  assert_equal "$(stub_calls docker)" "$(printf 'load\ntag a b')"
}

@test "--no-log takes no value and goes with every other option" {
  stub_on kubectl '*' --no-log --out first --times 1
  stub_on kubectl 'fail' --err 'went wrong' --rc 4 --no-log

  run with_stubs kubectl get
  assert_output first
  run with_stubs kubectl fail
  assert_failure 4
  assert_output 'went wrong'
  # The rule is used up, so the call goes unmatched and is logged.
  run with_stubs kubectl get
  assert_failure 99
  assert_equal "$(stub_calls)" 'kubectl get'
}

@test "stub_calls_matching prints the matching lines of calls.log" {
  stub_on kubectl '*'
  stub_on helm '*'
  with_stubs kubectl get pods
  with_stubs helm upgrade x
  with_stubs kubectl delete pod x

  run stub_calls_matching '^kubectl (delete|patch) '
  assert_success
  assert_output 'kubectl delete pod x'
  run stub_calls_matching '^kubectl '
  assert_output "$(printf 'kubectl get pods\nkubectl delete pod x')"
  # An expression that starts with a dash is no option of grep.
  with_stubs kubectl -n demo
  run stub_calls_matching '-n demo$'
  assert_output 'kubectl -n demo'

  run stub_calls_matching '^docker '
  assert_success
  assert_output ''
}

@test "stub_calls_matching prints nothing without a call and refuses a bad expression" {
  run stub_calls_matching '^kubectl '
  assert_success
  assert_output ''

  run stub_calls_matching
  assert_failure 1
  assert_output 'stub_calls_matching: usage: stub_calls_matching <extended regular expression>'

  run stub_calls_matching '('
  assert_failure 1
  assert_output "stub_calls_matching: '(' is not a valid extended regular expression"
}

@test "stub_calls_clear empties every log and keeps the rules" {
  stub_on kubectl '*' --out later
  stub_on kubectl '*' --out first --times 1
  stub_on helm '*'
  run with_stubs kubectl get
  assert_output first
  with_stubs helm list

  stub_calls_clear
  assert_equal "$(stub_calls)" ''
  assert_equal "$(stub_calls kubectl)" ''
  assert_equal "$(stub_calls helm)" ''
  assert_file_exists "$STUB_DIR/calls.log"

  # The --times rule stays used up, and the next call is logged again.
  run with_stubs kubectl get
  assert_output later
  assert_equal "$(stub_calls)" 'kubectl get'
}

@test "stub_calls_clear returns 0 before any fake" {
  run stub_calls_clear
  assert_success
  assert_output ''
}

@test "a fake answers when the script under test clears the environment" {
  stub_on kubectl '*' --out 'answered'
  # shellcheck disable=SC2016
  stub_on kubectl 'state' --exec 'echo "$STUB_DIR"'

  run env -i "$STUB_DIR/bin/kubectl" version
  assert_success
  assert_output 'answered'
  run env -i "$STUB_DIR/bin/kubectl" state
  assert_output "$STUB_DIR"
  assert_equal "$(stub_calls kubectl)" "$(printf 'version\nstate')"
}

@test "with_stubs puts the fakes first and leaves the PATH of the test alone" {
  local before="$PATH"
  stub_on git '*' --out 'fake git'

  # Outside run, so a with_stubs that changed PATH for good would show.
  assert_equal "$(with_stubs git status)" 'fake git'
  with_stubs git status >/dev/null
  assert_equal "$PATH" "$before"
  run git --version
  assert_output --partial 'git version'
}

@test "stub_on reports each usage error with its message and status 1" {
  run stub_on kubectl
  assert_failure 1
  assert_output 'stub_on: usage: stub_on <command> <pattern> [options]'

  run stub_on kubectl '*' --out
  assert_failure 1
  assert_output 'stub_on: usage: stub_on <command> <pattern> [options]'

  run stub_on kubectl '*' --verbose yes
  assert_failure 1
  assert_output 'stub_on: unknown option --verbose'

  run stub_on '' '*'
  assert_failure 1
  assert_output 'stub_on:  is not a command name'

  run stub_on bin/kubectl '*'
  assert_failure 1
  assert_output 'stub_on: bin/kubectl is not a command name'

  local rc
  for rc in 256 -1 x ''; do
    run stub_on kubectl '*' --rc "$rc"
    assert_failure 1
    assert_output 'stub_on: --rc needs an integer from 0 to 255'
  done

  local times
  for times in 0 -2 x ''; do
    run stub_on kubectl '*' --times "$times"
    assert_failure 1
    assert_output 'stub_on: --times needs a positive integer'
  done

  run stub_on kubectl '*' --exec 'true' --out x
  assert_failure 1
  assert_output 'stub_on: --exec takes no other answer option'

  local option
  for option in --out-raw --err --rc; do
    run stub_on kubectl '*' "$option" 1 --exec 'true'
    assert_failure 1
    assert_output 'stub_on: --exec takes no other answer option'
  done
  : >"$BATS_TEST_TMPDIR/answer"
  run stub_on kubectl '*' --exec 'true' --out-file "$BATS_TEST_TMPDIR/answer"
  assert_failure 1
  assert_output 'stub_on: --exec takes no other answer option'

  run stub_on kubectl '*' --out-file "$BATS_TEST_TMPDIR/missing"
  assert_failure 1
  assert_output "stub_on: $BATS_TEST_TMPDIR/missing does not exist"

  # None of the refused rules left a fake behind.
  assert_file_not_exists "$BATS_TEST_TMPDIR/stubs/bin/kubectl"
}

@test "--rc takes the whole range from 0 to 255" {
  stub_on kubectl 'zero' --rc 0
  stub_on kubectl 'top' --rc 255

  run with_stubs kubectl zero
  assert_success
  run with_stubs kubectl top
  assert_failure 255
}

@test "stub_script reports a missing name and an empty body" {
  run stub_script </dev/null
  assert_failure 1
  assert_output 'stub_script: usage: stub_script <command>, body on stdin'

  run stub_script docker </dev/null
  assert_failure 1
  assert_output 'stub_script: usage: stub_script <command>, body on stdin'

  run stub_script a/b <<<'true'
  assert_failure 1
  assert_output 'stub_script: a/b is not a command name'

  run stub_script --no-log <<<'true'
  assert_failure 1
  assert_output 'stub_script: usage: stub_script <command>, body on stdin'

  run stub_script --no-log docker </dev/null
  assert_failure 1
  assert_output 'stub_script: usage: stub_script <command>, body on stdin'
}

@test "stub_clock moves the clock on by its step with each +%s call" {
  stub_clock 25

  run with_stubs bash -c 'date +%s; date +%s; date +%s'
  assert_success
  assert_output "$(printf '1000000000\n1000000025\n1000000050')"
  run stub_calls date
  assert_output "$(printf '+%%s\n+%%s\n+%%s')"
}

@test "stub_clock starts at its second argument" {
  stub_clock 25 7

  run with_stubs bash -c 'date +%s; date +%s'
  assert_success
  assert_output "$(printf '7\n32')"
}

@test "stub_clock passes every other call to the real date and does not count it" {
  stub_clock 25

  run with_stubs date -u +%Y
  assert_success
  assert_output "$(date -u +%Y)"
  run with_stubs date -u +%s
  assert_success
  refute_output 1000000000
  run with_stubs date +%s
  assert_output 1000000000
  run stub_calls date
  assert_output "$(printf -- '-u +%%Y\n-u +%%s\n+%%s')"
}

@test "stub_clock without a step or with a value that is no number fails with its usage" {
  run stub_clock
  assert_failure 1
  assert_output 'stub_clock: usage: stub_clock <step> [<start>]'
  run stub_clock 5s
  assert_failure 1
  assert_output 'stub_clock: usage: stub_clock <step> [<start>]'
  run stub_clock 5 now
  assert_failure 1
  assert_output 'stub_clock: usage: stub_clock <step> [<start>]'
}
