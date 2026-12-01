#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the helper files under tests/lib/bats/ that one family of tests
# loads:
#   - deploy_infra.bash: line_of prints the first line that holds a string,
#     also one that starts with a dash, and nothing for an absent string or
#     a missing file;
#   - pin_resolvers.bash: fixture writes its content and prints the path,
#     assert_fails makes its three checks;
#   - json.bash: json_field prints a value as JSON and fails on a missing
#     file;
#   - dump_diagnostics.bash: run_dump runs DUMP_SH with the restricted PATH,
#     an empty OPERATOR and the variables it is given, and fails before any
#     fake is declared;
#   - operator_chart.bash: make_chart writes the CRD file of its chart;
#   - renovate.bash: ls_remote_tag prints the refs of a tag, nothing for an
#     unknown one, and fails without output for a missing repository.
#
# Usage: bin/bats tests/unit/lib/bats_family_helpers.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/deploy_infra'
load '../../lib/bats/pin_resolvers'
load '../../lib/bats/json'
load '../../lib/bats/dump_diagnostics'
load '../../lib/bats/operator_chart'
load '../../lib/bats/renovate'

# A git hook exports these, in a linked worktree with an absolute GIT_DIR.
# They would point the git calls of the ls_remote_tag tests at the outer
# repository.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY

@test "line_of prints the first of two matching lines" {
  DEPLOY_INFRA_SH="$BATS_TEST_TMPDIR/deploy-infra.sh"
  printf 'one\ngate (x)\ntwo\ngate (x)\n--flag\n' >"$DEPLOY_INFRA_SH"

  run line_of 'gate (x)'
  assert_success
  assert_output 2
  run line_of '--flag'
  assert_success
  assert_output 5
}

@test "line_of prints nothing for an absent string or a missing file" {
  DEPLOY_INFRA_SH="$BATS_TEST_TMPDIR/deploy-infra.sh"
  printf 'one\n' >"$DEPLOY_INFRA_SH"

  run line_of 'two'
  assert_success
  assert_output ''

  DEPLOY_INFRA_SH="$BATS_TEST_TMPDIR/missing"
  run --separate-stderr line_of 'one'
  assert_success
  assert_output ''
}

@test "fixture writes its content under the test directory and prints the path" {
  run fixture pin.json '{"rev": "x"}'
  assert_success
  assert_output "$BATS_TEST_TMPDIR/pin.json"
  assert_equal "$(cat "$BATS_TEST_TMPDIR/pin.json")" '{"rev": "x"}'

  # An empty content is one newline.
  run fixture empty.json ''
  assert_output "$BATS_TEST_TMPDIR/empty.json"
  assert_equal "$(od -An -c "$BATS_TEST_TMPDIR/empty.json" | tr -s ' ')" ' \n'
}

@test "assert_fails makes three checks on RC, STDERR and STDOUT" {
  local ledger="$BATS_TEST_TMPDIR/ledger" file="tests/unit/lib/bats_family_helpers.bats"
  RC=1
  STDERR='::error::no pin'
  STDOUT=
  export TEST_SHELL_CHECK_LOG="$ledger"
  assert_fails "a missing pin" '::error::no pin'
  unset TEST_SHELL_CHECK_LOG

  assert_equal "$(cat "$ledger")" "$(printf "$file\t%s\n" "a missing pin exits 1" \
    "a missing pin prints the annotation" "a missing pin prints nothing on stdout")"
}

@test "assert_fails fails for status 0" {
  RC=0
  STDERR='::error::no pin'
  STDOUT=
  run assert_fails "a missing pin" '::error::no pin'
  assert_failure
  assert_output --partial "a missing pin exits 1"
}

@test "json_field prints a nested value as JSON" {
  require_tool python3
  printf '{"a": {"b": [null, 0.01]}}\n' >"$BATS_TEST_TMPDIR/file.json"

  run json_field "$BATS_TEST_TMPDIR/file.json" "d['a']['b']"
  assert_success
  assert_output '[null, 0.01]'
}

@test "json_field fails on a missing file and on a file without JSON" {
  require_tool python3
  run --separate-stderr json_field "$BATS_TEST_TMPDIR/missing.json" "d"
  assert_failure
  assert_output ''

  printf 'no JSON\n' >"$BATS_TEST_TMPDIR/file.json"
  run --separate-stderr json_field "$BATS_TEST_TMPDIR/file.json" "d"
  assert_failure
  assert_output ''
}

@test "run_dump runs DUMP_SH with the restricted PATH and its variables" {
  DUMP_SH="$BATS_TEST_TMPDIR/dump.sh"
  # shellcheck disable=SC2016 # expands when DUMP_SH runs
  printf '%s\n' 'echo "PATH=$PATH"' 'echo "OPERATOR=[$OPERATOR] KIND_CLUSTER=[${KIND_CLUSTER-unset}]"' \
    'kubectl get pods' 'echo "to stderr" >&2' 'exit 3' >"$DUMP_SH"
  stub_on kubectl '*' --out pod-a
  export OPERATOR=keystone
  # The CI workflow sets KIND_CLUSTER for every job, this one included.
  unset KIND_CLUSTER

  run run_dump KIND_CLUSTER=x
  assert_failure 3
  assert_output "PATH=$STUB_DIR/bin:/usr/bin:/bin
OPERATOR=[] KIND_CLUSTER=[x]
pod-a
to stderr"

  # A variable given to run_dump wins, and without one it stays unset.
  run run_dump OPERATOR=nova
  assert_failure 3
  assert_line "OPERATOR=[nova] KIND_CLUSTER=[unset]"
}

@test "run_dump fails before any fake is declared" {
  DUMP_SH="$BATS_TEST_TMPDIR/dump.sh"
  echo 'echo ran' >"$DUMP_SH"

  run run_dump
  assert_failure 1
  assert_output 'run_dump: declare the fakes first'

  # Reading the call log creates STUB_DIR, but no fake.
  stub_calls
  run run_dump
  assert_failure 1
  assert_output 'run_dump: declare the fakes first'
}

@test "make_chart creates the CRD file of its chart" {
  make_chart "$BATS_TEST_TMPDIR/chart"
  assert_equal "$(cat "$BATS_TEST_TMPDIR/chart/crds/dummy.yaml")" \
    "$(printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition')"
}

# make_tagged_repo
# Creates the repository $REPO with one commit, the lightweight tag v1.0.0 and
# the annotated tag v2.0.0, and sets COMMIT. The git configuration of the
# user and of the system stays out, also for ls_remote_tag.
make_tagged_repo() {
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  REPO="$BATS_TEST_TMPDIR/repo"
  git init -q --template= "$REPO"
  git -C "$REPO" -c user.name=test -c user.email=test@example.invalid \
    commit -q --allow-empty -m one
  git -C "$REPO" tag v1.0.0
  git -C "$REPO" -c user.name=test -c user.email=test@example.invalid \
    tag -a -m two v2.0.0
  COMMIT="$(git -C "$REPO" rev-parse HEAD)"
}

@test "ls_remote_tag prints the commit and the ref of a lightweight tag" {
  require_tool git
  make_tagged_repo

  run ls_remote_tag "$REPO" v1.0.0
  assert_success
  assert_output "$(printf '%s\trefs/tags/v1.0.0' "$COMMIT")"
}

@test "ls_remote_tag prints the peeled commit of an annotated tag" {
  require_tool git
  make_tagged_repo

  run ls_remote_tag "$REPO" 'v2.0.0^{}'
  assert_success
  assert_output "$(printf '%s\trefs/tags/v2.0.0^{}' "$COMMIT")"
}

@test "ls_remote_tag prints nothing and returns 0 for an unknown tag" {
  require_tool git
  make_tagged_repo

  run ls_remote_tag "$REPO" v3.0.0
  assert_success
  assert_output ''
}

@test "ls_remote_tag prints nothing and fails for a missing repository" {
  require_tool git
  run --separate-stderr ls_remote_tag "$BATS_TEST_TMPDIR/missing" v1.0.0
  assert_failure
  assert_output ''
  assert_equal "$stderr" ''
}
