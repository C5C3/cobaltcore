#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json has the source-refs.yaml customManager + packageRules
# described by (OpenStack release tag tracking):
#   - a customManagers entry targeting releases/<release>/source-refs.yaml
#     whose matchStrings regex extracts (depName, x.y.z) from every entry
#   - a paired packageRule set that disables majors and automerges minor/patch
#     with minimumReleaseAge=3 days, groupName="OpenStack upstream tags"
#
# The matchStrings regex is replayed with Perl, which speaks the same
# PCRE-style syntax Renovate uses.
#
# Schema validation of renovate.json via `renovate-config-validator`
# (which transitively pulls Renovate via npx) is intentionally NOT run
# from this per-feature test to keep local / CI loops fast: the validator
# fetches the Renovate package on every invocation and taking that hit
# once per feature touching renovate.json multiplies the cost linearly.
# The validation is centralised in the sibling
# tests/unit/renovate/fluxoperator_custommanager.bats, which runs
# against the same renovate.json file.
#
# Usage: bin/bats tests/unit/renovate/source_refs_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
SOURCE_REFS_FILE="$PROJECT_ROOT/releases/2026.1/source-refs.yaml"

# NOTE renovate-config-validator schema check is run by the sibling
# tests/unit/renovate/fluxoperator_custommanager.bats over the same
# renovate.json — see the header of this file.

@test "customManagers regex extracts (depName, x.y.z) from source-refs.yaml" {
  require_tool jq

  local entry
  entry="$(jq -c '.customManagers[]
    | select((.managerFilePatterns // []) | join(",") | contains("source-refs"))' \
    "$RENOVATE_FILE")"

  if [ -z "$entry" ]; then
    fail "no customManagers entry targeting releases/*/source-refs.yaml"
  fi

  assert_eq "customManagers.datasourceTemplate is git-tags" \
    "git-tags" \
    "$(jq -r '.datasourceTemplate' <<<"$entry")"

  assert_eq "customManagers.versioningTemplate is semver" \
    "semver" \
    "$(jq -r '.versioningTemplate' <<<"$entry")"

  assert_contains "customManagers.packageNameTemplate references opendev.org/openstack" \
    "$(jq -r '.packageNameTemplate' <<<"$entry")" \
    "opendev.org/openstack"

  require_tool perl
  if [[ ! -f "$SOURCE_REFS_FILE" ]]; then
    skip "$SOURCE_REFS_FILE missing"
  fi

  local match_string
  match_string="$(jq -r '.matchStrings[0]' <<<"$entry")"

  local captured_dep captured_ver
  captured_dep="$(REGEX="$match_string" FILE="$SOURCE_REFS_FILE" perl -e '
    my $re = $ENV{REGEX};
    local $/; open my $fh, "<", $ENV{FILE} or die $!;
    my $content = <$fh>;
    if ($content =~ /$re/m) { print $+{depName} // ""; }
  ')"
  captured_ver="$(REGEX="$match_string" FILE="$SOURCE_REFS_FILE" perl -e '
    my $re = $ENV{REGEX};
    local $/; open my $fh, "<", $ENV{FILE} or die $!;
    my $content = <$fh>;
    if ($content =~ /$re/m) { print $+{currentValue} // ""; }
  ')"

  assert_not_empty "matchStrings regex captures a depName from source-refs.yaml" \
    "$captured_dep"
  assert_not_empty "matchStrings regex captures an x.y.z currentValue" \
    "$captured_ver"
}

@test "packageRules disable major source-refs bumps, automerge minor/patch" {
  require_tool jq

  local major_rule minor_rule
  major_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("releases/**/source-refs.yaml")) != null
        and (((.matchUpdateTypes // []) | index("major")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  minor_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("releases/**/source-refs.yaml")) != null
        and (((.matchUpdateTypes // []) | index("minor")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule scoping major updates for releases/**/source-refs.yaml"
  else
    assert_eq "major source-refs updates are disabled" \
      "false" \
      "$(jq -r '.enabled' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule scoping minor/patch updates for source-refs.yaml"
  fi

  assert_eq "minor/patch source-refs updates are automerged" \
    "true" \
    "$(jq -r '.automerge' <<<"$minor_rule")"
  assert_eq "minor/patch source-refs updates carry matchUpdateTypes=patch" \
    "true" \
    "$(jq -r '(.matchUpdateTypes // []) | index("patch") != null' <<<"$minor_rule")"
  assert_eq "minor/patch source-refs rule waits minimumReleaseAge=3 days" \
    "3 days" \
    "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
  assert_eq "minor/patch source-refs rule groupName is 'OpenStack upstream tags'" \
    "OpenStack upstream tags" \
    "$(jq -r '.groupName' <<<"$minor_rule")"
}
