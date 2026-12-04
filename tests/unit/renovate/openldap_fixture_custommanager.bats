#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json declares a customManagers entry that targets the
# docker-test-openldap image pin in the ldap-domain-backend e2e fixture,
# plus the paired packageRules:
#   - the docker-datasource matchStrings regex captures the current image's
#     depName, tag (currentValue) AND digest (currentDigest)
#   - packageRules disable major bumps and automerge minor/patch/digest with a
#     3-day minimumReleaseAge (mirroring the registry pull-through cache
#     pattern)
#
# This is the regression test the check-renovate-coverage skill requires for
# every customManager. It does NOT run renovate-config-validator itself — the
# sibling fluxoperator_custommanager.bats already exercises that
# authoritative gate over the whole file.
#
# Usage: bin/bats tests/unit/renovate/openldap_fixture_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
FIXTURE_FILE="$PROJECT_ROOT/tests/e2e/keystone/ldap-domain-backend/00-openldap.yaml"

OPENLDAP_PACKAGE="ghcr.io/rroemhild/docker-test-openldap"
FIXTURE_PATH="tests/e2e/keystone/ldap-domain-backend/00-openldap.yaml"

# bats sets errexit but not pipefail. Without it, a jq or grep that fails in
# front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# --- Test 1: customManager targets the fixture and captures depName/tag/digest ---
@test "customManagers regex captures the openldap fixture depName/tag/digest" {
  require_tool jq

  # The openldap-fixture manager is the docker-datasource customManager on
  # the ldap-domain-backend fixture file.
  local entry
  entry="$(jq -c '.customManagers[]
    | select(.datasourceTemplate == "docker")
    | select((.managerFilePatterns // []) | join(",") | contains("ldap-domain-backend"))' \
    "$RENOVATE_FILE")"

  if [ -z "$entry" ]; then
    fail "no docker-datasource customManagers entry for $FIXTURE_PATH"
  fi

  assert_eq "customManagers.datasourceTemplate is docker" \
    "docker" "$(jq -r '.datasourceTemplate' <<<"$entry")"

  local patterns
  patterns="$(jq -r '.managerFilePatterns | join(",")' <<<"$entry")"
  assert_contains "managerFilePatterns targets the fixture file" "$patterns" "ldap-domain-backend"

  require_tool perl

  local line match_string
  line="$(grep -E 'image: ghcr\.io/rroemhild/docker-test-openldap' "$FIXTURE_FILE" | sed -n 1p)"
  match_string="$(jq -r '.matchStrings[0]' <<<"$entry")"
  assert_not_empty "openldap image line present in the fixture" "$line"

  # Confirm the matchStrings regex captures depName/currentValue/currentDigest
  # from the actual line (perl speaks the same PCRE named-group syntax Renovate
  # uses for the regex customManager).
  local captured
  captured="$(REGEX="$match_string" LINE="$line" perl -e '
    my $re = $ENV{REGEX}; my $l = $ENV{LINE};
    if ($l =~ /$re/) {
      print "depName=$+{depName}\n";
      print "currentValue=$+{currentValue}\n";
      print "currentDigest=$+{currentDigest}\n";
    }
  ')"

  assert_contains "regex captures the depName" "$captured" "depName=${OPENLDAP_PACKAGE}"
  assert_contains "regex captures the tag as currentValue" "$captured" "currentValue="
  assert_contains "regex captures the sha256 digest" "$captured" "currentDigest=sha256:"
}

# --- Test 2: packageRules disable major, automerge minor/patch/digest ---
@test "packageRules disable major bumps and automerge minor/patch/digest" {
  require_tool jq

  local major_rule minor_rule
  major_rule="$(jq -c --arg p "$OPENLDAP_PACKAGE" --arg f "$FIXTURE_PATH" '.packageRules[]
    | select(((.matchPackageNames // []) | index($p)) != null
             and ((.matchFileNames // []) | index($f)) != null
             and ((.matchUpdateTypes // []) | index("major")) != null)' "$RENOVATE_FILE" | sed -n 1p)"
  minor_rule="$(jq -c --arg p "$OPENLDAP_PACKAGE" --arg f "$FIXTURE_PATH" '.packageRules[]
    | select(((.matchPackageNames // []) | index($p)) != null
             and ((.matchFileNames // []) | index($f)) != null
             and ((.matchUpdateTypes // []) | index("minor")) != null)' "$RENOVATE_FILE" | sed -n 1p)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule scoping major updates for the openldap fixture image"
  else
    assert_eq "major openldap fixture image updates are disabled" \
      "false" "$(jq -r '.enabled' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule scoping minor/patch updates for the openldap fixture image"
  fi

  assert_eq "minor/patch openldap fixture image updates are automerged" \
    "true" "$(jq -r '.automerge' <<<"$minor_rule")"
  assert_eq "the rule also covers digest refreshes" \
    "true" "$(jq -r '(.matchUpdateTypes // []) | index("digest") != null' <<<"$minor_rule")"
  assert_eq "minor/patch openldap fixture image rule waits minimumReleaseAge=3 days" \
    "3 days" "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
}

# --- Test 3: every openldap fixture is Renovate-covered ---
# The openldap pin is duplicated across e2e suites. A new suite that copies the
# fixture but is not added to the customManager + packageRules silently stops
# receiving digest refreshes, so enumerate every fixture path here.
@test "every openldap fixture path is covered by the customManager and packageRules" {
  require_tool jq

  local fixtures
  fixtures="$(cd "$PROJECT_ROOT" && grep -rl 'image: ghcr\.io/rroemhild/docker-test-openldap' tests/ | sort)"
  assert_not_empty "at least one openldap fixture exists" "$fixtures"

  local entry patterns f
  entry="$(jq -c '.customManagers[]
    | select((.managerFilePatterns // []) | join(",") | contains("openldap"))' "$RENOVATE_FILE" | sed -n 1p)"
  # managerFilePatterns are Renovate regexes ("/path/to/file\\.yaml$/"), so
  # drop the backslash escapes before matching the plain fixture paths.
  patterns="$(jq -r '.managerFilePatterns | join(",")' <<<"$entry" | tr -d '\\\\')"

  while IFS= read -r f; do
    [ -n "$f" ] || continue
    soft assert_contains "customManager covers $f" "$patterns" "$f"
    local rules
    rules="$(jq -r --arg p "$OPENLDAP_PACKAGE" --arg f "$f" '[.packageRules[]
      | select(((.matchPackageNames // []) | index($p)) != null
               and ((.matchFileNames // []) | index($f)) != null)] | length' "$RENOVATE_FILE")"
    soft assert_eq "packageRules cover $f (major + minor/patch)" "2" "$rules"
  done <<<"$fixtures"
}
