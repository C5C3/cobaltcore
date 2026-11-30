# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# hack/test-shell-trace.bash: records which files Bash executes or sources
# during a run of hack/test-shell.sh, which exports it as BASH_ENV. Every
# non-interactive Bash sources BASH_ENV before its script. This file turns
# xtrace on there and sends the trace to TEST_SHELL_EXECUTED_LOG, the FIFO of
# the runner, through a descriptor of its own. stderr stays as it is. It
# opens the log by its path, so a worker that GNU parallel starts needs no
# inherited descriptor.
#
# The trace starts each command with a record of the file that holds it and
# the working directory:
#
#   +test-shell-executed|<source>|<directory>| <command>
#
# The first + repeats per nesting level, and <source> is empty for a command
# of bash -c.
#
# The programs of bats are left out, and so are the command fakes of
# tests/lib/bats/stubs.bash, $BATS_TEST_TMPDIR/stubs/bin/<command>. A fake is
# no script of the repository, and the fakes of one test file wrote 455 MB
# of trace. A Bash that a fake starts is traced. The program of bats that
# runs a test body, bats-exec-test, is traced when TEST_SHELL_TRACE_BODY is
# set, which trace_test_body of tests/lib/bats/common.bash does for one test
# file. xtrace writes each assertion of a body with its expanded arguments,
# which would slow down a run that traces every body.
#
# Environment:
#   TEST_SHELL_EXECUTED_LOG  the file that takes the trace; unset, empty or
#                            impossible to open, nothing is traced
#   TEST_SHELL_TRACE_BODY    set, bats-exec-test is traced too
#
# BASH_XTRACEFD needs Bash 4.1. This file parses under Bash 3.2 and does
# nothing there.

case "$0" in
  */bats-core/bats-exec-test) [ -n "${TEST_SHELL_TRACE_BODY:-}" ] || return 0 ;;
  */bats-core/* | */bin/bats | bats | */stubs/bin/*) return 0 ;;
esac
[ -n "${TEST_SHELL_EXECUTED_LOG:-}" ] || return 0
[ "${BASH_VERSINFO[0]}" -gt 4 ] ||
  { [ "${BASH_VERSINFO[0]}" -eq 4 ] && [ "${BASH_VERSINFO[1]}" -ge 1 ]; } || return 0
# Bash 3.2 does not know {name}>>, so eval keeps it out of the parse.
# shellcheck disable=SC2016 # eval expands the two variables
if eval 'exec {_test_shell_fd}>>"$TEST_SHELL_EXECUTED_LOG"' 2>/dev/null; then
  # shellcheck disable=SC2154 # the eval above sets it
  BASH_XTRACEFD=$_test_shell_fd
  # shellcheck disable=SC2016 # expanded per traced command
  PS4='+test-shell-executed|${BASH_SOURCE[0]:-}|${PWD}| '
  set -x
fi
