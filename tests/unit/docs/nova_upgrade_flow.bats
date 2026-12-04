#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify docs/reference/nova/nova-upgrade-flow.md still carries the facts a
# reader driving a release upgrade depends on:
#   1. The "## Phases" section heading exists.
#   2. Inside that section the four phases appear in flow order.
#   3. The rollout order literal
#      "conductor -> scheduler -> metadata -> novncproxy -> api".
#   4. The termination-log literal "nova-status upgrade check exit" the expand
#      script writes, which is what the two upgrade-check events carry.
#   5. The three phase Job names.
#   6. The cross-link to the reconciler reference.
#   7. The abort recipe reverts spec.image.tag alongside spec.openStackRelease.
#      Reverting the release alone triggers the abort and then parks the CR on
#      ImageReleaseMismatch, because the lockstep guard is skipped only while a
#      phase is set (reconcile_database.go).
#   8. The same recipe carries the digest caveat. ImageSpec admits a tag beside
#      a digest (`has(self.tag) || has(self.digest)`,
#      internal/common/types/types.go), so on a digest-pinned Nova a patch that
#      reverts the tag alone is admitted and leaves the new build running.
#   9. The cell0 pass of the contract phase: online_data_migrations does not
#      fan out to cell0, so the page has to name the "_cell0" rewrite.
#
# Usage: bin/bats tests/unit/docs/nova_upgrade_flow.bats
#   UPGRADE_DOC=<path> overrides the page under test.

load '../../lib/bats/common'

UPGRADE_DOC="${UPGRADE_DOC:-$PROJECT_ROOT/docs/reference/nova/nova-upgrade-flow.md}"

setup_file() {
  [[ -f "$UPGRADE_DOC" ]] || fail "$UPGRADE_DOC does not exist"
}

# --- Test 1: the Phases section exists ---
@test "'## Phases' heading exists" {
  if grep -qF -- '## Phases' "$UPGRADE_DOC"; then
    check_passed "'## Phases' heading present"
  else
    fail "$UPGRADE_DOC is missing the '## Phases' heading"
  fi
}

# --- Test 2: the four phases appear in flow order ---
@test "the four phases appear in flow order inside '## Phases'" {
  local section previous=0 phase line
  section="$(awk '/^## Phases$/ {inside = 1; next} inside && /^## / {exit} inside' "$UPGRADE_DOC")"

  for phase in Expanding Migrating RollingUpdate Contracting; do
    line="$(printf '%s\n' "$section" | grep -nF -- "$phase" | head -1 | cut -d: -f1)"
    if [[ -z "$line" ]]; then
      soft fail "phase '$phase' is not named in the '## Phases' section of $UPGRADE_DOC"
      return
    fi
    if [[ "$line" -le "$previous" ]]; then
      soft fail "phase '$phase' is out of order (section line $line, after section line $previous)"
      return
    fi
    previous="$line"
  done

  check_passed "Expanding, Migrating, RollingUpdate, Contracting appear in flow order"
}

# --- Test 3: the rollout order literal ---
@test "the RollingUpdate roll order is spelled out" {
  assert_file_contains_fixed "roll order conductor -> scheduler -> metadata -> novncproxy -> api" \
    "$UPGRADE_DOC" \
    'conductor -> scheduler -> metadata -> novncproxy -> api'
}

# --- Test 4: the upgrade-check termination-log literal ---
@test "the upgrade-check termination-log literal is documented" {
  assert_file_contains_fixed "the 'nova-status upgrade check exit' literal is documented" \
    "$UPGRADE_DOC" 'nova-status upgrade check exit'
}

# --- Test 5: the three phase Job names ---
@test "the three phase Job names are documented" {
  assert_file_contains_fixed "expand phase Job name"   "$UPGRADE_DOC" '{name}-db-expand'
  assert_file_contains_fixed "migrate phase Job name"  "$UPGRADE_DOC" '{name}-db-migrate'
  assert_file_contains_fixed "contract phase Job name" "$UPGRADE_DOC" '{name}-db-contract'
}

# --- Test 6: the cross-link to the reconciler reference ---
@test "the page links the reconciler reference" {
  assert_file_contains_fixed "cross-link to nova-reconciler.md" \
    "$UPGRADE_DOC" './nova-reconciler.md'
}

# --- Test 7: the abort recipe reverts both fields ---
@test "the abort recipe reverts spec.image.tag alongside the release" {
  local recipe
  recipe="$(awk '/# Abort an in-flight upgrade/ {inside = 1} inside {print} inside && /^```$/ {exit}' "$UPGRADE_DOC")"

  if [[ -z "$recipe" ]]; then
    fail "$UPGRADE_DOC carries no '# Abort an in-flight upgrade' patch recipe"
  fi

  local key
  for key in '"openStackRelease"' '"image":{"tag"'; do
    if grep -qF -- "$key" <<<"$recipe"; then
      check_passed "the abort patch sets $key"
    else
      soft fail "the abort patch does not set $key; reverting the release alone parks the CR on ImageReleaseMismatch"
    fi
  done
}

# --- Test 8: the abort recipe warns about a digest-pinned image ---
@test "the abort recipe tells a digest-pinned image to revert its digest" {
  local recipe
  recipe="$(awk '/# Abort an in-flight upgrade/ {inside = 1} inside {print} inside && /^```$/ {exit}' "$UPGRADE_DOC")"

  if [[ -z "$recipe" ]]; then
    fail "$UPGRADE_DOC carries no '# Abort an in-flight upgrade' patch recipe"
  fi

  # The caveat has to sit inside the block: the prose below it is not copied
  # under pressure, and a tag reverted alone leaves the new build running.
  local phrase
  for phrase in 'Digest-pinned image' 'revert "digest"'; do
    if grep -qF -- "$phrase" <<<"$recipe"; then
      check_passed "the abort recipe names '$phrase'"
    else
      soft fail "the abort recipe does not name '$phrase'; a digest-pinned Nova keeps running the new build"
    fi
  done
}

# --- Test 9: the cell0 pass of the contract phase ---
@test "the contract phase's cell0 pass is documented" {
  assert_file_contains_fixed "the _cell0 connection rewrite is documented" \
    "$UPGRADE_DOC" '_cell0'
}
