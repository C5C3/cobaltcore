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
#     unknown one, and fails without output for a missing repository;
#   - kustomize_render.bash: render sets RENDERED to the objects of a build,
#     records a soft failure and returns 1 for an empty or a failed build,
#     and skips without kustomize; val and count_named read RENDERED, and
#     resource_entries reads the resources list of a kustomization;
#   - markdown.bash: headings, subsection, section and section_body print
#     the part of a page they name, nothing for a page without it, and
#     count_lines counts the lines equal to a line;
#   - doc_fixture.bash: rewrite changes a file in place and leaves it as it
#     was for a broken sed script.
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
load '../../lib/bats/kustomize_render'
load '../../lib/bats/markdown'
load '../../lib/bats/doc_fixture'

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
  RC=1
  STDERR='::error::no pin'
  STDOUT=
  run assert_fails "a missing pin" '::error::no pin'
  assert_success

  STDERR='::error::other'
  run assert_fails "a missing pin" '::error::no pin'
  assert_failure
  assert_output --partial "a missing pin prints the annotation"

  STDERR='::error::no pin'
  STDOUT=x
  run assert_fails "a missing pin" '::error::no pin'
  assert_failure
  assert_output --partial "a missing pin prints nothing on stdout"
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

# kustomization <dir> <resources line> — writes <dir>/kustomization.yaml with
# that resources line, and <dir>/cm.yaml, a ConfigMap one with data.key value.
kustomization() {
  mkdir -p "$1"
  printf '%s\n' "$2" >"$1/kustomization.yaml"
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: one\ndata:\n  key: value\n' >"$1/cm.yaml"
}

@test "render of a kustomization with one ConfigMap returns 0 and sets RENDERED to it" {
  require_tool kustomize yq
  local dir="$BATS_TEST_TMPDIR/one" rc=0
  kustomization "$dir" 'resources: [cm.yaml]'

  render "$dir" || rc=$?
  assert_eq "render returns 0" 0 "$rc"
  assert_eq "RENDERED is the ConfigMap" \
    "$(printf '%s\n' 'apiVersion: v1' 'data:' '  key: value' 'kind: ConfigMap' 'metadata:' '  name: one')" \
    "$RENDERED"
}

@test "val and count_named read the rendered objects" {
  require_tool kustomize yq
  local dir="$BATS_TEST_TMPDIR/one"
  kustomization "$dir" 'resources: [cm.yaml]'
  render "$dir"

  run val ConfigMap one .data.key
  assert_success
  assert_output value
  run val ConfigMap absent .data.key
  assert_success
  assert_output ''
  run count_named ConfigMap one
  assert_output 1
  run count_named ConfigMap absent
  assert_output 0
}

@test "resource_entries prints the resources list in order and stops at the next key" {
  local file="$BATS_TEST_TMPDIR/kustomization.yaml"
  printf '%s\n' 'resources:' '  - b.yaml' '  - a.yaml' 'patches:' '  - path: c.yaml' >"$file"

  run resource_entries "$file"
  assert_success
  assert_output "$(printf '%s\n' b.yaml a.yaml)"

  printf '%s\n' 'patches:' '  - path: c.yaml' >"$file"
  run resource_entries "$file"
  assert_success
  assert_output ''

  run --separate-stderr resource_entries "$BATS_TEST_TMPDIR/missing.yaml"
  assert_failure
  assert_output ''
  assert_contains "awk names the missing file" "$stderr" "$BATS_TEST_TMPDIR/missing.yaml"
}

@test "render of an empty kustomization returns 1 and records a soft failure" {
  require_tool kustomize yq
  local dir="$BATS_TEST_TMPDIR/empty"
  kustomization "$dir" 'resources: []'

  run render "$dir"
  assert_failure 1
  assert_file_contains_fixed "the soft failure names the empty build" \
    "$BATS_TEST_TMPDIR/soft-failures" "kustomize build $dir rendered no document"
  rm "$BATS_TEST_TMPDIR/soft-failures"
}

@test "render of a kustomization that names a missing file returns 1 and prints the error" {
  require_tool kustomize yq
  local dir="$BATS_TEST_TMPDIR/missing"
  kustomization "$dir" 'resources: [missing.yaml]'

  run render "$dir"
  assert_failure 1
  assert_contains "render prints the error of kustomize" "$output" "Error: accumulating resources"
  assert_contains "which names the missing file" "$output" "$dir/missing.yaml"
  assert_file_contains_fixed "the soft failure names the failed build" \
    "$BATS_TEST_TMPDIR/soft-failures" "kustomize build $dir failed (default LoadRestrictionsRootOnly)"
  rm "$BATS_TEST_TMPDIR/soft-failures"
}

@test "render skips without kustomize" {
  # bats' skip ends a subshell of run with status 0; this one says why.
  skip() { echo "skipped: $1"; exit 0; }
  without_tools() {
    local PATH="$BATS_TEST_TMPDIR/empty-path"
    render "$1"
  }
  mkdir "$BATS_TEST_TMPDIR/empty-path"

  run without_tools "$BATS_TEST_TMPDIR"
  assert_success
  assert_output 'skipped: kustomize is not installed'
}

# page <line>...
# Writes the lines to $BATS_TEST_TMPDIR/page.md and prints its path.
page() {
  printf '%s\n' "$@" >"$BATS_TEST_TMPDIR/page.md"
  echo "$BATS_TEST_TMPDIR/page.md"
}

@test "headings prints each heading outside fenced code with its line" {
  local file
  file="$(page '# A' '```' '# not a heading' '```' '## B' 'text' '### C')"

  run headings "$file"
  assert_success
  assert_output "$(printf '1:# A\n5:## B\n7:### C')"
}

@test "headings with a level prints only the headings of that level" {
  local file
  file="$(page '# A' '```' '## not a heading' '```' '## B' '### C')"

  run headings "$file" '##'
  assert_success
  assert_output '5:## B'
}

@test "subsection prints the lines below a heading up to the next heading, fenced code included" {
  local file
  file="$(page '# A' '## B' 'one' '```' '## x' '```' 'two' '### C' 'three')"

  run subsection "$file" '## B'
  assert_success
  assert_output "$(printf 'one\n```\n## x\n```\ntwo')"
}

@test "section runs past a deeper heading and stops at one of the same or a higher level" {
  local file
  file="$(page '## B' 'one' '### C' 'two' '## D' 'three')"
  run section "$file" '## B'
  assert_success
  assert_output "$(printf 'one\n### C\ntwo')"

  file="$(page '## B' 'one' '### C' 'two' '# E' 'three')"
  run section "$file" '## B'
  assert_success
  assert_output "$(printf 'one\n### C\ntwo')"
}

@test "section_body prints the lines between the heading and the next ## heading" {
  local file
  file="$(page '# A' '## B  ' 'one' '### C' 'two' '## D' 'three')"

  run section_body "$file" 'B'
  assert_success
  assert_output "$(printf 'one\n### C\ntwo')"
}

@test "count_lines counts the lines equal to a line once leading blanks are cut" {
  run count_lines "$(printf 'x\n  x\nxy\ny')" 'x'
  assert_success
  assert_output 2

  run count_lines "$(printf 'xy\ny')" 'x'
  assert_success
  assert_output 0
}

@test "each reader prints nothing with status 0 for a page without the heading and for an empty page" {
  local file empty
  file="$(page 'text' '## Other' 'more')"
  empty="$BATS_TEST_TMPDIR/empty.md"
  : >"$empty"

  local f
  for f in "$file" "$empty"; do
    run subsection "$f" '## B'
    assert_success
    assert_output ''
    run section "$f" '## B'
    assert_success
    assert_output ''
    run section_body "$f" 'B'
    assert_success
    assert_output ''
  done
  run headings "$file" '###'
  assert_success
  assert_output ''
  run headings "$empty"
  assert_success
  assert_output ''
}

@test "section_body prints nothing with status 0 for a file that does not exist" {
  run --separate-stderr section_body "$BATS_TEST_TMPDIR/missing.md" 'B'
  assert_success
  assert_output ''
  assert_eq "section_body prints nothing on stderr" '' "$stderr"
}

@test "headings, subsection and section fail with the message of awk for a missing file" {
  local missing="$BATS_TEST_TMPDIR/missing.md"

  run headings "$missing"
  assert_failure
  assert_contains "headings names the missing file" "$output" "$missing"
  run subsection "$missing" '## B'
  assert_failure
  assert_contains "subsection names the missing file" "$output" "$missing"
  run section "$missing" '## B'
  assert_failure
  assert_contains "section names the missing file" "$output" "$missing"
}

@test "rewrite changes a file in place and leaves no tmp file" {
  local file="$BATS_TEST_TMPDIR/fixture.txt"
  printf 'a\nab\n' >"$file"

  run rewrite "$file" 's/a/b/'
  assert_success
  assert_eq "the file holds the rewritten lines" "$(printf 'b\nbb')" "$(cat "$file")"
  assert_file_not_exists "$file.tmp"
}

@test "rewrite with a broken sed script returns non-zero and leaves the file as it was" {
  local file="$BATS_TEST_TMPDIR/fixture.txt"
  printf 'a\nab\n' >"$file"

  run rewrite "$file" 's/a'
  assert_failure
  assert_eq "the file holds its old lines" "$(printf 'a\nab')" "$(cat "$file")"
}
