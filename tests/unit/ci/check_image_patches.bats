#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify .claude/skills/add-image-patch/scripts/check-image-patches.sh, the
# checks P1 to P9 over the source patches under patches/. The header of the
# script describes each check.
#
# The script changes to the directory four levels above itself, so each test
# copies it into a temporary tree. The tree has one release, which pins
# keystone, the two workflows with their paths filters, the documentation
# page, and the patches of the test. add_patch writes a patch that passes
# every check, and a test changes the one thing it is about. The list of
# warnings and failures is compared as a whole, so a test also fails on a
# finding it does not expect.
#
# git is a fake: ls-files lists the files under patches/, and the --apply
# tests answer ls-remote, clone and apply. No test needs a git checkout or
# the network. The tests need find and cmp. Left out are the --service and
# --release filters, the mail envelope and the plain diff of P3, a twin that
# differs, a missing twin that the header explains, a clone that fails, and a
# patch that does not apply.
#
# Usage: bin/bats tests/unit/ci/check_image_patches.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT=".claude/skills/add-image-patch/scripts/check-image-patches.sh"
DOCS="docs/reference/ci-cd/container-images.md"
DIR="patches/keystone/2026.1"
PATCH="$DIR/0001-fix-login.patch"
CODE="keystone/auth/core.py"
TEST="keystone/tests/unit/test_auth.py"

# The text above the diff: what P3 asks for, and no reason for a missing test.
HEADER="SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0

Fix the login

Applies to keystone 29.0.0.
Upstream status: not yet proposed"

setup() {
  require_tool cmp find
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/${SCRIPT%/*}" "$TREE/${DOCS%/*}" "$TREE/.github/workflows" \
    "$TREE/tests/container-images" "$TREE/patches" "$BATS_TEST_TMPDIR/clones"
  cp "$PROJECT_ROOT/$SCRIPT" "$TREE/$SCRIPT"
  add_release 2026.1
  echo "              - 'patches/keystone/**'" >"$TREE/.github/workflows/build-images.yaml"
  echo "              - 'patches/keystone/**'" >"$TREE/.github/workflows/ci.yaml"
  : >"$TREE/$DOCS"
  stub_on git 'ls-files --cached --others --exclude-standard -- patches' --exec 'find patches -type f'
}

# add_release <release>: a release that pins keystone.
add_release() {
  mkdir -p "$TREE/releases/$1"
  echo 'keystone: "29.0.0"' >"$TREE/releases/$1/source-refs.yaml"
}

# add_patch <path> [<changed file>...]: a patch of $HEADER and a diff header
# per file. The documentation names it, and so does the verify script of its
# service.
add_patch() {
  local path="$1" name="${1##*/}" svc file
  shift
  svc="${path#patches/}"
  svc="${svc%%/*}"
  mkdir -p "$TREE/${path%/*}"
  {
    printf '%s\n\n' "$HEADER"
    for file in "$@"; do
      printf 'diff --git a/%s b/%s\n' "$file" "$file"
    done
  } >"$TREE/$path"
  echo "**Source patch:** \`$name\`" >>"$TREE/$DOCS"
  name="${name#????-}"
  echo "# Proves ${name%.patch}." >>"$TREE/tests/container-images/verify_$svc.sh"
}

# run_check [<argument>...]: runs the staged script through run. --apply
# creates its work directory under $BATS_TEST_TMPDIR/clones.
run_check() {
  run with_stubs env TMPDIR="$BATS_TEST_TMPDIR/clones" bash "$TREE/$SCRIPT" "$@"
}

# findings: the warnings and failures of the last run, with the line that
# counts the failures.
findings() {
  grep -E '^\[(WARN|FAIL)\]' <<<"$output" || true
}

# upstream_calls: the git calls of the last run after the first, which is
# ls-files, with <tree> and <work> for the two directories.
upstream_calls() {
  stub_calls git | sed -e 1d -e "s|$TREE|<tree>|g" \
    -e "s|$BATS_TEST_TMPDIR/clones/check-image-patches\.[A-Za-z0-9]*|<work>|g"
}

@test "a wired patch passes every check, and P9 is skipped without --apply" {
  add_patch "$PATCH" "$CODE" "$TEST"
  run_check
  assert_eq "the script exits 0" 0 "$status"
  # The line with the patch numbers ends with a space.
  assert_eq "every check reports its result" "[PASS] $PATCH
[PASS] $DIR: keystone 29.0.0 pinned in releases/2026.1/source-refs.yaml
[PASS] .github/workflows/build-images.yaml filters on patches/keystone/**
[PASS] .github/workflows/ci.yaml filters on patches/keystone/**
[PASS] $PATCH: git diff (2 file(s))
[PASS] $DIR: 1 patch(es), 0001
[PASS] $PATCH: named in $DOCS
[INFO] $PATCH: 1 code file(s), 1 test file(s)
[PASS] $PATCH: tests/container-images/verify_keystone.sh names the patch
[INFO] skipped (pass --apply to clone upstream and check every patch)
[INFO] 1 patch file(s) in 1 directory(ies); 0 warning(s)
[PASS] no image-patch findings" "$(grep '^\[' <<<"$output" | sed 's/ $//')"
}

@test "an empty patches/ directory has nothing to check" {
  run_check
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the script prints this line alone" \
    "[INFO] no files under patches/ — nothing to check" "$output"
}

@test "P1 fails on a wrong directory, a wrong name and a file that is no patch" {
  add_patch "$DIR/0001-Fix_Login.patch" "$CODE" "$TEST"
  mkdir "$TREE/$DIR/old"
  echo "some text" >"$TREE/$DIR/notes.txt"
  echo "some text" >"$TREE/$DIR/old/0002-deep.patch"
  echo "some text" >"$TREE/patches/0002-loose.patch"
  run_check
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "each file fails for its own reason" \
    "[FAIL] patches/0002-loose.patch: not at patches/<svc>/<release>/<file> — neither build path looks there
[FAIL] $DIR/0001-Fix_Login.patch: name does not match NNNN-<lowercase-slug>.patch
[FAIL] $DIR/notes.txt: not a .patch file — the build applies *.patch only and derive-service-tags counts *.patch for the p<N> tag
[FAIL] $DIR/old/0002-deep.patch: not at patches/<svc>/<release>/<file> — neither build path looks there
[FAIL] 4 image-patch finding(s)" "$(findings)"
}

@test "P4 fails on a gap in the numbers" {
  add_patch "$PATCH" "$CODE" "$TEST"
  add_patch "$DIR/0003-fix-logout.patch" "$CODE" "$TEST"
  run_check
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the gap is the only finding" \
    "[FAIL] $DIR: numbering gap: expected 0002 got 0003; renumber so the order stays explicit
[FAIL] 1 image-patch finding(s)" "$(findings)"
}

@test "P4 fails on a number that two patches share" {
  add_patch "$PATCH" "$CODE" "$TEST"
  add_patch "$DIR/0001-fix-logout.patch" "$CODE" "$TEST"
  run_check
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the shared number is the only finding" \
    "[FAIL] $DIR: duplicate number(s) 0001 — git apply takes them in glob order, which then depends on the slug
[FAIL] 1 image-patch finding(s)" "$(findings)"
}

@test "P2 fails on an unknown release, a missing source-refs key and missing paths filters" {
  add_patch "patches/keystone/2099.1/0001-fix-login.patch" "$CODE" "$TEST"
  add_patch "patches/nova/2026.1/0001-fix-boot.patch" nova/api.py nova/tests/unit/test_api.py
  run_check
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the release, the key and the filter in each workflow fail" \
    "[FAIL] patches/keystone/2099.1: release 2099.1 does not exist under releases/ — no matrix leg ever applies these patches
[FAIL] patches/nova/2026.1: nova is not a key of releases/2026.1/source-refs.yaml — the service is never built for 2026.1
[FAIL] .github/workflows/build-images.yaml: no 'patches/nova/**' paths filter — a patch-only PR would not rebuild or retest nova
[FAIL] .github/workflows/ci.yaml: no 'patches/nova/**' paths filter — a patch-only PR would not rebuild or retest nova
[FAIL] 4 image-patch finding(s)" "$(findings)"
}

# The text holds one of the two lines that start a plain diff.
@test "P3 fails on a patch without a diff" {
  add_patch "$PATCH"
  echo "--- a/$CODE" >>"$TREE/$PATCH"
  run_check
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the missing diff is the only finding" \
    "[FAIL] $PATCH: no diff header — git apply reports 'No valid patches in input'
[FAIL] 1 image-patch finding(s)" "$(findings)"
}

# Each patch lacks another line of the SPDX pair. The diff of the first one
# adds all that its header lacks, which must not count.
@test "P3 warns about a header without the SPDX pair, the upstream status and the pinned tag" {
  local complete="$HEADER"
  HEADER="SPDX-License-Identifier: Apache-2.0"
  add_patch "$PATCH" "$CODE" "$TEST"
  sed 's/^/+/' <<<"$complete" >>"$TREE/$PATCH"
  HEADER="$(grep -v SPDX-License-Identifier <<<"$complete")"
  add_patch "$DIR/0002-fix-logout.patch" "$CODE" "$TEST"
  run_check
  assert_eq "warnings alone exit 0" 0 "$status"
  assert_eq "each missing part has a warning of its own" \
    "[WARN] $PATCH: header lacks the SPDX-FileCopyrightText / SPDX-License-Identifier pair every patch carries
[WARN] $PATCH: header has no 'Upstream status:' line (not yet proposed / proposed as <review> / merged as <sha>)
[WARN] $PATCH: header never names keystone 29.0.0, the tag releases/2026.1/source-refs.yaml pins — re-verify the patch against it and update the 'Applies to' line
[WARN] $DIR/0002-fix-logout.patch: header lacks the SPDX-FileCopyrightText / SPDX-License-Identifier pair every patch carries" \
    "$(findings)"
  assert_line "[INFO] 2 patch file(s) in 1 directory(ies); 4 warning(s)"
}

@test "P5 names the release with an identical twin and the one without a twin" {
  add_release 2025.2
  add_release 2026.2
  add_release 2027.1
  echo 'nova: "33.0.0"' >"$TREE/releases/2027.1/source-refs.yaml"
  add_patch "$PATCH" "$CODE" "$TEST"
  add_patch "patches/keystone/2026.2/0001-fix-login.patch" "$CODE" "$TEST"
  run_check
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "there is no finding" "" "$(findings)"
  assert_line "[INFO] $PATCH: mirrored in 2026.2 (identical)"
  assert_line "[INFO] $PATCH: no twin in 2025.2 — decide backport/forward-port and say in the header why there is none"
  assert_not_contains "a release that does not build keystone needs no twin" "$output" 2027.1
}

@test "P6 fails on a patch that the documentation does not name" {
  add_patch "$PATCH" "$CODE" "$TEST"
  : >"$TREE/$DOCS"
  run_check
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the missing paragraph is the only finding" \
    "[FAIL] $PATCH: $DOCS never names 0001-fix-login.patch — add a **Source patch:** paragraph to its ### keystone section
[FAIL] 1 image-patch finding(s)" "$(findings)"
}

# Each file of the test-only patch matches another pattern for a test, and the
# verify script does not name that patch. The reason in the header runs over
# two lines.
@test "P7 warns about a code change without a test unless the header says why" {
  add_patch "$DIR/0003-fix-the-test.patch" keystone/tests/common.py keystone/test_auth.py keystone/auth_test.py
  rm "$TREE/tests/container-images/verify_keystone.sh"
  add_patch "$PATCH" "$CODE"
  HEADER="$HEADER
No upstream
test covers the login."
  add_patch "$DIR/0002-fix-logout.patch" "$CODE"
  run_check
  assert_eq "warnings alone exit 0" 0 "$status"
  assert_eq "the patch without a reason has the only warning" \
    "[WARN] $PATCH: changes 1 code file(s) and no test file, and the header does not say why no upstream test pins the behaviour — test-service-images runs the upstream suite against it" \
    "$(findings)"
  assert_line "[INFO] $DIR/0002-fix-logout.patch: 1 code file(s), no test file — the header states why"
  assert_line "[INFO] $DIR/0003-fix-the-test.patch: test-only (3 test file(s)) — changes nothing at runtime, no verify assertion needed"
}

@test "P8 warns about a verify script that does not name the patch" {
  add_patch "$PATCH" "$CODE" "$TEST"
  : >"$TREE/tests/container-images/verify_keystone.sh"
  run_check
  assert_eq "warnings alone exit 0" 0 "$status"
  assert_eq "the missing proof is the only warning" \
    "[WARN] $PATCH: tests/container-images/verify_keystone.sh never names fix-login — nothing proves the built image carries the change" \
    "$(findings)"
}

@test "P8 fails on a service without a verify script" {
  add_patch "$PATCH" "$CODE" "$TEST"
  rm "$TREE/tests/container-images/verify_keystone.sh"
  run_check
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the missing script is the only finding" \
    "[FAIL] $PATCH: tests/container-images/verify_keystone.sh does not exist — build-service-images passes it as verify-script on every PR
[FAIL] 1 image-patch finding(s)" "$(findings)"
}

# ls-remote fails unless the script keeps git from asking for a password.
@test "--apply checks and applies a patch in a clone of the pinned tag" {
  add_patch "$PATCH" "$CODE" "$TEST"
  stub_on git 'ls-remote *' --exec '[ "$GIT_TERMINAL_PROMPT" = 0 ]'
  stub_on git 'clone *' --exec 'for dir; do :; done; mkdir "$dir"'
  stub_on git '-C * apply *'
  run_check --apply
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "there is no finding" "" "$(findings)"
  assert_line "[PASS] $PATCH: applies to keystone 29.0.0"
  assert_eq "git looks for the tag, clones it, then checks and applies the patch there" \
    "ls-remote --exit-code --tags https://github.com/openstack/keystone.git refs/tags/29.0.0
clone --quiet --depth 1 --branch 29.0.0 https://github.com/openstack/keystone.git <work>/keystone-2026.1
-C <work>/keystone-2026.1 apply --check <tree>/$PATCH
-C <work>/keystone-2026.1 apply <tree>/$PATCH" "$(upstream_calls)"
  assert_eq "the work directory with the clone is gone" "" "$(ls -A "$BATS_TEST_TMPDIR/clones")"
}

@test "--apply fails on a patch that the tag already contains" {
  add_patch "$PATCH" "$CODE" "$TEST"
  stub_on git 'ls-remote *'
  stub_on git 'clone *'
  stub_on git '-C * apply --check *' --rc 1
  stub_on git '-C * apply --check --reverse *'
  run_check --apply
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the patch to retire is the only finding" \
    "[FAIL] $PATCH: already contained in keystone 29.0.0 or an earlier patch of $DIR (reverse-applies) — retire it
[FAIL] 1 image-patch finding(s)" "$(findings)"
  assert_eq "git checks the patch forwards, then in reverse, and applies nothing" \
    "-C <work>/keystone-2026.1 apply --check <tree>/$PATCH
-C <work>/keystone-2026.1 apply --check --reverse <tree>/$PATCH" "$(upstream_calls | sed 1,2d)"
}

@test "--apply fails on a tag that upstream does not have" {
  add_patch "$PATCH" "$CODE" "$TEST"
  stub_on git 'ls-remote *' --rc 2
  run_check --apply
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the missing tag is the only finding" \
    "[FAIL] $DIR: https://github.com/openstack/keystone.git has no tag 29.0.0
[FAIL] 1 image-patch finding(s)" "$(findings)"
  assert_eq "git asks the first mirror alone and clones nothing" \
    "ls-remote --exit-code --tags https://github.com/openstack/keystone.git refs/tags/29.0.0" \
    "$(upstream_calls)"
}

@test "--apply skips the patches when both upstream mirrors are unreachable" {
  add_patch "$PATCH" "$CODE" "$TEST"
  stub_on git 'ls-remote *' --rc 128
  run_check --apply
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "there is no finding" "" "$(findings)"
  assert_line "[INFO] $DIR: upstream unreachable — skipped"
  assert_eq "git asks both mirrors and clones nothing" \
    "ls-remote --exit-code --tags https://github.com/openstack/keystone.git refs/tags/29.0.0
ls-remote --exit-code --tags https://opendev.org/openstack/keystone.git refs/tags/29.0.0" \
    "$(upstream_calls)"
}

check_usage() {
  run --separate-stderr with_stubs bash "$TREE/$SCRIPT" "$1"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "stderr holds the usage line alone" \
    "usage: $TREE/$SCRIPT [--apply] [--service <svc>] [--release <rel>]" "$stderr"
  assert_eq "no check runs" "" "$output$(stub_calls)"
}
for arg in --bogus --service --help; do
  bats_test_function --description "$arg alone prints the usage line and exits 2" -- check_usage "$arg"
done
