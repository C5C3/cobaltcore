#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify scripts/check-no-review-markers.sh, the gate that lets no new
# reviewer marker into the tracked files: how it compares the markers of each
# file with the baseline, what it prints for a file above, at and below its
# baseline, how --update-baseline rewrites the baseline, and its three exit
# codes.
#
# The gate scans the repository it lies in. The tests therefore run a copy of
# it in a git work tree of its own, which setup_file creates with the gate and
# a baseline without an entry. Each test gets a copy of that tree and adds its
# files. The gate scans this file too, so the marker is put together from its
# two words here.
#
# The tests need git. The scan of the repository itself is not repeated: make
# check-review-markers does that. The excluded paths are not covered either.
#
# Usage: bin/bats tests/unit/ci/check_no_review_markers.bats

load '../../lib/bats/common'

# A git hook exports these, and they would point the git calls of the tests
# and of the gate at the outer repository.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY

GATE="scripts/check-no-review-markers.sh"
BASELINE="scripts/review-markers-baseline.txt"
FIRST="please"
SECOND="verify"
MARKER="$FIRST $SECOND"
WITHIN="ok: no file exceeds its reviewer-marker baseline"
BASELINE_HEADER="# Baseline of tolerated reviewer markers, one 'path:count' per line.
# Maintained by scripts/check-no-review-markers.sh --update-baseline.
# Counts may only shrink: resolve a marker, then regenerate this file."

setup_file() {
  require_tool git
  # Neither the user's nor the system's git configuration plays a part.
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  mkdir -p "$BATS_FILE_TMPDIR/tree/scripts"
  cp "$PROJECT_ROOT/$GATE" "$BATS_FILE_TMPDIR/tree/$GATE"
  printf '%s\n' "$BASELINE_HEADER" >"$BATS_FILE_TMPDIR/tree/$BASELINE"
  git init -q --template= "$BATS_FILE_TMPDIR/tree"
  git -C "$BATS_FILE_TMPDIR/tree" add --force "$GATE" "$BASELINE"
}

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  cp -R "$BATS_FILE_TMPDIR/tree" "$TREE"
}

# track <path> <line>...: write the lines to a file of the tree and add it to
# the index. --force adds it even when ~/.config/git/ignore, which git reads
# without any configuration, names it.
track() {
  local path="$1"
  shift
  mkdir -p "$(dirname "$TREE/$path")"
  printf '%s\n' "$@" >"$TREE/$path"
  git -C "$TREE" add --force -- "$path"
}

# allow <path>:<count>: add an entry to the baseline.
allow() {
  printf '%s\n' "$1" >>"$TREE/$BASELINE"
}

run_gate() {
  run --separate-stderr bash "$TREE/$GATE" "$@"
}

# report <line>...: print what the gate writes to stderr for these findings.
report() {
  cat <<'EOF'
error: new unresolved reviewer marker(s) found.

A committed review question is an unanswered decision, not documentation.
Answer the question, fold the answer into the surrounding comment, and
drop the marker phrase. The pre-existing markers are baselined in
scripts/review-markers-baseline.txt; new ones may not land.

EOF
  printf '%s\n' "$@"
}

@test "a tree without a marker passes" {
  track docs/page.md 'The job retries twice.'
  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it says that no file exceeds its baseline" "$WITHIN" "$output"
}

@test "a marker in a file without a baseline entry fails" {
  track internal/job.go 'package job' "// Reviewer: $MARKER the two retries."
  run_gate
  assert_eq "the gate exits 1" 1 "$status"
  assert_eq "stderr holds the explanation, the file and its marker" "$(report \
    '-- internal/job.go: 1 marker(s), baseline allows 0:' \
    "internal/job.go:2:// Reviewer: $MARKER the two retries.")" "$stderr"
  assert_eq "stdout stays empty" "" "$output"
}

# A marker the gate does not count would leave its file below the baseline,
# which the gate reports, so the single line of output covers each spelling.
@test "markers within the baseline pass in any case and with several blanks" {
  track docs/page.md "$MARKER" "Please V${SECOND#v}" "$FIRST   $SECOND" \
    "$FIRST"$' \t '"$SECOND" "$(tr '[:lower:]' '[:upper:]' <<<"$MARKER")"
  allow docs/page.md:5
  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it says that no file exceeds its baseline, and nothing else" "$WITHIN" "$output"
}

@test "one marker more than the baseline allows fails" {
  track docs/page.md "First, $MARKER the port." 'The port is 8200.' "Then $MARKER the host."
  track docs/other.md "$MARKER"
  allow docs/page.md:1
  allow docs/other.md:1
  run_gate
  assert_eq "the gate exits 1" 1 "$status"
  assert_eq "stderr holds the explanation, the file and all its markers" "$(report \
    '-- docs/page.md: 2 marker(s), baseline allows 1:' \
    "docs/page.md:1:First, $MARKER the port." \
    "docs/page.md:3:Then $MARKER the host.")" "$stderr"
  assert_eq "stdout stays empty" "" "$output"
}

@test "a baseline that allows more markers than the file holds is stale and passes" {
  track docs/page.md "$MARKER"
  allow docs/page.md:3
  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it names the stale entry and how to regenerate the baseline" \
    "info: docs/page.md now has 1 marker(s) but the baseline allows 3 — baseline is stale, tighten it
info: regenerate with: $GATE --update-baseline
$WITHIN" "$output"

  track docs/page.md 'The port is 8200.'
  run_gate
  assert_eq "without a marker in the file the gate exits 0" 0 "$status"
  assert_eq "it still names the entry" \
    "info: docs/page.md now has 0 marker(s) but the baseline allows 3 — baseline is stale, tighten it
info: regenerate with: $GATE --update-baseline
$WITHIN" "$output"
}

@test "--update-baseline writes the counts, and a gate run after it passes" {
  track docs/page.md "$MARKER" 'The port is 8200.' "$MARKER"
  track internal/job.go "// $MARKER"
  allow docs/gone.md:4
  run_gate --update-baseline
  assert_eq "the update exits 0" 0 "$status"
  assert_eq "it says what it counted" \
    "ok: baseline regenerated — 3 marker(s) across 2 file(s)" "$output"
  assert_eq "the baseline holds its header and one count per file" \
    "$BASELINE_HEADER
docs/page.md:2
internal/job.go:1" "$(cat "$TREE/$BASELINE")"

  run_gate
  assert_eq "the gate exits 0" 0 "$status"
  assert_eq "it says that no file exceeds its baseline, and nothing else" "$WITHIN" "$output"
}

@test "without a baseline file the gate exits 2" {
  track docs/page.md 'The job retries twice.'
  rm "$TREE/$BASELINE"
  run_gate
  assert_eq "the gate exits 2" 2 "$status"
  assert_eq "stderr names the file and how to regenerate it" \
    "error: baseline file $BASELINE is missing.
Regenerate it with: $GATE --update-baseline" "$stderr"
  assert_eq "stdout stays empty" "" "$output"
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
