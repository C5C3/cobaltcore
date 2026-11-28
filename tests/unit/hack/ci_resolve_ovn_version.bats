#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-resolve-ovn-version.sh reads the version key of
# images/ovn/source.json:
#   - the committed pin resolves to an X.Y.Z version, and a well-formed fixture
#     prints the tag without its leading v;
#   - a missing file, invalid JSON, a missing "version" key, a version without its leading v
#     and a PATH without jq each exit 1 with an ::error:: annotation that
#     names the fault and print nothing on stdout.
#
# Usage: bin/bats tests/unit/hack/ci_resolve_ovn_version.bats

load '../../lib/bats/common'
load '../../lib/bats/pin_resolvers'

RESOLVE_SH="$PROJECT_ROOT/hack/ci-resolve-ovn-version.sh"
PIN="$PROJECT_ROOT/images/ovn/source.json"

setup() {
  require_tool jq
  TMP_DIR="$BATS_TEST_TMPDIR"
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# run_resolve <pin file>
# Runs the resolver against <pin file>, or against its own default when
# <pin file> is "-" (OVN_SOURCE left unset). Stores stdout in STDOUT, stderr in
# STDERR and the exit status in RC.
run_resolve() {
  RC=0
  if [ "$1" = "-" ]; then
    STDOUT="$(unset OVN_SOURCE; bash "$RESOLVE_SH" 2>"$TMP_DIR/stderr")" || RC=$?
  else
    STDOUT="$(OVN_SOURCE="$1" bash "$RESOLVE_SH" 2>"$TMP_DIR/stderr")" || RC=$?
  fi
  STDERR="$(cat "$TMP_DIR/stderr")"
}

# ---------------------------------------------------------------------------
# Test 1: the committed pin resolves
# ---------------------------------------------------------------------------
@test "the committed pin resolves to an X.Y.Z version" {
  run_resolve -
  assert_eq "resolver exits 0 on the committed pin" "0" "$RC"
  assert_eq "resolver prints the pinned value" "$(jq -r '.version' "$PIN" | sed 's/^v//')" "$STDOUT"
  if [[ "$STDOUT" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    assert_eq "the value is an X.Y.Z version" "yes" "yes"
  else
    assert_eq "the value is an X.Y.Z version" "yes" "no: '$STDOUT'"
  fi
}

# ---------------------------------------------------------------------------
# Test 2: a well-formed fixture prints its value
# ---------------------------------------------------------------------------
@test "a well-formed pin prints the tag without its leading v" {
  run_resolve "$(fixture valid.json '{"version": "v26.03.2", "rev": "3facc3b5e99ba2c863ec5f47f37466397f735802"}')"
  assert_eq "resolver exits 0 on a valid pin" "0" "$RC"
  assert_eq "resolver prints the tag without its leading v" "26.03.2" "$STDOUT"
  assert_eq "resolver prints nothing on stderr" "" "$STDERR"
}

# ---------------------------------------------------------------------------
# Test 3: a missing file fails and names the path
# ---------------------------------------------------------------------------
@test "a missing pin file exits 1 and names the path" {
  run_resolve "$TMP_DIR/missing.json"
  assert_fails "a missing file" "::error::OVN pin not found: $TMP_DIR/missing.json"
}

# ---------------------------------------------------------------------------
# Test 4: invalid JSON fails
# ---------------------------------------------------------------------------
@test "a pin that is not valid JSON exits 1" {
  local pin
  pin="$(fixture invalid.json '{')"
  run_resolve "$pin"
  assert_fails "invalid JSON" "::error::$pin is not valid JSON"
}

# ---------------------------------------------------------------------------
# Test 5: a pin without the key fails
# ---------------------------------------------------------------------------
@test "a pin without \"version\" exits 1" {
  local pin
  pin="$(fixture nokey.json '{"rev": "3facc3b5e99ba2c863ec5f47f37466397f735802"}')"
  run_resolve "$pin"
  assert_fails "a missing key" "::error::no \"version\" in $pin"
}

# ---------------------------------------------------------------------------
# Test 6: a malformed value fails and names it
# ---------------------------------------------------------------------------
@test "a version without its leading v exits 1 and names the value" {
  local pin
  pin="$(fixture malformed.json '{"version": "26.03.2"}')"
  run_resolve "$pin"
  assert_fails "a malformed value" \
    "::error::\"version\" in $pin is not a vX.Y.Z tag: '26.03.2'"
}

# ---------------------------------------------------------------------------
# Test 7: a PATH without jq fails and names jq
# ---------------------------------------------------------------------------
@test "a PATH without jq exits 1 and names jq" {
  local stubs bash_bin
  stubs="$(mktemp -d "$TMP_DIR/stubs.XXXXXX")"
  ln -s "$(command -v dirname)" "$stubs/dirname"
  bash_bin="$(command -v bash)"
  RC=0
  STDOUT="$(PATH="$stubs" "$bash_bin" "$RESOLVE_SH" 2>"$TMP_DIR/stderr")" || RC=$?
  STDERR="$(cat "$TMP_DIR/stderr")"
  assert_fails "a PATH without jq" "::error::jq not found on PATH"
}
