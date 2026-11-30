#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the check-go-workspace-deps audit on a staged Go workspace.
#
# The audit cds to the directory four levels above itself, so each case runs a
# copy of it in a temporary tree. The tree holds a go.work and two modules,
# internal/common and operators/keystone, which agree on everything the audit
# compares. A case changes one file or one answer of git and asserts the exit
# status, every [FAIL] line and the summary that counts them.
#
# git is a fake that answers the two calls of W5: go.work.sum is not tracked,
# and .gitignore covers it. The tests need no other tool and no Go. They leave
# out the version table at the end of the output, and the files the audit
# cannot read, such as a go.mod without a go line, which end it without a
# message of its own.
#
# Usage: bin/bats tests/unit/ci/check_go_workspace_deps_audit.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SKILL_DIR=".claude/skills/check-go-workspace-deps/scripts"
AUDIT="$SKILL_DIR/audit-go-workspace-deps.sh"

# setup: the aligned workspace. Both modules require one module of the audit's
# fixed list (k8s.io/api) and one outside it (gomega) directly, and a third
# (sigs.k8s.io/json) as // indirect. operators/keystone alone requires
# google/uuid, which is therefore not shared.
setup() {
  local dir
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/$SKILL_DIR"
  cp "$PROJECT_ROOT/$AUDIT" "$TREE/$AUDIT"
  printf 'go 1.27.4\n\nuse (\n\t./internal/common\n\t./operators/keystone\n)\n' >"$TREE/go.work"
  for dir in internal/common operators/keystone; do
    mkdir -p "$TREE/$dir"
    cat >"$TREE/$dir/go.mod" <<EOF
module example.com/$dir

go 1.27.4

require (
	github.com/onsi/gomega v1.44.0
	k8s.io/api v0.37.1
)

require sigs.k8s.io/json v0.1.0 // indirect
EOF
  done
  printf '\nrequire github.com/google/uuid v1.6.0\n' >>"$TREE/operators/keystone/go.mod"
  stub_on git 'ls-files --error-unmatch go.work.sum' --rc 1
  stub_on git 'check-ignore -q go.work.sum'
}

# rewrite <file> <sed-script>: apply a sed script to a file of the tree in
# place (BSD and GNU sed).
rewrite() {
  sed "$2" "$TREE/$1" >"$BATS_TEST_TMPDIR/rewritten" && mv "$BATS_TEST_TMPDIR/rewritten" "$TREE/$1"
}

# run_audit: run the staged audit with the git fake. TMPDIR keeps its
# temporary file inside the directory of the test.
run_audit() {
  run with_stubs env LC_ALL=C TMPDIR="$BATS_TEST_TMPDIR" bash "$TREE/$AUDIT"
}

# assert_clean: the audit exited 0, its last line says so, and it printed no
# [FAIL] line.
assert_clean() {
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the summary is the last line" "[PASS] no workspace-dep findings" "${lines[${#lines[@]} - 1]}"
  assert_not_contains "no [FAIL] line" "$output" "[FAIL]"
}

# assert_findings <finding>...: the audit exited 1, and its [FAIL] lines are
# the findings in this order and the summary with their number.
assert_findings() {
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the [FAIL] lines are the findings and their count" \
    "$(printf '[FAIL] %s\n' "$@" "$# workspace-dep finding(s)")" \
    "$(grep '^\[FAIL\]' <<<"$output")"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "an aligned workspace passes every check and exits 0" {
  run_audit
  assert_clean
  assert_line "[PASS] go.work member ./internal/common/ has go.mod"
  assert_line "[PASS] go.work member ./operators/keystone/ has go.mod"
  assert_line "[PASS] fs module internal/common is in go.work"
  assert_line "[PASS] fs module operators/keystone is in go.work"
  assert_line "[PASS] operators/keystone/go.mod go directive: 1.27.4"
  assert_line "[PASS] k8s.io/api: consistent across modules (v0.37.1)"
  assert_line "[PASS] checked 1 further direct requirement(s) shared by two or more modules"
  assert_line "[PASS] go.work.sum not tracked by git"
  assert_line "[PASS] go.work.sum ignored by .gitignore"
  assert_eq "git is asked about go.work.sum and nothing else" \
    "ls-files --error-unmatch go.work.sum"$'\n'"check-ignore -q go.work.sum" "$(stub_calls git)"
}

@test "a repository without go.work is one [FAIL] and exit 1" {
  rm "$TREE/go.work"
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it stops after the missing file" "[FAIL] missing go.work at repo root" "$output"
}

@test "W1 names a go.work member that has no go.mod and one that does not exist" {
  mkdir "$TREE/operators/empty"
  printf 'go 1.27.4\n\nuse (\n\t./internal/common\n\t./operators/empty\n\t./operators/gone\n\t./operators/keystone\n)\n' \
    >"$TREE/go.work"
  run_audit
  assert_findings "go.work member ./operators/empty/ missing or has no go.mod" \
    "go.work member ./operators/gone/ missing or has no go.mod"
  assert_line "[PASS] go.work member ./operators/keystone/ has go.mod"
}

@test "W1 fails on a go.work without a use block, and W2 then names every module" {
  printf 'go 1.27.4\n' >"$TREE/go.work"
  run_audit
  assert_findings "could not parse go.work use(…) block" \
    "fs module internal/common has go.mod but is not listed in go.work — workspace ignores it" \
    "fs module operators/keystone has go.mod but is not listed in go.work — workspace ignores it"
}

# go.work lists operators/keystone, whose path starts with the one of the
# module, so only the whole path tells them apart.
@test "W2 names a module that go.work does not list" {
  mkdir "$TREE/operators/key"
  cp "$TREE/operators/keystone/go.mod" "$TREE/operators/key/go.mod"
  run_audit
  assert_findings "fs module operators/key has go.mod but is not listed in go.work — workspace ignores it"
}

@test "W3 names a module whose go directive differs from the one of go.work" {
  rewrite operators/keystone/go.mod 's/^go 1.27.4$/go 1.26.6/'
  run_audit
  assert_findings "operators/keystone/go.mod go directive: 1.26.6 (workspace: 1.27.4)"
  assert_line "[PASS] internal/common/go.mod go directive: 1.27.4"
}

@test "W3b passes when nothing declares a toolchain" {
  run_audit
  assert_clean
  assert_line "[PASS] no toolchain directive declared — the go directive alone selects the toolchain"
}

@test "W3b passes when go.work and a module declare the same toolchain" {
  printf 'toolchain go1.27.4\n' >>"$TREE/go.work"
  printf 'toolchain go1.27.4\n' >>"$TREE/operators/keystone/go.mod"
  run_audit
  assert_clean
  assert_line "[INFO] go.work toolchain go1.27.4"
  assert_line "[INFO] operators/keystone/go.mod toolchain go1.27.4"
  assert_line "[PASS] toolchain directive identical wherever declared"
}

@test "W3b fails when go.work and a module declare different toolchains" {
  printf 'toolchain go1.27.4\n' >>"$TREE/go.work"
  printf 'toolchain go1.27.3\n' >>"$TREE/operators/keystone/go.mod"
  run_audit
  assert_findings \
    "toolchain directives disagree — align them (or drop them and let the go directive decide)"
}

# The lagging pin is // indirect: only the fixed list compares those.
@test "W4 names the holders of a module of the fixed list at divergent versions" {
  rewrite operators/keystone/go.mod 's|k8s.io/api v0.37.1|k8s.io/api v0.36.0 // indirect|'
  run_audit
  assert_findings "k8s.io/api: divergent versions — internal/common=v0.37.1 operators/keystone=v0.36.0 — pick one and run 'go get k8s.io/api@<v>' in each module, then 'go mod tidy'"
}

@test "W4 names the holders of a shared direct requirement at divergent versions" {
  rewrite operators/keystone/go.mod 's|onsi/gomega v1.44.0|onsi/gomega v1.43.0|'
  run_audit
  # The audit ends this finding with a blank.
  assert_findings "github.com/onsi/gomega: required directly at divergent versions — internal/common=v1.44.0 operators/keystone=v1.43.0 "
  assert_line "[PASS] checked 1 further direct requirement(s) shared by two or more modules"
}

@test "W4 ignores divergent versions that both modules require as // indirect" {
  rewrite internal/common/go.mod 's|onsi/gomega v1.44.0|onsi/gomega v1.44.0 // indirect|'
  rewrite operators/keystone/go.mod 's|onsi/gomega v1.44.0|onsi/gomega v1.43.0 // indirect|'
  run_audit
  assert_clean
  assert_line "[PASS] checked 0 further direct requirement(s) shared by two or more modules"
}

@test "W5 fails on a go.work.sum that git tracks" {
  stub_on git 'ls-files --error-unmatch go.work.sum'
  run_audit
  assert_findings "go.work.sum is tracked by git — git rm --cached go.work.sum"
  assert_line "[PASS] go.work.sum ignored by .gitignore"
}

@test "W5 fails on a go.work.sum that .gitignore does not cover" {
  stub_on git 'check-ignore -q go.work.sum' --rc 1
  run_audit
  assert_findings \
    "go.work.sum not covered by .gitignore — a workspace build leaves it as an untracked file"
  assert_line "[PASS] go.work.sum not tracked by git"
}
