#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that no Markdown page under DOCS_DIR (outside .vitepress/) holds a
# merge conflict marker: a line that starts with seven `<` or seven `>`
# followed by a space. The `<<<` code imports have three and do not match.
# Each hit names the file and line.
#
# DOCS_DIR overrides the scanned tree.
#
# Usage: bin/bats tests/unit/docs/no_conflict_markers.bats

load '../../lib/bats/common'

DOCS_DIR="${DOCS_DIR:-$PROJECT_ROOT/docs}"

setup_file() {
  [[ -d "$DOCS_DIR" ]] || fail "$DOCS_DIR does not exist"
  [[ -n "$(find "$DOCS_DIR" -path "$DOCS_DIR/.vitepress" -prune -o -type f -name '*.md' -print -quit)" ]] ||
    fail "no markdown files found under $DOCS_DIR"
}

# --- Test 1: no conflict markers under DOCS_DIR ---
test_no_conflict_markers() {
  echo "Test: no Markdown page under $DOCS_DIR holds a conflict marker"
  local hits hit file rest
  hits="$(find "$DOCS_DIR" -path "$DOCS_DIR/.vitepress" -prune -o -type f -name '*.md' \
    -exec grep -HnE '^(<{7}|>{7}) ' {} + || true)"
  if [[ -z "$hits" ]]; then
    check_passed "no conflict markers"
    return
  fi
  while IFS= read -r hit; do
    file="${hit%%:*}"
    rest="${hit#*:}"
    soft fail "conflict marker in ${file#"$DOCS_DIR"/}:${rest%%:*}"
  done <<<"$hits"
}

# The function stays, with the echo of its name, and is registered: as an
# @test block, git would no longer see this file as a rename of its old
# script (below 50 percent similarity).
bats_test_function --description "no Markdown page under docs holds a conflict marker" -- test_no_conflict_markers
