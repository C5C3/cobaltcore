#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json tracks the "rev" pin in
# images/openstack-hypervisor-operator/source.json as a digest of the
# upstream main branch, the way the K-ORC GitRepository commit is tracked.
#
# Asserts:
#   - exactly one customManager targets the pin file, with datasource
#     git-refs, currentValue main and the upstream repository URL as its dep
#     and package name
#   - its matchStrings regex matches the checked-in pin exactly once and
#     captures the commit hack/ci-resolve-hvo-commit.sh resolves
#   - a paired digest packageRule does NOT automerge: a pin move can leave the
#     patch under images/openstack-hypervisor-operator/patches/ unappliable,
#     and from #1142 on the lab's chart reference has to move with it. Every
#     upstream main commit is a new digest, so the rule batches them weekly
#     behind a 3-day cooldown. The PR also fails nix-lock-check until make
#     nix-lock writes the hash and vendorHash of the new commit
#
# Schema validation of renovate.json via `renovate-config-validator`
# (which transitively pulls Renovate via npx) is intentionally NOT run
# from this per-feature test to keep local / CI loops fast. The validation
# is centralised in the sibling
# tests/unit/renovate/fluxoperator_custommanager.bats, which runs
# against the same renovate.json file.
#
# Usage: bin/bats tests/unit/renovate/hvo_pin_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
HVO_PIN="$PROJECT_ROOT/images/openstack-hypervisor-operator/source.json"
RESOLVER="$PROJECT_ROOT/hack/ci-resolve-hvo-commit.sh"

PKG_NAME="https://github.com/cobaltcore-dev/openstack-hypervisor-operator"
PIN_PATH="images/openstack-hypervisor-operator/source.json"

@test "the hvo pin has a git-refs customManager on main" {
  require_tool jq

  local count
  count="$(jq --arg path "$PIN_PATH" '[.customManagers[]
    | select(any((.managerFilePatterns // [])[]; (gsub("\\\\"; "") | contains($path))))] | length' "$RENOVATE_FILE")"
  assert_eq "exactly one customManager targets ${PIN_PATH}" "1" "$count"

  local entry
  entry="$(jq -c --arg path "$PIN_PATH" '.customManagers[]
    | select(any((.managerFilePatterns // [])[]; (gsub("\\\\"; "") | contains($path))))' "$RENOVATE_FILE" | head -1)"

  if [ -z "$entry" ]; then
    fail "no customManager for ${PIN_PATH}"
  fi

  assert_eq "manager uses the git-refs datasource" \
    "git-refs" "$(jq -r '.datasourceTemplate' <<<"$entry")"
  assert_eq "manager tracks the main branch" \
    "main" "$(jq -r '.currentValueTemplate' <<<"$entry")"
  assert_eq "manager depNameTemplate is the upstream repository URL" \
    "$PKG_NAME" "$(jq -r '.depNameTemplate' <<<"$entry")"
  assert_eq "manager packageNameTemplate is the upstream repository URL" \
    "$PKG_NAME" "$(jq -r '.packageNameTemplate' <<<"$entry")"
}

@test "the manager's regex matches the checked-in pin exactly once" {
  require_tool jq perl
  if [[ ! -f "$HVO_PIN" ]]; then
    fail "$HVO_PIN missing"
  fi

  local match_string
  match_string="$(jq -r --arg path "$PIN_PATH" '.customManagers[]
    | select(any((.managerFilePatterns // [])[]; (gsub("\\\\"; "") | contains($path))))
    | .matchStrings[0]' "$RENOVATE_FILE" | head -1)"

  if [ -z "$match_string" ] || [ "$match_string" = "null" ]; then
    fail "no matchStrings for ${PIN_PATH}"
  fi

  # Renovate applies a matchString with its default matchStringsStrategy
  # "any", which takes every match, so a second match would be a second
  # dependency. The output is "<number of matches> <first currentDigest>".
  local result matches captured
  result="$(REGEX="$match_string" FILE="$HVO_PIN" perl -e '
    my $re = $ENV{REGEX};
    local $/; open my $fh, "<", $ENV{FILE} or die $!;
    my $content = <$fh>;
    my ($n, $first) = (0, "");
    while ($content =~ /$re/g) { $n++; $first = $+{currentDigest} // "" if $n == 1; }
    print "$n $first";
  ')"
  matches="${result%% *}"
  captured="${result#* }"

  assert_eq "matchStrings regex matches the pin exactly once" "1" "$matches"

  if [[ ! -x "$RESOLVER" ]]; then
    fail "$RESOLVER missing or not executable"
  fi
  assert_eq "captured digest equals the commit hack/ci-resolve-hvo-commit.sh resolves" \
    "$("$RESOLVER")" "$captured"
}

@test "the paired digest packageRule batches pin moves weekly without automerge" {
  require_tool jq

  local rule
  rule="$(jq -c --arg file "$PIN_PATH" --arg pkg "$PKG_NAME" '.packageRules[]
    | select(
        ((.matchFileNames // []) | index($file)) != null
        and (((.matchPackageNames // []) | index($pkg)) != null)
        and (((.matchUpdateTypes // []) | index("digest")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$rule" ]; then
    fail "no digest packageRule for ${PIN_PATH}"
  fi

  # Compared as a string against the literal "false": an absent key prints
  # "null" and a flipped one "true", and both fail.
  assert_eq "digest updates are not automerged (the patch and chart need a human)" \
    "false" "$(jq -r '.automerge' <<<"$rule")"
  assert_eq "digest rule waits minimumReleaseAge=3 days" \
    "3 days" "$(jq -r '.minimumReleaseAge' <<<"$rule")"
  assert_eq "digest rule runs on the weekly schedule" \
    "before 6am on monday" "$(jq -r '.schedule[0]' <<<"$rule")"
  assert_eq "digest rule groupName is openstack-hypervisor-operator" \
    "openstack-hypervisor-operator" "$(jq -r '.groupName' <<<"$rule")"
}
