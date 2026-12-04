#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Enforce the guide↔suite coupling contract per guide under docs/guides/:
#
#   (a) a "## Prerequisites" heading exists;
#   (b) its section contains a "::: info Devstack" container;
#   (c) that container names exactly one Getting-Started tutorial
#       ("](../quick-start..." / "](../../quick-start..." for guides in a
#       service subdirectory) and holds at least one ```bash fence with the
#       devstack bring-up command;
#   (d) a "## Tested by" heading exists;
#   (e) the "## Tested by" section names at least one suite via
#       "chainsaw test --test-dir tests/...", and every referenced suite
#       directory resolves to a real chainsaw-test.yaml;
#   (f) every VitePress code-import ("<<< ../...", relative to the guide) in
#       the guide resolves to a file that exists, and when a "#region" is
#       named the fixture carries the matching "# region <name>" /
#       "# endregion <name>" markers.
#
# VitePress does not fail the build on a dead snippet path, so (e) and (f) are
# the enforcing gate for the tested-by references and the code-import wiring.
# This check is purely structural (headings, containers, paths) — it makes no
# assertions on the guides' prose.
#
# Each guide is one test, named by its path, so a contributor runs the test of
# the guide they changed with --filter.
#
# Usage: bin/bats tests/unit/docs/guide_devstack_and_tested_by.bats
#   GUIDES_DIR=<dir> overrides the directory of the guides.

load '../../lib/bats/common'
load '../../lib/bats/markdown'

GUIDES_DIR="${GUIDES_DIR:-$PROJECT_ROOT/docs/guides}"

# Body of the first "::: info Devstack" container, including the opening and
# closing fence lines, up to the first line that is exactly ":::".
devstack_container() {
  local file="$1"
  awk '
    /^::: info Devstack/ { f = 1; print; next }
    f && /^:::[[:space:]]*$/ { print; exit }
    f { print }
  ' "$file"
}

check_guide() {
  local file="$1"
  local name
  name="$(basename "$file")"
  echo "Guide: $name"

  # (a) Prerequisites heading.
  if ! grep -qE '^## Prerequisites[[:space:]]*$' "$file"; then
    fail "$name has no '## Prerequisites' heading"
  fi
  check_passed "$name has a '## Prerequisites' heading"

  local prereq devstack
  prereq="$(section_body "$file" "Prerequisites")"

  # (b) Devstack container inside Prerequisites.
  if [[ "$prereq" != *"::: info Devstack"* ]]; then
    fail "$name Prerequisites section has no '::: info Devstack' container"
  fi
  check_passed "$name Prerequisites has a '::: info Devstack' container"

  devstack="$(devstack_container "$file")"

  # (c1) Exactly one Getting-Started link in the devstack container. Count
  # occurrences (grep -o, one match per line) rather than matching lines, so a
  # second link on the same line cannot slip past.
  local link_count
  link_count="$(printf '%s\n' "$devstack" | grep -oE '\]\((\.\./)+quick-start' | wc -l | tr -d '[:space:]')"
  assert_eq "$name devstack names exactly one Getting-Started tutorial" \
    "1" "$link_count"

  # (c2) At least one bash bring-up fence in the devstack container.
  local bash_count
  bash_count="$(printf '%s\n' "$devstack" | grep -cE '^```bash' || true)"
  assert_gte "$name devstack holds a bash bring-up fence" "$bash_count" "1"

  # (d) Tested by heading.
  if ! grep -qE '^## Tested by[[:space:]]*$' "$file"; then
    fail "$name has no '## Tested by' heading"
  fi
  check_passed "$name has a '## Tested by' heading"

  # (e) Tested by names at least one resolvable suite.
  local tested paths
  tested="$(section_body "$file" "Tested by")"
  paths="$(printf '%s\n' "$tested" \
    | grep -oE 'chainsaw test --test-dir tests/[^ )]+' \
    | awk '{print $4}' | sed 's:/*$::')"
  if [[ -z "$paths" ]]; then
    fail "$name '## Tested by' has no 'chainsaw test --test-dir tests/...' invocation"
  else
    local p
    while IFS= read -r p; do
      [[ -z "$p" ]] && continue
      if [[ -f "$PROJECT_ROOT/$p/chainsaw-test.yaml" ]]; then
        check_passed "$name tested-by suite $p resolves"
      else
        soft fail "$name tested-by suite $p has no chainsaw-test.yaml"
      fi
    done <<< "$paths"
  fi

  # (f) Every code-import resolves (file + region markers).
  local spec importfile region
  while IFS= read -r spec; do
    [[ -z "$spec" ]] && continue
    spec="${spec#<<< }"
    importfile="$(realpath -m --relative-to="$PROJECT_ROOT" "$(dirname "$file")/${spec%%#*}")"
    if [[ ! -f "$PROJECT_ROOT/$importfile" ]]; then
      soft fail "$name code-import target $importfile does not exist"
      continue
    fi
    if [[ "$spec" == *"#"* ]]; then
      region="${spec#*#}"
      if grep -qE "^# region ${region}\$" "$PROJECT_ROOT/$importfile" \
        && grep -qE "^# endregion ${region}\$" "$PROJECT_ROOT/$importfile"; then
        check_passed "$name code-import $importfile#$region resolves with balanced markers"
      else
        soft fail "$name code-import $importfile#$region is missing '# region'/'# endregion $region' markers"
      fi
    else
      check_passed "$name code-import $importfile resolves (whole file)"
    fi
  done < <(grep -E '^<<< ' "$file")
}

# guides_present: the one test when there is no guide to register, which
# fails, since a file without a test would pass.
guides_present() {
  [[ -d "$GUIDES_DIR" ]] || fail "guides directory $GUIDES_DIR does not exist"
  fail "no guides found under $GUIDES_DIR"
}

# --- Run ---
guide_files=()
if [[ -d "$GUIDES_DIR" ]]; then
  shopt -s nullglob
  guide_files=("$GUIDES_DIR"/*.md "$GUIDES_DIR"/*/*.md)
  shopt -u nullglob
fi

if [[ "${#guide_files[@]}" -eq 0 ]]; then
  bats_test_function --description "docs/guides holds the guides" -- guides_present
else
  for guide in "${guide_files[@]}"; do
    bats_test_function --description "${guide#"$PROJECT_ROOT"/}" -- check_guide "$guide"
  done
fi
