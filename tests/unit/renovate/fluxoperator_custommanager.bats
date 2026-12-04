#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json declares a customManagers entry that targets the
# FLUX_OPERATOR_VERSION constant in hack/deploy-infra.sh and
# hack/deploy-mgmt-cluster.sh, plus the paired packageRules that mirror the
# OpenStack tags rule
#   - renovate.json validates via `renovate-config-validator`
#   - the matchStrings regex captures the current FLUX_OPERATOR_VERSION value
#     in both files, and the two pins are equal (the two clusters of the
#     two-cluster devstack bootstrap the same flux-operator)
#   - packageRules disable major bumps and automerge minor/patch with a
#     3-day minimumReleaseAge, and scope both files
# Usage: bin/bats tests/unit/renovate/fluxoperator_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"

# Pin the validator: test-shell also runs on the push runs for main and
# v* tags, so `renovate@latest` would fetch and execute an unreviewed
# Renovate release inside the release pipeline, and a breaking release
# would turn main red at a commit that changed nothing. Bumped by the
# renovatebot/renovate customManagers entry in renovate.json, whose
# packageRule never automerges — the run below is the only check that
# exercises the new release, so a bump must not approve itself. This is
# the single pin in the suite; the sibling tests deliberately do not
# repeat the validator run (and therefore not the constant either).
RENOVATE_VALIDATOR_VERSION="44.8.0"
DEPLOY_INFRA_FILE="$PROJECT_ROOT/hack/deploy-infra.sh"
DEPLOY_MGMT_FILE="$PROJECT_ROOT/hack/deploy-mgmt-cluster.sh"

# bats sets errexit but not pipefail. Without it, a jq or grep that fails in
# front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# --- Test 1: renovate.json passes renovate-config-validator ---
@test "renovate.json validates via renovate-config-validator" {
  require_tool npx

  local output status=0
  output="$(cd "$PROJECT_ROOT" && npx --yes --package "renovate@${RENOVATE_VALIDATOR_VERSION}" -- \
    renovate-config-validator renovate.json 2>&1)" || status=$?

  if [ "$status" -ne 0 ]; then
    head -40 <<<"$output"
    fail "renovate-config-validator rejected renovate.json"
  fi
  check_passed "renovate-config-validator accepted renovate.json"
}

# --- Test 2: customManager targets hack/deploy-infra.sh and captures the
#             current FLUX_OPERATOR_VERSION value ---
@test "customManagers regex matches FLUX_OPERATOR_VERSION in the deploy scripts" {
  require_tool jq

  # Locate the flux-operator customManagers entry — identified by the
  # hack/deploy-infra.sh managerFilePatterns so the assertions don't
  # collide with the deploy/bases/devstack/base/flux-web.yaml entry that
  # shares the controlplaneio-fluxcd/flux-operator packageNameTemplate.
  local entry
  entry="$(jq -c '.customManagers[]
    | select(.packageNameTemplate == "controlplaneio-fluxcd/flux-operator")
    | select((.managerFilePatterns // []) | join(",") | contains("hack/deploy-infra"))' \
    "$RENOVATE_FILE")"

  if [ -z "$entry" ]; then
    fail "no customManagers entry with packageNameTemplate=controlplaneio-fluxcd/flux-operator"
  fi

  assert_eq "customManagers.datasourceTemplate is github-releases" \
    "github-releases" \
    "$(jq -r '.datasourceTemplate' <<<"$entry")"

  assert_eq "customManagers.versioningTemplate is semver" \
    "semver" \
    "$(jq -r '.versioningTemplate' <<<"$entry")"

  # managerFilePatterns must target both deploy scripts (regex form uses
  # leading/trailing slashes per Renovate's convention). The management cluster
  # of the two-cluster devstack bootstraps its own flux-operator from
  # hack/deploy-mgmt-cluster.sh, so a pattern covering only hack/deploy-infra.sh
  # would leave that pin behind on every bump.
  local patterns
  patterns="$(jq -r '.managerFilePatterns | join(",")' <<<"$entry")"
  assert_contains "managerFilePatterns targets hack/deploy-infra.sh" \
    "$patterns" "deploy-infra"
  assert_contains "managerFilePatterns targets hack/deploy-mgmt-cluster.sh" \
    "$patterns" "deploy-mgmt-cluster"

  # Extract the FLUX_OPERATOR_VERSION line verbatim, strip the quotes, and
  # confirm the matchStrings regex captures the same value via Perl (which
  # speaks the same PCRE-style named-group syntax Renovate uses).
  require_tool perl

  local match_string
  match_string="$(jq -r '.matchStrings[0]' <<<"$entry")"

  local file expected_value line captured
  for file in "$DEPLOY_INFRA_FILE" "$DEPLOY_MGMT_FILE"; do
    expected_value="$(grep -E '^FLUX_OPERATOR_VERSION=' "$file" \
      | sed -n 1p | sed -E 's/^FLUX_OPERATOR_VERSION="([^"]+)".*/\1/')"
    soft assert_not_empty "FLUX_OPERATOR_VERSION line present in ${file##*/}" \
      "$expected_value"

    line="$(grep -E '^FLUX_OPERATOR_VERSION=' "$file" | sed -n 1p)"

    captured="$(REGEX="$match_string" LINE="$line" perl -e '
      my $re = $ENV{REGEX};
      my $line = $ENV{LINE};
      if ($line =~ /$re/) {
        print $+{currentValue} // "";
      }
    ')"

    soft assert_eq "matchStrings regex captures the FLUX_OPERATOR_VERSION value in ${file##*/}" \
      "$expected_value" "$captured"
  done
}

# --- Test 3: packageRules mirror the OpenStack pattern — disable major,
#             automerge minor/patch with minimumReleaseAge=3 days
#             ---
@test "packageRules disable major bumps and automerge minor/patch" {
  require_tool jq

  # A packageRule matches this custom manager if it scopes via matchPackageNames
  # or matchDepNames containing the flux-operator, or via matchFileNames on
  # hack/deploy-infra.sh. Select rules that reference the flux-operator
  # explicitly so we don't accidentally pick up the OpenStack rule.
  local major_rule minor_rule
  major_rule="$(jq -c '.packageRules[]
    | select(
        (((.matchPackageNames // []) | index("controlplaneio-fluxcd/flux-operator")) != null
         or ((.matchDepNames    // []) | index("controlplaneio-fluxcd/flux-operator")) != null
         or ((.matchFileNames   // []) | index("hack/deploy-infra.sh")) != null)
        and (((.matchUpdateTypes // []) | index("major")) != null)
      )' "$RENOVATE_FILE" | sed -n 1p)"

  minor_rule="$(jq -c '.packageRules[]
    | select(
        (((.matchPackageNames // []) | index("controlplaneio-fluxcd/flux-operator")) != null
         or ((.matchDepNames    // []) | index("controlplaneio-fluxcd/flux-operator")) != null
         or ((.matchFileNames   // []) | index("hack/deploy-infra.sh")) != null)
        and (((.matchUpdateTypes // []) | index("minor")) != null)
      )' "$RENOVATE_FILE" | sed -n 1p)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule scoping major updates for flux-operator"
  else
    assert_eq "major flux-operator updates are disabled" \
      "false" \
      "$(jq -r '.enabled' <<<"$major_rule")"
    # A rule scoped by matchFileNames applies to the files it lists and to no
    # others, so the second deploy script has to be listed on both rules: left
    # out, its pin would take major bumps and skip the automerge group.
    assert_eq "the major rule scopes hack/deploy-mgmt-cluster.sh" \
      "true" \
      "$(jq -r '(.matchFileNames // []) | index("hack/deploy-mgmt-cluster.sh") != null' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule scoping minor/patch updates for flux-operator"
  fi

  assert_eq "minor/patch flux-operator updates are automerged" \
    "true" \
    "$(jq -r '.automerge' <<<"$minor_rule")"
  assert_eq "minor/patch flux-operator updates carry matchUpdateTypes=patch" \
    "true" \
    "$(jq -r '(.matchUpdateTypes // []) | index("patch") != null' <<<"$minor_rule")"
  assert_eq "minor/patch flux-operator rule waits minimumReleaseAge=3 days" \
    "3 days" \
    "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
  assert_eq "the minor/patch rule scopes hack/deploy-mgmt-cluster.sh" \
    "true" \
    "$(jq -r '(.matchFileNames // []) | index("hack/deploy-mgmt-cluster.sh") != null' <<<"$minor_rule")"
}
