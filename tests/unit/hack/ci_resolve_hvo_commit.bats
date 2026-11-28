#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-resolve-hvo-commit.sh reads the rev key of
# images/openstack-hypervisor-operator/source.json:
#   - the committed pin resolves to a 40-character commit, and a well-formed fixture
#     prints the commit;
#   - a missing file, invalid JSON, a missing "rev" key, a 39-character commit
#     and a PATH without jq each exit 1 with an ::error:: annotation that
#     names the fault and print nothing on stdout.
#
# Usage: bin/bats tests/unit/hack/ci_resolve_hvo_commit.bats

load '../../lib/bats/common'
load '../../lib/bats/pin_resolvers'

RESOLVE_SH="$PROJECT_ROOT/hack/ci-resolve-hvo-commit.sh"
PIN="$PROJECT_ROOT/images/openstack-hypervisor-operator/source.json"

setup() {
  require_tool jq
  TMP_DIR="$BATS_TEST_TMPDIR"
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# run_resolve <pin file>
# Runs the resolver against <pin file>, or against its own default when
# <pin file> is "-" (HVO_SOURCE left unset). Stores stdout in STDOUT, stderr in
# STDERR and the exit status in RC.
run_resolve() {
  RC=0
  if [ "$1" = "-" ]; then
    STDOUT="$(unset HVO_SOURCE; bash "$RESOLVE_SH" 2>"$TMP_DIR/stderr")" || RC=$?
  else
    STDOUT="$(HVO_SOURCE="$1" bash "$RESOLVE_SH" 2>"$TMP_DIR/stderr")" || RC=$?
  fi
  STDERR="$(cat "$TMP_DIR/stderr")"
}

# ---------------------------------------------------------------------------
# Test 1: the committed pin resolves
# ---------------------------------------------------------------------------
@test "the committed pin resolves to a 40-character commit" {
  run_resolve -
  assert_eq "resolver exits 0 on the committed pin" "0" "$RC"
  assert_eq "resolver prints the pinned value" "$(jq -r '.rev' "$PIN")" "$STDOUT"
  if [[ "$STDOUT" =~ ^[0-9a-f]{40}$ ]]; then
    assert_eq "the value is a 40-character commit" "yes" "yes"
  else
    assert_eq "the value is a 40-character commit" "yes" "no: '$STDOUT'"
  fi
}

# ---------------------------------------------------------------------------
# Test 2: a well-formed fixture prints its value
# ---------------------------------------------------------------------------
@test "a well-formed pin prints the commit" {
  run_resolve "$(fixture valid.json '{"rev": "a2baf3f4002e39ff93f105fae9594b357ba55b21", "hash": "sha256-x", "vendorHash": "sha256-y"}')"
  assert_eq "resolver exits 0 on a valid pin" "0" "$RC"
  assert_eq "resolver prints the commit" "a2baf3f4002e39ff93f105fae9594b357ba55b21" "$STDOUT"
  assert_eq "resolver prints nothing on stderr" "" "$STDERR"
}

# ---------------------------------------------------------------------------
# Test 3: a missing file fails and names the path
# ---------------------------------------------------------------------------
@test "a missing pin file exits 1 and names the path" {
  run_resolve "$TMP_DIR/missing.json"
  assert_fails "a missing file" "::error::hvo pin not found: $TMP_DIR/missing.json"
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
@test "a pin without \"rev\" exits 1" {
  local pin
  pin="$(fixture nokey.json '{"hash": "sha256-x"}')"
  run_resolve "$pin"
  assert_fails "a missing key" "::error::no \"rev\" in $pin"
}

# ---------------------------------------------------------------------------
# Test 6: a malformed value fails and names it
# ---------------------------------------------------------------------------
@test "a 39-character commit exits 1 and names the value" {
  local pin
  pin="$(fixture malformed.json '{"rev": "0123456789abcdef0123456789abcdef0123456"}')"
  run_resolve "$pin"
  assert_fails "a malformed value" \
    "::error::\"rev\" in $pin is not a 40-character commit: '0123456789abcdef0123456789abcdef0123456'"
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
