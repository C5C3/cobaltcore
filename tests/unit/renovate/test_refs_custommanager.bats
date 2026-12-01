#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json has the test-refs.yaml (PyPI) customManager:
#   - a customManagers entry targeting releases/<release>/test-refs.yaml
#     whose matchStrings regex extracts (depName, x.y.z) per PyPI pin
#   - datasource=pypi, versioning=pep440 (distinct from source-refs.yaml)
#   - a paired packageRule set that disables majors and automerges minor/patch
#     with minimumReleaseAge=3 days
#
# Usage: bin/bats tests/unit/renovate/test_refs_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
TEST_REFS_FILE="$PROJECT_ROOT/releases/2026.1/test-refs.yaml"

@test "test-refs.yaml customManager uses datasource=pypi, versioning=pep440" {
  require_tool jq

  local entry
  entry="$(jq -c '.customManagers[]
    | select((.managerFilePatterns // []) | join(",") | contains("test-refs"))' \
    "$RENOVATE_FILE")"

  if [ -z "$entry" ]; then
    fail "no customManagers entry targeting releases/*/test-refs.yaml"
  fi

  assert_eq "test-refs customManager.datasourceTemplate is pypi" \
    "pypi" \
    "$(jq -r '.datasourceTemplate' <<<"$entry")"
  assert_eq "test-refs customManager.versioningTemplate is pep440" \
    "pep440" \
    "$(jq -r '.versioningTemplate' <<<"$entry")"
  assert_eq "test-refs customManager has a depName capture (no fixed depNameTemplate)" \
    "null" \
    "$(jq -r '.depNameTemplate // "null"' <<<"$entry")"
}

@test "test-refs.yaml regex captures tempest and keystone-tempest-plugin" {
  require_tool jq perl
  if [[ ! -f "$TEST_REFS_FILE" ]]; then
    skip "$TEST_REFS_FILE missing"
  fi

  local entry match_string
  entry="$(jq -c '.customManagers[]
    | select((.managerFilePatterns // []) | join(",") | contains("test-refs"))' \
    "$RENOVATE_FILE")"
  match_string="$(jq -r '.matchStrings[0]' <<<"$entry")"

  local captured
  captured="$(REGEX="$match_string" FILE="$TEST_REFS_FILE" perl -e '
    my $re = $ENV{REGEX};
    local $/; open my $fh, "<", $ENV{FILE} or die $!;
    my $content = <$fh>;
    my @hits;
    while ($content =~ /$re/gm) { push @hits, $+{depName} . "=" . $+{currentValue}; }
    print join("\n", @hits);
  ')"

  assert_contains "regex captures tempest from test-refs.yaml" \
    "$captured" "tempest="
  assert_contains "regex captures keystone-tempest-plugin from test-refs.yaml" \
    "$captured" "keystone-tempest-plugin="
}

@test "packageRules disable major test-refs bumps, automerge minor/patch" {
  require_tool jq

  local major_rule minor_rule
  major_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("releases/**/test-refs.yaml")) != null
        and (((.matchUpdateTypes // []) | index("major")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  minor_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("releases/**/test-refs.yaml")) != null
        and (((.matchUpdateTypes // []) | index("minor")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule scoping major updates for releases/**/test-refs.yaml"
  else
    assert_eq "major test-refs updates are disabled" \
      "false" \
      "$(jq -r '.enabled' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule scoping minor/patch updates for test-refs.yaml"
  fi

  assert_eq "minor/patch test-refs updates are automerged" \
    "true" \
    "$(jq -r '.automerge' <<<"$minor_rule")"
  assert_eq "minor/patch test-refs rule waits minimumReleaseAge=3 days" \
    "3 days" \
    "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
  assert_contains "minor/patch test-refs rule groupName mentions PyPI" \
    "$(jq -r '.groupName' <<<"$minor_rule")" \
    "PyPI"
}

# neutron-tempest-plugin 3.3.0 ships scenario modules that import
# neutron_lib.services.pvlan, and the 2026.1 upper-constraints.txt pins
# neutron-lib===3.24.0, which has no such module. The image still builds
# (the plugin only asks for neutron-lib>=3.23.0), but stestr imports every
# plugin module during discovery, so every 2026.1 tempest leg exits 100 with
# zero tests run. Without a hold Renovate proposes 3.3.0 again.
@test "neutron-tempest-plugin stays below 3.3.0 for 2026.1" {
  require_tool jq

  local hold_rule pin
  hold_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("releases/2026.1/test-refs.yaml")) != null
        and (((.matchPackageNames // []) | index("neutron-tempest-plugin")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$hold_rule" ]; then
    fail "no packageRule holds neutron-tempest-plugin for releases/2026.1/test-refs.yaml"
  fi

  assert_eq "the 2026.1 neutron-tempest-plugin rule allows only versions below 3.3.0" \
    "<3.3.0" \
    "$(jq -r '.allowedVersions' <<<"$hold_rule")"
  assert_eq "the hold does not disable the pin" \
    "null" \
    "$(jq -r '.enabled // "null"' <<<"$hold_rule")"

  pin="$(awk -F'"' '/^neutron-tempest-plugin:/ {print $2; exit}' \
    "$PROJECT_ROOT/releases/2026.1/test-refs.yaml")"
  if [[ "$pin" =~ ^3\.[0-2]\.[0-9]+$ ]]; then
    check_passed "releases/2026.1/test-refs.yaml pins neutron-tempest-plugin below 3.3.0 ($pin)"
  else
    fail "releases/2026.1/test-refs.yaml pins neutron-tempest-plugin '$pin', outside the range the hold allows"
  fi
}
