#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify scripts/check-no-feature-ids.sh, the gate that keeps internal feature
# and requirement IDs out of the tracked files: which spellings it reports and
# how, which tokens and paths it lets pass, and its three exit codes.
#
# The gate scans the repository it lies in. The tests therefore run a copy of
# it in a git work tree of its own, which setup_file creates with nothing but
# the gate in the index. Each test gets a copy of that tree and adds its
# files. The tests of what the gate lets pass (look-alikes, an untracked file,
# the excluded paths) then run it a second time with an ID it has to report,
# so a gate that scans nothing fails them. The gate scans this file too, so
# the IDs are put together from two parts here.
#
# The tests need git. The scan of the repository itself is not repeated: make
# check-feature-ids does that.
#
# Usage: bin/bats tests/unit/ci/check_no_feature_ids.bats

load '../../lib/bats/common'

# A git hook exports these, and they would point the git calls of the tests
# and of the gate at the outer repository.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY

GATE="scripts/check-no-feature-ids.sh"
NUMBER="0042"
FEATURE_ID="CC-$NUMBER"
SLUG_ID="cc-$NUMBER"
# A requirement ID has three digits, one less than a feature ID.
REQUIREMENT_ID="REQ-${NUMBER#0}"
CLEAN="ok: no internal CC-/REQ- identifiers found in tracked files"

setup_file() {
  require_tool git
  # Neither the user's nor the system's git configuration plays a part.
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  mkdir -p "$BATS_FILE_TMPDIR/tree/scripts"
  cp "$PROJECT_ROOT/$GATE" "$BATS_FILE_TMPDIR/tree/$GATE"
  git init -q --template= "$BATS_FILE_TMPDIR/tree"
  git -C "$BATS_FILE_TMPDIR/tree" add --force "$GATE"
}

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  cp -R "$BATS_FILE_TMPDIR/tree" "$TREE"
}

# write_file <path> <line>...: write the lines to a file of the tree.
write_file() {
  local path="$TREE/$1"
  shift
  mkdir -p "$(dirname "$path")"
  printf '%s\n' "$@" >"$path"
}

# track <path> <line>...: write the file and add it to the index. --force adds
# it even when ~/.config/git/ignore, which git reads without any
# configuration, names it.
track() {
  write_file "$@"
  git -C "$TREE" add --force -- "$1"
}

run_gate() {
  run --separate-stderr bash "$TREE/$GATE"
}

# report <hit>...: print what the gate writes to stderr for these hits.
report() {
  cat <<'EOF'
error: internal feature/requirement IDs found (CC-NNNN / REQ-NNN).

Source, tests, CI, scripts, and docs must describe behaviour, not cite
internal tracking IDs. Remove each ID below; if it carried meaning,
reword the surrounding text so the explanation survives without it.
Real GitHub issue references (GH-NNN, #NNN) are allowed and not matched.

EOF
  printf '%s\n' "$@"
}

@test "a tree without an ID passes" {
  track docs/page.md 'The job retries twice.'
  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it says that it found no ID" "$CLEAN" "$output"
}

@test "an upper-case feature ID fails with its path, line number and text" {
  track internal/job.go 'package job' "// $FEATURE_ID: the job retries twice." "// See $FEATURE_ID."
  run_gate
  assert_eq "the gate exits 1" 1 "$status"
  assert_eq "stderr holds the explanation and both hits of the file" "$(report \
    "internal/job.go:2:// $FEATURE_ID: the job retries twice." \
    "internal/job.go:3:// See $FEATURE_ID.")" "$stderr"
  assert_eq "stdout stays empty" "" "$output"
}

@test "a lower-case feature ID in an anchor slug fails" {
  track docs/page.md "See [Metrics](#metrics--dashboards-$SLUG_ID)."
  run_gate
  assert_eq "the gate exits 1" 1 "$status"
  assert_eq "stderr holds the explanation and the hit" \
    "$(report "docs/page.md:1:See [Metrics](#metrics--dashboards-$SLUG_ID).")" "$stderr"
}

@test "a requirement ID fails" {
  track hack/run.sh '#!/bin/bash' "$REQUIREMENT_ID=1 exec true"
  run_gate
  assert_eq "the gate exits 1" 1 "$status"
  assert_eq "stderr holds the explanation and the hit" \
    "$(report "hack/run.sh:2:$REQUIREMENT_ID=1 exec true")" "$stderr"
}

@test "the look-alikes the header of the gate names pass" {
  local look_alikes
  look_alikes="The key is ecc-256. See GH-1889 and #1889. CC-NNNN and REQ-NNN are the forms."
  track docs/page.md "$look_alikes"
  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it says that it found no ID" "$CLEAN" "$output"

  track docs/page.md "$look_alikes" "$FEATURE_ID"
  run_gate
  assert_eq "with an ID below them the gate exits 1" 1 "$status"
  assert_eq "and reports the line of the ID alone" "$(report "docs/page.md:2:$FEATURE_ID")" "$stderr"
}

@test "an ID in an untracked file passes" {
  track docs/page.md 'The job retries twice.'
  write_file notes.md "$FEATURE_ID"
  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it says that it found no ID" "$CLEAN" "$output"

  track notes.md "$FEATURE_ID"
  run_gate
  assert_eq "once the file is tracked the gate exits 1" 1 "$status"
  assert_eq "and reports it" "$(report "notes.md:1:$FEATURE_ID")" "$stderr"
}

@test "an ID in an excluded path passes" {
  local path
  for path in .planwerk/reviews/job.json .claude/skills/job/SKILL.md architecture \
    go.sum operators/nova/go.sum go.work.sum docs/package-lock.json charts/job/Chart.lock; do
    track "$path" "$FEATURE_ID"
  done
  echo "# $FEATURE_ID" >>"$TREE/$GATE"
  track docs/page.md 'The job retries twice.'
  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it says that it found no ID" "$CLEAN" "$output"

  # Each of these paths holds the name of an excluded one. git ls-files, and
  # with it the gate, lists them in this order.
  for path in Chart.lock.md docs/.claude/job.md docs/architecture "docs/$GATE" old-go.sum; do
    track "$path" "$FEATURE_ID"
  done
  run_gate
  assert_eq "with the same ID in paths that only look excluded the gate exits 1" 1 "$status"
  assert_eq "and reports these paths alone" "$(report \
    "Chart.lock.md:1:$FEATURE_ID" \
    "docs/.claude/job.md:1:$FEATURE_ID" \
    "docs/architecture:1:$FEATURE_ID" \
    "docs/$GATE:1:$FEATURE_ID" \
    "old-go.sum:1:$FEATURE_ID")" "$stderr"
}

@test "a tree that tracks the gate alone has nothing to scan" {
  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it says that there is nothing to scan" "ok: no tracked files to scan" "$output"
}

@test "outside a git work tree the gate exits 2" {
  rm -rf "$TREE/.git"
  # The directory of the test may itself lie in a work tree.
  export GIT_CEILING_DIRECTORIES="$BATS_TEST_TMPDIR"
  run_gate
  assert_eq "the gate exits 2" 2 "$status"
  assert_eq "stderr names the gate and what it needs" \
    "error: $TREE/$GATE must run inside the git work tree" "$stderr"
  assert_eq "stdout stays empty" "" "$output"
}
