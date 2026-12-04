#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json declares a customManagers entry that targets the
# quay.io/keycloak/keycloak image pin in the oidc-federation e2e fixture
# (and its chaos-suite sibling),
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
# Usage: bin/bats tests/unit/renovate/keycloak_fixture_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
FIXTURE_FILE="$PROJECT_ROOT/tests/e2e/keystone/oidc-federation/00-keycloak.yaml"

KEYCLOAK_PACKAGE="quay.io/keycloak/keycloak"
FIXTURE_PATH="tests/e2e/keystone/oidc-federation/00-keycloak.yaml"

# bats sets errexit but not pipefail. Without it, a jq or grep that fails in
# front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# --- Test 1: customManager targets the fixture and captures depName/tag/digest ---
@test "customManagers regex captures the keycloak fixture depName/tag/digest" {
  require_tool jq

  # The keycloak-fixture manager is the docker-datasource customManager on
  # the oidc-federation fixture file (shared with the chaos-suite sibling).
  local entry
  entry="$(jq -c '.customManagers[]
    | select(.datasourceTemplate == "docker")
    | select((.managerFilePatterns // []) | join(",") | contains("oidc-federation"))' \
    "$RENOVATE_FILE")"

  if [ -z "$entry" ]; then
    fail "no docker-datasource customManagers entry for $FIXTURE_PATH"
  fi

  assert_eq "customManagers.datasourceTemplate is docker" \
    "docker" "$(jq -r '.datasourceTemplate' <<<"$entry")"

  local patterns
  patterns="$(jq -r '.managerFilePatterns | join(",")' <<<"$entry")"
  assert_contains "managerFilePatterns targets the fixture file" "$patterns" "oidc-federation"

  require_tool perl

  local line match_string
  line="$(grep -E 'image: quay\.io/keycloak/keycloak' "$FIXTURE_FILE" | sed -n 1p)"
  match_string="$(jq -r '.matchStrings[0]' <<<"$entry")"
  assert_not_empty "keycloak image line present in the fixture" "$line"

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

  assert_contains "regex captures the depName" "$captured" "depName=${KEYCLOAK_PACKAGE}"
  assert_contains "regex captures the tag as currentValue" "$captured" "currentValue="
  assert_contains "regex captures the sha256 digest" "$captured" "currentDigest=sha256:"
}

# --- Test 2: packageRules disable major, automerge minor/patch/digest ---
@test "packageRules disable major bumps and automerge minor/patch/digest" {
  require_tool jq

  local major_rule minor_rule
  major_rule="$(jq -c --arg p "$KEYCLOAK_PACKAGE" --arg f "$FIXTURE_PATH" '.packageRules[]
    | select(((.matchPackageNames // []) | index($p)) != null
             and ((.matchFileNames // []) | index($f)) != null
             and ((.matchUpdateTypes // []) | index("major")) != null)' "$RENOVATE_FILE" | sed -n 1p)"
  minor_rule="$(jq -c --arg p "$KEYCLOAK_PACKAGE" --arg f "$FIXTURE_PATH" '.packageRules[]
    | select(((.matchPackageNames // []) | index($p)) != null
             and ((.matchFileNames // []) | index($f)) != null
             and ((.matchUpdateTypes // []) | index("minor")) != null)' "$RENOVATE_FILE" | sed -n 1p)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule scoping major updates for the keycloak fixture image"
  else
    assert_eq "major keycloak fixture image updates are disabled" \
      "false" "$(jq -r '.enabled' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule scoping minor/patch updates for the keycloak fixture image"
  fi

  assert_eq "minor/patch keycloak fixture image updates are automerged" \
    "true" "$(jq -r '.automerge' <<<"$minor_rule")"
  assert_eq "the rule also covers digest refreshes" \
    "true" "$(jq -r '(.matchUpdateTypes // []) | index("digest") != null' <<<"$minor_rule")"
  assert_eq "minor/patch keycloak fixture image rule waits minimumReleaseAge=3 days" \
    "3 days" "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
}

# --- Test 3: every keycloak fixture is Renovate-covered ---
# The keycloak pin is duplicated across e2e suites. A new suite that copies the
# fixture but is not added to the customManager + packageRules silently stops
# receiving digest refreshes, so enumerate every fixture path here.
@test "every keycloak fixture path is covered by the customManager and packageRules" {
  require_tool jq

  local fixtures
  fixtures="$(cd "$PROJECT_ROOT" && grep -rl 'image: quay\.io/keycloak/keycloak' tests/ | sort)"
  assert_not_empty "at least one keycloak fixture exists" "$fixtures"

  local entry patterns f
  entry="$(jq -c '.customManagers[]
    | select((.managerFilePatterns // []) | join(",") | contains("keycloak"))' "$RENOVATE_FILE" | sed -n 1p)"
  # managerFilePatterns are Renovate regexes ("/path/to/file\\.yaml$/"), so
  # drop the backslash escapes before matching the plain fixture paths.
  patterns="$(jq -r '.managerFilePatterns | join(",")' <<<"$entry" | tr -d '\\\\')"

  while IFS= read -r f; do
    [ -n "$f" ] || continue
    soft assert_contains "customManager covers $f" "$patterns" "$f"
    local rules
    rules="$(jq -r --arg p "$KEYCLOAK_PACKAGE" --arg f "$f" '[.packageRules[]
      | select(((.matchPackageNames // []) | index($p)) != null
               and ((.matchFileNames // []) | index($f)) != null)] | length' "$RENOVATE_FILE")"
    soft assert_eq "packageRules cover $f (major + minor/patch)" "2" "$rules"
  done <<<"$fixtures"
}
