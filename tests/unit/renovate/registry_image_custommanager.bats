#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json declares a customManagers entry that targets the
# REGISTRY_CACHE_IMAGE pin in hack/deploy-infra.sh (#564), plus the paired
# packageRules:
#   - the docker-datasource matchStrings regex captures the current image's
#     depName, tag (currentValue) AND digest (currentDigest)
#   - packageRules disable major bumps and automerge minor/patch/digest with a
#     3-day minimumReleaseAge (mirroring the flux-operator pattern)
#
# This is the regression test the check-renovate-coverage skill (R6) requires
# for every customManager. It does NOT run renovate-config-validator itself —
# the sibling fluxoperator_custommanager.bats already exercises that
# authoritative gate over the whole file.
#
# Usage: bin/bats tests/unit/renovate/registry_image_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
DEPLOY_INFRA_FILE="$PROJECT_ROOT/hack/deploy-infra.sh"

# The distribution-registry image is a bare Docker Hub official image, so its
# Renovate depName/packageName is just "registry" (matching the repo's existing
# bare-image matchers like "golang" / "ubuntu").
CACHE_PACKAGE="registry"

# bats sets errexit but not pipefail. Without it, a jq or grep that fails in
# front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# --- Test 1: customManager targets deploy-infra.sh and captures depName/tag/digest ---
@test "customManagers regex captures the REGISTRY_CACHE_IMAGE depName/tag/digest" {
  require_tool jq

  # The registry-cache manager is the docker-datasource customManager on
  # deploy-infra.sh.
  local entry
  entry="$(jq -c '.customManagers[]
    | select(.datasourceTemplate == "docker")
    | select((.managerFilePatterns // []) | join(",") | contains("deploy-infra"))' \
    "$RENOVATE_FILE")"

  if [ -z "$entry" ]; then
    fail "no docker-datasource customManagers entry for hack/deploy-infra.sh"
  fi

  assert_eq "customManagers.datasourceTemplate is docker" \
    "docker" "$(jq -r '.datasourceTemplate' <<<"$entry")"

  local patterns
  patterns="$(jq -r '.managerFilePatterns | join(",")' <<<"$entry")"
  assert_contains "managerFilePatterns targets hack/deploy-infra.sh" "$patterns" "deploy-infra"

  require_tool perl

  local line match_string
  line="$(grep -E '^REGISTRY_CACHE_IMAGE=' "$DEPLOY_INFRA_FILE" | sed -n 1p)"
  match_string="$(jq -r '.matchStrings[0]' <<<"$entry")"
  assert_not_empty "REGISTRY_CACHE_IMAGE line present in hack/deploy-infra.sh" "$line"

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

  assert_contains "regex captures the depName" "$captured" "depName=${CACHE_PACKAGE}"
  assert_contains "regex captures the tag as currentValue" "$captured" "currentValue="
  assert_contains "regex captures the sha256 digest" "$captured" "currentDigest=sha256:"
}

# --- Test 2: packageRules disable major, automerge minor/patch/digest ---
@test "packageRules disable major bumps and automerge minor/patch/digest" {
  require_tool jq

  local major_rule minor_rule
  major_rule="$(jq -c --arg p "$CACHE_PACKAGE" '.packageRules[]
    | select(((.matchPackageNames // []) | index($p)) != null
             and ((.matchFileNames // []) | index("hack/deploy-infra.sh")) != null
             and ((.matchUpdateTypes // []) | index("major")) != null)' "$RENOVATE_FILE" | sed -n 1p)"
  minor_rule="$(jq -c --arg p "$CACHE_PACKAGE" '.packageRules[]
    | select(((.matchPackageNames // []) | index($p)) != null
             and ((.matchFileNames // []) | index("hack/deploy-infra.sh")) != null
             and ((.matchUpdateTypes // []) | index("minor")) != null)' "$RENOVATE_FILE" | sed -n 1p)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule scoping major updates for the ${CACHE_PACKAGE} cache image"
  else
    assert_eq "major registry-cache image updates are disabled" \
      "false" "$(jq -r '.enabled' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule scoping minor/patch updates for the ${CACHE_PACKAGE} cache image"
  fi

  assert_eq "minor/patch registry-cache image updates are automerged" \
    "true" "$(jq -r '.automerge' <<<"$minor_rule")"
  assert_eq "the rule also covers digest refreshes" \
    "true" "$(jq -r '(.matchUpdateTypes // []) | index("digest") != null' <<<"$minor_rule")"
  assert_eq "minor/patch registry-cache image rule waits minimumReleaseAge=3 days" \
    "3 days" "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
}
