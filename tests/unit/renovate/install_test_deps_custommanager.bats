#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json has customManagers for the four tool pins in
# hack/install-test-deps.sh CHAINSAW_VERSION, FLUX_VERSION,
# KIND_VERSION, KUBECTL_VERSION.
#
# For each, assert:
#   - a customManager exists with packageNameTemplate matching the expected
#     GitHub org/repo
#   - its matchStrings regex captures the current literal in the script
#   - a paired packageRule disables majors
#
# Usage: bin/bats tests/unit/renovate/install_test_deps_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
INSTALL_FILE="$PROJECT_ROOT/hack/install-test-deps.sh"

# Map: tool_var → expected packageName
TOOLS=(
  "CHAINSAW_VERSION:kyverno/chainsaw"
  "FLUX_VERSION:fluxcd/flux2"
  "KIND_VERSION:kubernetes-sigs/kind"
  "KUBECTL_VERSION:kubernetes/kubernetes"
)

@test "every install-test-deps.sh pin has a customManager whose regex matches" {
  require_tool jq perl
  if [[ ! -f "$INSTALL_FILE" ]]; then
    skip "$INSTALL_FILE missing"
  fi

  local pair tool_var pkg_name entry match_string captured
  for pair in "${TOOLS[@]}"; do
    tool_var="${pair%%:*}"
    pkg_name="${pair##*:}"

    # A jq or Perl that fails leaves its value empty. The check after it
    # reports the entry, and the loop goes on.
    entry="$(jq -c --arg pkg "$pkg_name" '.customManagers[]
      | select(.packageNameTemplate == $pkg
               and ((.managerFilePatterns // []) | join(",") | contains("install-test-deps")))' \
      "$RENOVATE_FILE")" || true

    if [ -z "$entry" ]; then
      soft fail "no customManager for ${tool_var} → ${pkg_name}"
      continue
    fi

    match_string="$(jq -r '.matchStrings[0]' <<<"$entry")" || true
    captured="$(REGEX="$match_string" FILE="$INSTALL_FILE" perl -e '
      my $re = $ENV{REGEX};
      local $/; open my $fh, "<", $ENV{FILE} or die $!;
      my $content = <$fh>;
      if ($content =~ /$re/) { print $+{currentValue} // ""; }
    ')" || true

    if [ -n "$captured" ]; then
      check_passed "${tool_var} → ${pkg_name} regex captures ${captured}"
    else
      soft fail "${tool_var} → ${pkg_name} regex did not match install-test-deps.sh"
    fi
  done
}

@test "packageRule disables major updates for install-test-deps tools" {
  require_tool jq

  local major_rule minor_rule
  major_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("hack/install-test-deps.sh")) != null
        and (((.matchUpdateTypes // []) | index("major")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  minor_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("hack/install-test-deps.sh")) != null
        and (((.matchUpdateTypes // []) | index("minor")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule disabling majors for install-test-deps.sh"
  else
    assert_eq "major install-test-deps updates are disabled" \
      "false" \
      "$(jq -r '.enabled' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule for minor/patch install-test-deps updates"
  fi

  assert_eq "minor/patch install-test-deps updates are automerged" \
    "true" \
    "$(jq -r '.automerge' <<<"$minor_rule")"
  assert_eq "minor/patch install-test-deps rule waits minimumReleaseAge=3 days" \
    "3 days" \
    "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
}
