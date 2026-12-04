---
title: Shell Unit Tests
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Shell Unit Tests

The shell unit tests under `tests/unit/` check the scripts, workflows and manifests of
the repository without a cluster. [bats-core](https://bats-core.readthedocs.io/en/stable/writing-tests.html)
runs them, `make test-shell` starts the run, and the CI job
[`test-shell`](../reference/ci-cd/ci-workflow.md#test-shell) runs it on every event.
This page describes the native form of a test: a bats file whose tests each run in a
process of their own and whose checks keep a description.

## Where a test lives

A test of `hack/foo.sh` or of a workflow sits in the directory of its area,
`tests/unit/<dir>/<name>.bats`, with `<dir>` one of `ci`, `deploy`, `docs`, `hack`,
`images`, `lab`, `load`, `renovate`, or `lib` for the tests of the helpers themselves.
`make test-shell` finds every `*.bats` under `tests/unit/` by itself, so a new file
needs no list. Shared code goes under `tests/lib/`; a `.sh` file under `tests/unit/`
fails the run unless its name ends in `_test.sh`.

`tests/unit/ci/` is the reference: its 70 tests were the first to move to the native
form. A directory not yet ported still holds scripts of the old form, `<name>_test.sh`
files that count their checks themselves. It keeps that form until its own port, and the
run executes both kinds side by side.

## A complete example

The file below tests a small wait loop. It runs as it is when saved as
`tests/unit/lib/example.bats`:

```bash
#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify a wait loop: it polls a Deployment until kubectl reports it ready,
# gives up after three polls, and names the namespace in every call.
#
# Usage: bin/bats tests/unit/lib/example.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

setup() {
  SCRIPT="$BATS_TEST_TMPDIR/wait-ready.sh"
  cat >"$SCRIPT" <<'EOF'
for i in 1 2 3; do
  ready="$(kubectl get deployment api -n "$1" -o jsonpath='{.status.readyReplicas}')"
  [ "$ready" = 1 ] && { echo "ready after $i polls"; exit 0; }
  sleep 1
done
echo "not ready" >&2
exit 1
EOF
  stub_on sleep '*'
  stub_on kubectl '*' --out 1
}

@test "the loop reports a ready Deployment on the first poll" {
  run with_stubs bash "$SCRIPT" demo
  assert_eq "the loop exits 0" 0 "$status"
  assert_eq "the loop says when it saw the Deployment ready" "ready after 1 polls" "$output"
}

@test "the loop polls again while the Deployment is not ready" {
  stub_on kubectl 'get deployment api *' --out '' --times 2
  run with_stubs bash "$SCRIPT" demo
  assert_eq "the loop exits 0" 0 "$status"
  assert_contains "the loop saw the Deployment ready on the third poll" "$output" "after 3 polls"
}

@test "the loop gives up after three polls" {
  stub_on kubectl 'get deployment api *' --out 0
  run --separate-stderr with_stubs bash "$SCRIPT" demo
  assert_nonzero_exit "the loop fails" "$status"
  assert_eq "the loop says why on stderr" "not ready" "$stderr"
}

@test "every kubectl call names the namespace" {
  local call
  run with_stubs bash "$SCRIPT" demo
  while IFS= read -r call; do
    soft assert_contains "the call '$call' names the namespace" "$call" "-n demo"
  done <<EOF
$(stub_calls kubectl)
EOF
}
```

The file starts with the bats shebang, the SPDX pair, a header comment that says what
it verifies and how to run it, and the `load` lines. `common` always comes first;
`stubs` follows when the file fakes a command. Code at file level is limited to
`load`, `source`, [`trace_test_body`](#every-script-runs-in-a-test), constants,
function definitions and `bats_test_function` loops:
bats evaluates it once to count the tests and once per test, so it must not create a
directory, set a trap or keep a counter.

Each `@test` is named by what it checks. The name shows on the `ok` or `not ok` line,
in the JUnit report, and is what `TEST_SHELL_NAME` selects. A test whose body is a loop
over values is registered once per value:

```bash
check_service() {
  assert_file_contains_fixed "$1 has a matrix entry" "$CI_YAML" "service: $1"
}
for service in nova cinder; do
  bats_test_function --description "the $service leg has a matrix entry" -- check_service "$service"
done
```

## Assertions

`tests/lib/bats/common.bash` loads [bats-support](https://github.com/bats-core/bats-support/tree/v0.3.0),
[bats-assert](https://github.com/bats-core/bats-assert/tree/v2.2.4) and
[bats-file](https://github.com/bats-core/bats-file/tree/v0.4.0) from the files below
their `src/`, and defines eleven assertions that take a description as their first
argument. A passed assertion prints
nothing. A failed one prints its description and the values it compared, each cut after
40 lines, and ends the test.

| Assertion | Arguments | Passes when |
| --- | --- | --- |
| `assert_eq` | description, expected, actual | the strings are equal |
| `assert_not_empty` | description, value | the value is not empty |
| `assert_contains` | description, haystack, needle | the haystack holds the needle as a fixed string |
| `assert_not_contains` | description, haystack, needle | the haystack does not hold the needle |
| `assert_starts_with` | description, actual, prefix | the value starts with the prefix |
| `assert_nonzero_exit` | description, status | the status is not 0 |
| `assert_gte` | description, actual, minimum | actual is an integer of at least the minimum |
| `assert_before` | description, earlier, later | both are set, and earlier is an integer smaller than later |
| `assert_file_contains_fixed` | description, file, string | `grep -qF --` finds the string |
| `assert_file_matches` | description, file, expression | `grep -q` finds the basic regular expression |
| `assert_file_not_matches` | description, file, expression | `grep -q` does not find it |

The three file assertions fail on a file that does not exist. bats-file defines
`assert_file_contains` and `assert_file_not_contains` with the arguments file and
expression, which is why the two regular-expression assertions here carry other names.
The assertions of bats-assert, such as `assert_output` and `assert_line`, fit checks on
the result of `run`.

A check that none of the assertions covers keeps its condition and reports both
outcomes:

```bash
if grep -qE '^    if:' <<<"$block"; then
  grep -E '^    if:' <<<"$block"
  fail "test-shell carries no job-level if:"
else
  check_passed "test-shell carries no job-level if:"
fi
```

`check_passed` records the passed check in the ledger that the parity tool reads (see
[Porting an old script](#porting-an-old-script)). Every assertion of `common.bash`
records its own.

## A command that fails on purpose

A test runs with errexit, so a command whose failure is the point runs through `run`.
`run` keeps the status in `$status` and the output in `$output`; with
`run --separate-stderr`, stderr goes to `$stderr`:

```bash
run --separate-stderr bash "$PROJECT_ROOT/hack/test-shell-parity.sh" no-such-ref
assert_eq "the tool exits 1" 1 "$status"
assert_eq "the tool names the ref" "test-shell-parity: no-such-ref is not a commit" "$stderr"
```

Errexit does not apply inside `$( )`, in the condition of an `if`, or before `||`. A
command there may fail without ending the test, so a test that needs its status takes
it with `run`. bats strips the leading and trailing blanks of `$stderr`, so a check on
the exact text of stderr reads it from a file the command wrote it to.

## Checks over a list

A failed assertion ends its test, so a loop would report only its first bad item.
`soft` in front of a check records a failure and goes on; the default `teardown` then
fails the test with every recorded failure:

```bash
for file in "$PROJECT_ROOT"/.github/workflows/*.yaml; do
  soft assert_file_not_matches "$file pins no action by tag" "$file" 'uses: .*@v[0-9]'
done
```

`soft` runs its command in a subshell, so a check under it cannot set a variable of the
test. A file that defines a `teardown` of its own calls `common_teardown` in it.

## Faking a command

`tests/lib/bats/stubs.bash` fakes a command by rules. `stub_on <command> <pattern>`
adds a rule, where the pattern is a shell pattern matched against the arguments of a
call joined by single spaces. A call takes the newest matching rule, so the defaults of
`setup` lose against a rule a test declares, and a call that no rule matches exits 99
with `stub <command>: no rule matches: <arguments>` on stderr.

| Option | Answer |
| --- | --- |
| `--out <text>` | prints the text and a newline, nothing for an empty text |
| `--out-raw <text>` | prints the text as it is |
| `--out-file <file>` | prints a copy of the file, taken when the rule is declared |
| `--err <text>` | prints the text and a newline to stderr |
| `--rc <n>` | exits with status n, 0 by default |
| `--times <n>` | answers n calls, then the older rules answer again |
| `--exec <body>` | sources the body with the arguments of the call as `"$@"`; no other answer option goes with it |
| `--no-log` | takes no value; writes no line to `calls.log` (see below) for the calls this rule answers |

A sequence is a lasting rule followed by a `--times` rule. Here the first read of the
events answers with an empty list and every later one with an event:

```bash
stub_on kubectl '*'
stub_on kubectl 'get events *' --out-file "$BATS_TEST_TMPDIR/one-event.json"
stub_on kubectl 'get events *' --out '{"items":[]}' --times 1
run with_stubs bash "$SCRIPT"
assert_eq "the script read the events twice" 2 "$(stub_calls kubectl | grep -c '^get events')"
```

The fakes live in `$STUB_DIR/bin`, with `STUB_DIR` set to `$BATS_TEST_TMPDIR/stubs`.
`with_stubs <command>` runs a command with that directory first on `PATH`, and leaves
the `PATH` of the test as it was. A command that must not find the tools of the host
runs with a restricted `PATH` that names `$STUB_DIR/bin`:

```bash
run env PATH="$STUB_DIR/bin:/usr/bin:/bin" bash "$SCRIPT"
```

An `--exec` body keeps what it needs between calls under `$STUB_DIR/state`. A fake whose
logic fits no rule keeps a body of its own:

```bash
stub_script docker <<'BODY'
case "$1" in
  image) echo '[{"Id":"sha256:0"}]' ;;
  *) exit 1 ;;
esac
BODY
```

Every call is logged twice. The log of its command holds the arguments alone.
`$STUB_DIR/calls.log` holds the calls to all fakes in the order they were made, each as
the command and its arguments, so a test can check that one command ran before another:

| Helper | Prints or does |
| --- | --- |
| `stub_calls <command>` | prints the arguments of each call to the command |
| `stub_calls` | prints `calls.log` |
| `stub_calls_matching <expression>` | prints the lines of `calls.log` that match the extended regular expression, nothing when none does |
| `stub_calls_clear` | empties all logs between two cases of one test; the rules stay, and a used-up `--times` rule stays used up |

A fake that logs a line in a format of its own is declared with `--no-log`, and its body
appends that line to `"$STUB_DIR/calls.log"`. `stub_script` takes the option before the
name:

```bash
stub_script --no-log docker <<'BODY'
echo "docker load <<< $(cat)" >>"$STUB_DIR/calls.log"
BODY
```

A wait loop that compares `date +%s` with a deadline needs a clock that moves.
`stub_clock <step> [<start>]` fakes `date`: each `+%s` call answers `<start>`, by
default 1000000000, plus `<step>` for each `+%s` call before it. Every other call goes
to the real `date`. With a `sleep` fake, the loop below gives up after its second poll:

```bash
stub_on sleep '*'
stub_clock 25
run with_stubs bash -c 'end=$(( $(date +%s) + 40 )); while [ "$(date +%s)" -lt "$end" ]; do sleep 5; done'
```

The number of `+%s` calls is kept in `$STUB_DIR/state/clock`, and `stub_calls date`
lists every call.

## Helpers of one family

Tests of related scripts share helpers that no other test needs. Each such family has a
file of its own under `tests/lib/bats/`, which its tests load after `common` and `stubs`:

```bash
load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/dump_diagnostics'
```

| File | Functions | Reads |
| --- | --- | --- |
| `deploy_infra.bash` | `line_of <string>` prints the number of the first line of `hack/deploy-infra.sh` that holds the string | `DEPLOY_INFRA_SH` |
| `pin_resolvers.bash` | `fixture <name> <content>` writes a file and prints its path; `assert_fails <description> <message>` checks that a pin resolver exited 1 with the message on stderr and an empty stdout | `RC`, `STDERR`, `STDOUT` |
| `json.bash` | `json_field <file> <expression>` prints a value of a JSON file through `python3` | nothing |
| `dump_diagnostics.bash` | `run_dump [<VAR=value>...]` runs `hack/ci-dump-diagnostics.sh` with the declared fakes and a restricted `PATH` | `DUMP_SH`, `STUB_DIR` |
| `operator_chart.bash` | `make_chart <dir>` creates a chart that holds one CRD file | nothing |
| `renovate.bash` | `ls_remote_tag <repository> <tag>` prints the refs that `git ls-remote` finds for a tag | nothing |
| `kustomize_render.bash` | `render <dir>` writes `kustomize build <dir>` to `RENDERED`, skips without kustomize or yq, and records a soft failure for a failed or empty build; `val <kind> <name> <expression>` and `count_named <kind> <name>` read an object of `RENDERED`; `resource_entries <file>` prints the `resources:` entries of a kustomization; `have <tool>` | `RENDERED` |
| `markdown.bash` | `headings <file> [<level>]` prints `<line>:<text>` for each heading outside fenced code, or for the headings of one level such as `##`; `subsection <file> <heading>` prints the lines below the heading up to the next heading of any level outside fenced code; `section <file> <heading>` prints the lines below the heading up to the next heading of the same or a higher level; `section_body <file> <heading>` prints the lines between `## <heading>` and the next `## `, and nothing for a file that does not exist; `count_lines <text> <line>` prints how many lines of the text equal the line once leading blanks are cut | nothing |
| `doc_fixture.bash` | `rewrite <file> <sed-script>` applies a sed script to a file in place | nothing |

A helper joins one of these files, or a new one, when three or more test files need it
with the same body. A helper that two files share, or one whose body differs, stays in
its test file. A helper that no single family owns goes into `common.bash` or
`stubs.bash`. Each file names its callers in its header, and
`tests/unit/lib/bats_family_helpers.bats` tests all nine.

## Fixtures

A fixture that a test changes is built in `setup` under `$BATS_TEST_TMPDIR`, which bats
creates for each test and removes after it. A fixture that is slow to build and that no
test changes is built once in `setup_file` under `$BATS_FILE_TMPDIR`, with its variables
exported so that every test sees them. A test writes nowhere else and takes nothing from
a test before it.

`make test-shell` runs several files side by side, and the tests of one file one after
the other. `bin/bats --jobs` also runs the tests of one file side by side, so each test
still keeps its state to itself. A file whose tests cannot share a run sets
`BATS_NO_PARALLELIZE_WITHIN_FILE=true` in `setup_file` and says why in a comment.

## Skipping with a reason

A test that needs a tool the machine lacks skips and says why:

```bash
setup() {
  require_tool shellcheck jq
}
```

`require_tool` skips for the first tool that `command -v` does not find, and
`require_mikefarah_yq` skips unless `yq` is the mikefarah one. `skip "<reason>"` covers
any other case. bats prints the reason on the `ok` line, and a skip does not fail the
run.

## Running one file and one test

| Command | Runs |
| --- | --- |
| `bin/bats tests/unit/ci/test_shell_event_guard.bats` | one file, without the runner; `make install-bats` puts `bin/bats` in place |
| `make test-shell TEST_SHELL_FILTER=ci/test_shell_event_guard` | the files and old scripts whose path matches the extended regular expression |
| `make test-shell TEST_SHELL_NAME='on.push still covers'` | the native tests whose name matches; old scripts have no test names and do not run |
| `bin/bats --filter 'covers' tests/unit/ci/test_shell_event_guard.bats` | the matching tests of one file |

The variables of `make test-shell` and its JUnit report are described with the
[`test-shell`](../reference/ci-cd/ci-workflow.md#test-shell) job.

## Pipes under pipefail

bats runs a test with `errexit` but without `pipefail`, so a pipeline returns the
status of its last command only. A test file whose code needs the status of every
command in a pipe, such as a `yq` that fails in front of a pipe, sets pipefail as the
first line of `setup()` and says why in a comment:

```bash
# Without pipefail a yq that fails in front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}
```

Under pipefail no pipe ends in a reader that stops early: `head`, `grep` with `-q` or
`-m`, a `sed` script that runs `q`, or an `awk` program that runs `exit` outside its
`END` rules. Such a reader leaves its writer writing into a pipe nobody reads. The
writer dies of SIGPIPE with status 141, or reports a write error where the signal is
ignored, and the pipeline fails although the reader found what it looked for. Whether
that happens depends on timing, so the test fails at random: an `awk` that ran `exit`
behind a `printf` failed 2 of 3,000 runs. The reader reads its input to the end
instead:

| The pipe | Becomes |
| --- | --- |
| The writer is `printf '%s\n' "<expansion>"` or `echo "<expansion>"` | The reader alone, fed by a here-string, which ends in a newline as `printf '%s\n'` does: `head -n 1 <<<"$v"`, `grep -qx -- "$n" <<<"$v"`, `awk '...' <<<"$v"` |
| Any other writer into `head -n N`, `head -nN` or `head -N` | `sed -n '1,Np'` (`sed -n 1p` for one line) |
| Into `grep` whose flags hold `q` | The same `grep` without `q`, its output to `/dev/null` |
| Into `grep -m N` or `grep -mN` | The same `grep` without `-m`, followed by `\| sed -n '1,Np'` |
| Into `awk` with `exit` outside `END` | The rule sets `done = 1` and runs `next` in place of `exit`, and the program's first rule is `done { next }`; the `END` rules stay |

A writer that never ends, such as `tr -dc 'A-Za-z0-9' </dev/urandom`, leaves nothing to
read to the end. Only such a pipe keeps its reader that stops early, and the comment
line `# early-exit reader: <reason>` directly above its statement names the reason:

```bash
# early-exit reader: the writer never ends
password="$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom 2>/dev/null | head -c 32)" || true
```

The test `no tracked shell file under pipefail ends a pipe in a reader that stops early`
in `tests/unit/ci/grep_q_here_string_guard.bats` enforces the rule. It reads every
tracked `*.sh`, `*.bash` and `*.bats` file that turns pipefail on with `set`, every
`*.bash` file and every file below a `lib/` directory, which a script under pipefail
sources, and fails with the path, line and text of each reader that stops early. A
statement below the marker is spared. The same file rejects the `printf` or `echo` of a
variable into `grep -q` in every tracked file.

## Every script runs in a test

A full `make test-shell` fails when a shell script is neither run by a test nor listed
in `tests/unit/not-executed.txt`. This covers every `*.sh` file that git tracks or would
add, so also a new one that is not committed yet. The test code under `tests/unit/`,
`tests/lib/`, `tests/container-images/` and `tests/scripts/` is left out.

The run supplies the proof. `hack/test-shell.sh` exports `hack/test-shell-trace.bash` as
`BASH_ENV`, so every Bash that a test starts records the files it executes or sources.
Reading a script as text does not count. A script counts as run in three ways:

| Way | Example |
| --- | --- |
| A test starts it with Bash | `run bash "$PROJECT_ROOT/hack/foo.sh"` |
| A traced script or `bash -c` sources it | `run bash -c "set -euo pipefail; . '$LIB'; wait_ready"` |
| A test runs an unchanged copy at its repository-relative path below another directory | `bash "$BATS_TEST_TMPDIR/hack/foo.sh"` |

A library that only defines functions counts once one of them runs. Source it by its
absolute path: the trace resolves a relative one against the working directory at the
time a function runs, and a `cd` in between leads it astray. A fake that a test puts at
the repository-relative path of a script counts like a copy of it, so it must not be the
only thing that covers the script.

Two helpers cover what the trace does not see by itself:

- `trace_test_body` traces the test process, which is left out otherwise. A file whose
  tests `source` the script under test calls it at file level, directly after its `load`
  lines. Tracing every test body would slow down the whole suite.
- `mark_executed <repository-relative path>` records a script that the trace cannot see:
  one run with `sh`, or a rewritten copy at another path. Call it directly after the run.
  It fails the test when the repository has no such file. Never call it for a script
  that the test only reads.

A test that starts its script under `env -i` passes both variables on, with
`BASH_ENV="${BASH_ENV:-}" TEST_SHELL_EXECUTED_LOG="${TEST_SHELL_EXECUTED_LOG:-}"`. A test
that starts `hack/test-shell.sh` itself sets `TEST_SHELL_EXECUTED`, usually to `off`.

### The list of scripts without a test

`tests/unit/not-executed.txt` holds one script per line, as
`<repository-relative path>: <reason>`, beside blank lines and comment lines that start
with `#`. A reviewer reads the reason, for example a Go test that runs the script.
Remove the entry once a test runs the script, or the run fails.

### What the run reports

The check runs after a green run. Without a finding, it writes the scripts that ran,
sorted, to `executed.txt` beside `report.xml`, in `_output/test-shell/` by default, and
prints its counts on stderr:

```text
test-shell: <n> scripts, <m> run by a test, <k> listed in tests/unit/not-executed.txt
```

Each of the lines below fails the run:

| Line on stderr, after `test-shell: ` | What to do |
| --- | --- |
| `<script> is run by no test and has no entry in tests/unit/not-executed.txt` | Write a test that runs it. If no unit test can, list it with the reason. |
| `tests/unit/not-executed.txt lists <script>, but a test runs it; remove the entry` | Remove the entry. |
| `tests/unit/not-executed.txt lists <path>, which is no script in scope` | Correct or remove the entry. |
| `tests/unit/not-executed.txt line <n> has no reason` | Add the reason. |
| `tests/unit/not-executed.txt lists <script> twice` | Remove one entry. |
| `tests/unit/not-executed.txt is missing` | Restore the file. It can be empty. |
| `the trace recorded nothing, so no script counts as run` | The hook did not load. Check that `hack/test-shell-trace.bash` exists. |
| `the trace reader failed, so no script counts as run` | The process that reads the trace died or stalled. Run the suite again. |

A skipped test runs nothing. With `auto` and at least one skipped test, the first line
becomes a note that does not fail the run:

```text
test-shell: note: <script> is run by no test (<n> tests were skipped, so this run cannot tell)
```

`TEST_SHELL_EXECUTED` sets how strict the check is:

| Value | Effect |
| --- | --- |
| `auto` (the default) | Runs the check. When it cannot run, the run goes on and says on stderr why. A script without a test is only a note when tests were skipped. |
| `require` | Fails the run before any test when the check cannot run. Every line above counts, also after a skip. CI sets this value. |
| `off` | Leaves the check out. |

The check cannot run under a Bash older than 4.1, with `TEST_SHELL_FILTER` or
`TEST_SHELL_NAME` set, where `git ls-files` fails, or where `mkfifo` cannot create the
trace.

## Bash 3.2

A test runs under the Bash that macOS ships, 3.2, as do the helpers. That rules out
`mapfile` and `readarray`, `declare -A`, the case conversions `${x,,}` and `${x^^}`,
`|&`, `&>>` and `coproc`. A list goes through a `while IFS= read -r` loop over a
here-document instead of `mapfile`. `tests/unit/lib/native_form.bats` fails on each of
these constructs, and a quick check of one file runs in a container:

```bash
docker run --rm -v "$PWD:$PWD" -w "$PWD" bash:3.2 bash -n tests/lib/bats/common.bash
```

## Porting an old script

A port moves `tests/unit/<dir>/<name>_test.sh` to `tests/unit/<dir>/<name>.bats` with
`git mv`, so its history follows, and changes every reference to the old name in the
same change. It keeps every check, with its helper, its description and its arguments:

1. The header comment stays, with the `Usage:` line reading
   `bin/bats tests/unit/<dir>/<name>.bats`. The `PASS`, `FAIL` and `SKIP` counters, the
   source line of the old assertion file and the closing `Results:` block go. A shared
   library such as `tests/lib/ci_yaml.sh` is sourced as
   `source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"`.
2. Each `test_*` function becomes one `@test`, in the order of the calls at the end of
   the script. Its name is the text of its leading `echo "Test: ..."`, else the
   function name without `test_` and with spaces for underscores. A name holds no
   variable: a constant is written out and a `$` is escaped. An `echo "Test: ..."` in a
   loop or in a helper stays an `echo`. When git would no longer see the port as a
   rename with `@test` blocks (below 50 percent similarity), the functions stay and
   each is registered with `bats_test_function --description "<name>" -- <function>`,
   in the same order, with a comment that says why.
3. A function called with arguments from a loop is registered once per value with
   `bats_test_function`.
4. `mktemp -d` at file level and its `trap ... EXIT` go; the fixture moves into `setup`
   or `setup_file`, and what an earlier function left behind moves into `setup`.
5. `assert_file_contains` becomes `assert_file_matches`, and `assert_file_not_contains`
   becomes `assert_file_not_matches`. A check written by hand keeps its condition: the
   failing branch prints its details and calls `fail "<description>"`, the passing
   branch calls `check_passed` with the description of the `PASS:` line. An assertion
   function the script defines for itself is converted the same way.
6. `out="$(cmd 2>&1)"; rc=$?` becomes `run cmd`, and a helper that set `RUN_OUT` and
   `RUN_RC` calls `run`. A check in a loop that names one item per round gets `soft`.
7. A skip for a missing tool becomes `require_tool` or `skip "<reason>"` at the same
   place, in `setup` when the whole script skipped. A `SKIP` that marks an item a check
   does not apply to becomes a `continue`.
8. A command whose failure the old script ignored keeps that through an explicit
   `|| true`, and the pull request lists each such site. A port changes no script under
   test.
9. A kubectl fake becomes rules: each `case` branch a `stub_on kubectl '<pattern>'`, the
   defaults of a reset function rules in `setup`, a first answer that differs from the
   later ones a `--times` rule, an answer that depends on the arguments or on an earlier
   call an `--exec` body, the closing `exit 0` a `stub_on kubectl '*'` declared first.
   Other fakes keep their body through `stub_script`, and a fake that only exits 0
   becomes `stub_on <command> '*'`.

`hack/test-shell-parity.sh` shows that the port kept every check. It runs the old
scripts in a worktree of the base commit, runs the native files with the check ledger
on, and compares the descriptions per file:

```bash
hack/test-shell-parity.sh origin/main tests/unit/ci
```

It prints `ok <file>: <n> checks` per equal file, and `MISMATCH` with a `- ` line per
check only the old script has and a `+ ` line per check only the native file has. The
pull request of a port quotes its last line, such as
`test-shell-parity: 70 files, 8357 checks, 0 mismatched`, and each of its `note:` lines.
