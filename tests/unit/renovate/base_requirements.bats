#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the base pins hack/nix-lock.sh adds to every lock are covered by
# Renovate.
#
# The pins live in nix/base-requirements.txt and are tracked by Renovate's
# native pip_requirements manager (no customManager needed). This
# test guards the coverage the way tests/unit/renovate/*_custommanager.bats
# guard the regex managers: the requirements file must pin every base package,
# and packageRules must gate major bumps and automerge minor/patch — matching
# the conservative posture applied to every other tracked pin in the repo.
#
# Usage: bin/bats tests/unit/renovate/base_requirements.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
REQUIREMENTS="$PROJECT_ROOT/nix/base-requirements.txt"
REQUIREMENTS_GLOB="nix/base-requirements.txt"

@test "nix/base-requirements.txt pins every base package" {
  if [[ ! -f "$REQUIREMENTS" ]]; then
    fail "$REQUIREMENTS missing"
  fi

  # Every non-comment, non-blank line names a base package and must pin it to
  # an exact version (name==x.y.z). Parsing the package names from the file
  # rather than hard-coding them keeps a single source of truth: a new or
  # removed base package only changes the file, and an unpinned entry (e.g.
  # "requests>=2.0" or a bare "requests") fails here.
  local line name checked=0
  while IFS= read -r line; do
    # Strip inline comments and surrounding whitespace, then skip blanks.
    line="${line%%#*}"
    line="${line#"${line%%[![:space:]]*}"}"
    line="${line%"${line##*[![:space:]]}"}"
    [[ -z "$line" ]] && continue

    checked=$((checked + 1))
    if [[ "$line" =~ ^[A-Za-z0-9._-]+==[0-9] ]]; then
      name="${line%%==*}"
      check_passed "${name} is pinned to an exact version"
    else
      soft fail "'${line}' is not an exact pin (name==x.y.z) in nix/base-requirements.txt"
    fi
  done < "$REQUIREMENTS"

  if [[ "$checked" -eq 0 ]]; then
    fail "no base packages found in $REQUIREMENTS"
  fi
}

@test "packageRule disables majors for the base requirements file" {
  require_tool jq

  local major_rule
  major_rule="$(jq -c --arg f "$REQUIREMENTS_GLOB" '.packageRules[]
    | select(
        ((.matchManagers // []) | index("pip_requirements")) != null
        and ((.matchFileNames // []) | index($f)) != null
        and ((.matchUpdateTypes // []) | index("major")) != null
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$major_rule" ]; then
    fail "no pip_requirements packageRule for $REQUIREMENTS_GLOB disables majors"
  fi

  assert_eq "major base-package updates are disabled" \
    "false" \
    "$(jq -r '.enabled' <<<"$major_rule")"
}

@test "packageRule automerges minor/patch for the base requirements file in its group" {
  require_tool jq

  local minor_rule
  minor_rule="$(jq -c --arg f "$REQUIREMENTS_GLOB" '.packageRules[]
    | select(
        ((.matchManagers // []) | index("pip_requirements")) != null
        and ((.matchFileNames // []) | index($f)) != null
        and ((.matchUpdateTypes // []) | index("minor")) != null
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$minor_rule" ]; then
    fail "no pip_requirements packageRule for $REQUIREMENTS_GLOB covers minor/patch"
  fi

  assert_eq "minor/patch base-package updates are automerged" \
    "true" \
    "$(jq -r '.automerge' <<<"$minor_rule")"

  assert_eq "minor/patch base-package updates have a release-age gate" \
    "3 days" \
    "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"

  assert_eq "minor/patch base-package updates form the group Nix lock base packages" \
    "Nix lock base packages" \
    "$(jq -r '.groupName' <<<"$minor_rule")"
}
