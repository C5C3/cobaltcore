#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify validate-guide.sh of the prepare-new-guide skill: its arguments, the
# verdicts of V1 to V4 and the exit status they lead to, where V4 takes the
# service names from, the docs gate that --full runs, and the guides it walks
# without an argument.
#
# The script takes the directory four levels above itself as the repository,
# so setup copies it into a tree under $BATS_TEST_TMPDIR. The tree holds one
# guide of six lines that passes every check. A test appends to it from line
# 7 on, and replaces its Devstack container in the V2 cases. The tests run in
# the tree, so the findings name the guide by its relative path. The bin/bats
# that runs the docs gate is a stand-in with a fixed status, because the real
# gate has its own test run. The last two tests run the real gate, with the
# bats that runs this file, on guides under $BATS_TEST_TMPDIR, so each of its
# failure branches fails a test when it stops failing. Needs no tool beyond
# the ones every test uses.
#
# Usage: bin/bats tests/unit/ci/prepare_new_guide_validate.bats

load '../../lib/bats/common'

SCRIPT=".claude/skills/prepare-new-guide/scripts/validate-guide.sh"
GATE="tests/unit/docs/guide_devstack_and_tested_by.bats"
GUIDE="docs/guides/demo.md"

# write_guide <quick start> <flags>: the guide, whose Devstack container links
# docs/<quick start>.md and names the flags. Line 6, outside the container, has
# a metal-stack link and both flags, which V2 must not count.
write_guide() {
  cat >"$GUIDE" <<EOF
# Demo

::: info Devstack
Follow [the quick start](../$1.md), then run \`make deploy-infra $2\`.
:::
[The lab](../quick-start-metal-stack.md) sets WITH_CONTROLPLANE=true EXTERNAL_CLUSTER=true.
EOF
}

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/$(dirname "$SCRIPT")" "$TREE/docs/guides"
  cp "$PROJECT_ROOT/$SCRIPT" "$TREE/$SCRIPT"
  cd "$TREE"
  write_guide quick-start-controlplane WITH_CONTROLPLANE=true
}

# validate [<argument>...]: runs the staged script with stderr in $stderr.
validate() {
  run --separate-stderr bash "$TREE/$SCRIPT" "$@"
}

# verdict: the [FAIL] lines of the last run, then its result line.
verdict() {
  grep -E '^(\[FAIL\]|Result:)' <<<"$output" || true
}

# add_mutation <kind>...: one line per kind that changes controlplane-<kind>.
add_mutation() {
  local kind
  for kind in "$@"; do
    echo "kubectl patch $kind controlplane-$kind -n openstack" >>"$GUIDE"
  done
}

# add_helm_fence: four lines, a bash fence that runs raw helm.
add_helm_fence() {
  cat >>"$GUIDE" <<'EOF'
```bash
helm upgrade keystone-operator \
  oci://ghcr.io/c5c3/charts/keystone-operator
```
EOF
}

# run_gate <guides directory>: runs the real docs gate on the directory. Its
# checks stay out of the check ledger of this run.
run_gate() {
  run env -u TEST_SHELL_CHECK_LOG GUIDES_DIR="$1" "$BATS_ROOT/bin/bats" --formatter tap "$PROJECT_ROOT/$GATE"
}

# stage_gate <status>: a bin/bats that names the file it runs, relative to the
# tree, and exits with status.
stage_gate() {
  mkdir -p bin
  # shellcheck disable=SC2016 # expanded by the stand-in, not here
  printf '#!/bin/bash\necho "the gate ran on ${1#"$PWD"/}"\nexit %s\n' "$1" >bin/bats
  chmod +x bin/bats
}

@test "a clean guide passes the four checks and the script exits 0" {
  validate "$GUIDE"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the output is four [PASS] lines and the result" \
    "== $GUIDE ==
[PASS] V1 $GUIDE: no banned placeholder names
[PASS] V2 $GUIDE: devstack link and the WITH_CONTROLPLANE and EXTERNAL_CLUSTER flags agree
[PASS] V3 $GUIDE: no raw-helm fence against the published operator chart
[PASS] V4 $GUIDE: no mutating kubectl command on a projected child CR

Result: all checks passed" "$output"
}

@test "an unknown option exits 2 with the usage line" {
  validate --bogus "$GUIDE"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "stderr holds the usage line" \
    "usage: $TREE/$SCRIPT [--full] [<guide.md>...]" "$stderr"
  assert_eq "no guide is checked" "" "$output"
}

@test "a guide that does not exist exits 2 and is named" {
  validate "$GUIDE" docs/guides/gone.md
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "stderr names the missing guide" \
    "error: no such guide: docs/guides/gone.md" "$stderr"
  assert_eq "the guide that exists is not checked" "" "$output"
}

@test "V1 fails a banned placeholder name with its file and line" {
  echo 'kubectl get keystone keystone-default' >>"$GUIDE"
  validate "$GUIDE"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the finding names the file and the line, and the result counts it" \
    "[FAIL] V1 $GUIDE:7: banned placeholder name 'keystone-default' — no tutorial produces it
Result: 1 FAIL" "$(verdict)"
}

# check_v2_branch <quick start> <flags> <finding>
check_v2_branch() {
  write_guide "$1" "$2"
  validate "$GUIDE"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "V2 names the side that is missing, and only that" \
    "[FAIL] V2 $GUIDE: $3
Result: 1 FAIL" "$(verdict)"
}
bats_test_function --description "V2 fails a ControlPlane link without WITH_CONTROLPLANE=true" -- \
  check_v2_branch quick-start-controlplane '' \
  "devstack links quick-start-controlplane.md or quick-start-metal-stack.md but the bring-up command lacks WITH_CONTROLPLANE=true"
bats_test_function --description "V2 fails WITH_CONTROLPLANE=true without a ControlPlane or metal-stack link" -- \
  check_v2_branch quick-start WITH_CONTROLPLANE=true \
  "bring-up command names WITH_CONTROLPLANE=true but the devstack link is neither quick-start-controlplane.md nor quick-start-metal-stack.md"
bats_test_function --description "V2 fails a metal-stack link without EXTERNAL_CLUSTER=true" -- \
  check_v2_branch quick-start-metal-stack WITH_CONTROLPLANE=true \
  "devstack links quick-start-metal-stack.md but the bring-up command lacks EXTERNAL_CLUSTER=true"
bats_test_function --description "V2 fails EXTERNAL_CLUSTER=true without a metal-stack link" -- \
  check_v2_branch quick-start-controlplane 'WITH_CONTROLPLANE=true EXTERNAL_CLUSTER=true' \
  "bring-up command names EXTERNAL_CLUSTER=true but the devstack link is not quick-start-metal-stack.md"

# check_v2_agrees <quick start> <flags>
check_v2_agrees() {
  write_guide "$1" "$2"
  validate "$GUIDE"
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "the pass line says that the link and the flags agree" "$output" \
    "[PASS] V2 $GUIDE: devstack link and the WITH_CONTROLPLANE and EXTERNAL_CLUSTER flags agree"
  assert_eq "nothing fails" "Result: all checks passed" "$(verdict)"
}
bats_test_function --description "V2 passes another link without a flag" -- \
  check_v2_agrees quick-start ''
bats_test_function --description "V2 passes a metal-stack link with both flags" -- \
  check_v2_agrees quick-start-metal-stack 'WITH_CONTROLPLANE=true EXTERNAL_CLUSTER=true'

@test "V2 leaves a guide without a Devstack container to the docs gate" {
  echo '# Demo' >"$GUIDE"
  validate "$GUIDE"
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "the note names the gate" "$output" \
    "[INFO] V2 $GUIDE: no '::: info Devstack' container — structure is owned by $GATE (run --full)"
  assert_eq "nothing fails" "Result: all checks passed" "$(verdict)"
}

@test "V3 fails a raw-helm fence in a guide that never says HelmRelease" {
  add_helm_fence
  validate "$GUIDE"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the finding names the line the fence starts on" \
    "[FAIL] V3 $GUIDE:7: bash fence runs raw helm against oci://ghcr.io/c5c3/charts/ but the guide never mentions HelmRelease (Flux-ownership framing)
Result: 1 FAIL" "$(verdict)"
}

@test "V3 passes a raw-helm fence in a guide that says HelmRelease" {
  add_helm_fence
  echo 'On kind, Flux owns the operator through its HelmRelease.' >>"$GUIDE"
  validate "$GUIDE"
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "the pass line still names the fence" "$output" \
    "[PASS] V3 $GUIDE: raw-helm fence(s) present and the guide frames Flux ownership (mentions HelmRelease)"
  assert_eq "nothing fails" "Result: all checks passed" "$(verdict)"
}

# check_uncovered_change <line>...: the lines after the change do not cover it.
check_uncovered_change() {
  add_mutation keystone
  printf '%s\n' "$@" >>"$GUIDE"
  validate "$GUIDE"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the finding names the file and the line" \
    "[FAIL] V4 $GUIDE:7: mutating kubectl on a projected child CR without a '::: warning' revert warning
Result: 1 FAIL" "$(verdict)"
}
bats_test_function --description "V4 fails a change to a projected child without a warning container" -- \
  check_uncovered_change 'This is a warning: the operator will revert the change.'
bats_test_function --description "V4 fails a change to a projected child with a warning about something else" -- \
  check_uncovered_change '::: warning' 'Back up the database first.' ':::'

@test "V4 passes a change to a projected child with a warning container" {
  add_mutation keystone
  printf '::: warning\nThe operator will revert the change.\n:::\n' >>"$GUIDE"
  validate "$GUIDE"
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "the pass line says what covers the change" "$output" \
    "[PASS] V4 $GUIDE: projected-child mutation(s) covered by a '::: warning' container with revert/projected language"
  assert_eq "nothing fails" "Result: all checks passed" "$(verdict)"
}

@test "V4 passes a change to a Secret that is named like a projected child" {
  # A service name comes before the name of the child, but not as its kind.
  echo 'kubectl delete secret keystone-admin controlplane-keystone -n openstack' >>"$GUIDE"
  validate "$GUIDE"
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "V4 sees no change to a child" "$output" \
    "[PASS] V4 $GUIDE: no mutating kubectl command on a projected child CR"
  assert_eq "nothing fails" "Result: all checks passed" "$(verdict)"
}

# stage_refs <release> <service>...: releases/<release>/source-refs.yaml with
# the services.
stage_refs() {
  local refs="releases/$1/source-refs.yaml"
  shift
  mkdir -p "$(dirname "$refs")"
  printf '%s: "1.0.0"\n' "$@" >"$refs"
}

@test "V4 takes the services from the source-refs.yaml of the newest release" {
  stage_refs 2025.2 keystone
  stage_refs 2026.1 nova cinder
  add_mutation nova keystone cinder
  validate "$GUIDE"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "nova of line 7 and cinder of line 9 are children, keystone of line 8 is not" \
    "[FAIL] V4 $GUIDE:7: mutating kubectl on a projected child CR without a '::: warning' revert warning
[FAIL] V4 $GUIDE:9: mutating kubectl on a projected child CR without a '::: warning' revert warning
Result: 2 FAIL" "$(verdict)"
}

# check_default_services: V4 knows keystone, horizon and glance, not nova.
check_default_services() {
  add_mutation nova keystone horizon glance
  validate "$GUIDE"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "each default service is a child, nova of line 7 is not" \
    "[FAIL] V4 $GUIDE:8: mutating kubectl on a projected child CR without a '::: warning' revert warning
[FAIL] V4 $GUIDE:9: mutating kubectl on a projected child CR without a '::: warning' revert warning
[FAIL] V4 $GUIDE:10: mutating kubectl on a projected child CR without a '::: warning' revert warning
Result: 3 FAIL" "$(verdict)"
}

@test "V4 falls back to three services when the newest release has no source-refs.yaml" {
  stage_refs 2025.2 nova
  mkdir releases/2026.1
  check_default_services
}

@test "V4 falls back to three services without a releases directory" {
  check_default_services
}

@test "--full passes when the docs gate exits 0" {
  stage_gate 0
  validate --full "$GUIDE"
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "the gate runs after the guide and its verdict counts" "$output" \
    "
== authoritative gate: $GATE ==
the gate ran on $GATE
[PASS] authoritative gate green

Result: all checks passed"
}

@test "--full fails when the docs gate exits 1" {
  stage_gate 1
  validate --full "$GUIDE"
  assert_eq "the script exits 1" 1 "$status"
  assert_contains "the gate is the only finding" "$output" \
    "
== authoritative gate: $GATE ==
the gate ran on $GATE
[FAIL] authoritative gate red — trust its verdict over this script's

Result: 1 FAIL"
}

@test "--full fails when bin/bats is missing" {
  validate --full "$GUIDE"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the output ends in the gate that did not run and the result" \
    "[FAIL] authoritative gate not run: bin/bats is missing (run make install-bats)

Result: 1 FAIL" "$(tail -n 3 <<<"$output")"
}

@test "without an argument the script walks the flat guides and those one directory down" {
  mkdir -p docs/guides/nova/deep
  cp "$GUIDE" docs/guides/nova/scale.md
  cp "$GUIDE" docs/guides/nova/deep/too-deep.md
  cp "$GUIDE" docs/not-a-guide.md
  cp "$GUIDE" docs/guides/notes.txt
  validate
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it checks the two guides and no other file" \
    "== $PWD/docs/guides/demo.md ==
== $PWD/docs/guides/nova/scale.md ==" "$(grep '^== ' <<<"$output")"
  assert_eq "nothing fails" "Result: all checks passed" "$(verdict)"
}

@test "the docs gate fails each guide that breaks one of its rules and passes a clean one" {
  local dir="$BATS_TEST_TMPDIR/guides"
  mkdir -p "$dir"
  printf '%s\n' '## Prerequisites' '::: info Devstack' 'Follow [the quick start](../quick-start.md).' \
    '```bash' 'make deploy-infra' '```' ':::' >"$dir/no-tested-by.md"
  cp "$dir/no-tested-by.md" "$dir/no-suite.md"
  printf '%s\n' '## Tested by' 'No suite yet.' >>"$dir/no-suite.md"
  cp "$dir/no-tested-by.md" "$dir/ok.md"
  printf '%s\n' '## Tested by' 'chainsaw test --test-dir tests/e2e/c5c3/full-controlplane-keystone' >>"$dir/ok.md"
  printf '%s\n' '# A guide' >"$dir/no-prerequisites.md"
  printf '%s\n' '## Prerequisites' 'Nothing to set up.' >"$dir/no-devstack.md"

  run_gate "$dir"
  assert_eq "the gate exits 1" 1 "$status"
  assert_eq "each guide is one test, and only the clean one passes" \
    "not ok $dir/no-devstack.md
not ok $dir/no-prerequisites.md
not ok $dir/no-suite.md
not ok $dir/no-tested-by.md
ok $dir/ok.md" "$(grep -E '^(not )?ok ' <<<"$output" | sed -E 's/ [0-9]+ / /' | LC_ALL=C sort)"
  assert_contains "a guide without Prerequisites fails on it" "$output" \
    "no-prerequisites.md has no '## Prerequisites' heading"
  assert_contains "a guide without a Devstack container fails on it" "$output" \
    "no-devstack.md Prerequisites section has no '::: info Devstack' container"
  assert_contains "a guide without Tested by fails on it" "$output" \
    "no-tested-by.md has no '## Tested by' heading"
  assert_contains "a guide whose Tested by names no suite fails on it" "$output" \
    "no-suite.md '## Tested by' has no 'chainsaw test --test-dir tests/...' invocation"
}

@test "the docs gate fails an empty and a missing guides directory" {
  mkdir "$BATS_TEST_TMPDIR/empty"
  run_gate "$BATS_TEST_TMPDIR/empty"
  assert_eq "an empty directory fails the gate" 1 "$status"
  assert_contains "and the failure names it" "$output" "no guides found under $BATS_TEST_TMPDIR/empty"

  run_gate "$BATS_TEST_TMPDIR/absent"
  assert_eq "a missing directory fails the gate" 1 "$status"
  assert_contains "and the failure says it does not exist" "$output" \
    "guides directory $BATS_TEST_TMPDIR/absent does not exist"
}
