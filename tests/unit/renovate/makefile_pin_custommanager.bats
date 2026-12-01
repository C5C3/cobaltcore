#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json has a customManager covering the GOFUMPT_VERSION pin
# in the root Makefile (which must stay in sync with the workflow env var of
# the same name). The manager is shared with workflow files via a multi-entry
# managerFilePatterns array.
#
# Usage: bin/bats tests/unit/renovate/makefile_pin_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
MAKEFILE="$PROJECT_ROOT/Makefile"

@test "at least one customManager.managerFilePatterns covers the root Makefile" {
  require_tool jq

  local hit
  hit="$(jq -r '.customManagers[].managerFilePatterns[]?
    | select(test("/Makefile\\$/"))' "$RENOVATE_FILE" | head -1)"

  if [ -z "$hit" ]; then
    fail "no customManager.managerFilePatterns matches /Makefile\$/"
  fi
  check_passed "customManager covers Makefile via $hit"
}

@test "GOFUMPT_VERSION regex captures the literal in Makefile" {
  require_tool jq perl
  if [[ ! -f "$MAKEFILE" ]]; then
    skip "$MAKEFILE missing"
  fi

  local entry match_string captured expected
  entry="$(jq -c '.customManagers[]
    | select(.packageNameTemplate == "mvdan/gofumpt")' "$RENOVATE_FILE" | head -1)"

  if [ -z "$entry" ]; then
    fail "no customManager has packageNameTemplate=mvdan/gofumpt"
  fi

  match_string="$(jq -r '.matchStrings[0]' <<<"$entry")"
  captured="$(REGEX="$match_string" FILE="$MAKEFILE" perl -e '
    my $re = $ENV{REGEX};
    local $/; open my $fh, "<", $ENV{FILE} or die $!;
    my $content = <$fh>;
    if ($content =~ /$re/) { print $+{currentValue} // ""; }
  ')"
  expected="$(grep -E '^GOFUMPT_VERSION' "$MAKEFILE" | head -1 \
    | sed -E 's/.*(v[0-9]+\.[0-9]+\.[0-9]+).*/\1/')"

  assert_eq "GOFUMPT_VERSION regex captures the Makefile pin" \
    "$expected" "$captured"
}

@test "packageRule disables majors for mvdan/gofumpt across Makefile + workflows" {
  require_tool jq

  local major_rule minor_rule
  major_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchPackageNames // []) | index("mvdan/gofumpt")) != null
        and (((.matchUpdateTypes // []) | index("major")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  minor_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchPackageNames // []) | index("mvdan/gofumpt")) != null
        and (((.matchUpdateTypes // []) | index("minor")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule disables majors for mvdan/gofumpt"
  else
    assert_eq "major mvdan/gofumpt updates are disabled" \
      "false" \
      "$(jq -r '.enabled' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule for minor/patch mvdan/gofumpt updates"
  fi

  assert_eq "minor/patch mvdan/gofumpt updates are automerged" \
    "true" \
    "$(jq -r '.automerge' <<<"$minor_rule")"
}
