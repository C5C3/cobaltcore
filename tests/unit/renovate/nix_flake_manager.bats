#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json keeps the Nix flake inputs fresh: nixpkgs (nixos-unstable)
# feeds the dev shell, nixpkgs-images (nixos-26.05) feeds the Nix-built container
# images, and pyproject-nix, uv2nix and pyproject-build-systems build their
# Python environments. The `nix` manager is enabled with lockFileMaintenance (scoped to nix so
# npm's package-lock.json is untouched), and a packageRule groups the nix updates
# on the Monday schedule of the uv bump. Without lockFileMaintenance
# the committed flake.lock would become the one pinned artifact Renovate stops
# bumping — a silent regression. flake.lock must name every input as a github
# input without a pinned rev, the shape the manager re-locks.
#
# The weekly re-lock is opened for human review (automerge off): both refs are
# rolling channel branches, so the re-lock is not a version bump and
# minimumReleaseAge cannot gate it — a reviewer confirms the base-runtime bump the
# devshell and the images inherit instead.
#
# The spike under nix/spike/ is pinned by hand. The manager's default pattern
# matches its flake.nix, and a managerFilePatterns entry only adds to the
# defaults, so a packageRule disables every update there instead: the weekly
# re-lock of its flake.lock and the pep621 updates of its generated locks.
# The locks under nix/locks/ are derived by hack/nix-lock.sh and checked by
# the nix-lock-check job, so a second rule disables every update there too.
#
# Usage: bin/bats tests/unit/renovate/nix_flake_manager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"

@test "the nix manager is enabled with scoped lockFileMaintenance" {
  require_tool jq

  assert_eq "nix.enabled is true" \
    "true" "$(jq -r '.nix.enabled' "$RENOVATE_FILE")"
  assert_eq "nix.lockFileMaintenance.enabled is true" \
    "true" "$(jq -r '.nix.lockFileMaintenance.enabled' "$RENOVATE_FILE")"
  assert_eq "nix.lockFileMaintenance.automerge is false (human-reviewed re-lock)" \
    "false" "$(jq -r '.nix.lockFileMaintenance.automerge' "$RENOVATE_FILE")"
}

@test "a packageRule groups the nix manager updates for a review-gated re-lock" {
  require_tool jq

  local rule
  rule="$(jq -c '.packageRules[]
    | select(((.matchManagers // []) | index("nix")) != null)' \
    "$RENOVATE_FILE" | head -1)"

  if [ -z "$rule" ]; then
    fail "no packageRule matches the nix manager"
  fi
  check_passed "found a packageRule for matchManagers=[nix]"

  assert_eq "nix packageRule leaves automerge off (human-reviewed re-lock)" \
    "false" "$(jq -r '.automerge' <<<"$rule")"
  assert_eq "nix packageRule groups updates" \
    "nix flake inputs" "$(jq -r '.groupName' <<<"$rule")"
  assert_eq "nix packageRule gates automerge on release age" \
    "3 days" "$(jq -r '.minimumReleaseAge' <<<"$rule")"
  assert_eq "nix packageRule runs on the Monday schedule" \
    '["before 6am on monday"]' "$(jq -c '.schedule' <<<"$rule")"
}

@test "lockFileMaintenance is scoped to the nix manager, not global" {
  require_tool jq

  # A top-level lockFileMaintenance would also churn npm's package-lock.json.
  assert_eq "no top-level lockFileMaintenance" \
    "null" "$(jq -r '.lockFileMaintenance // "null"' "$RENOVATE_FILE")"
}

@test "a packageRule disables every update under nix/spike/" {
  require_tool jq

  local rule
  rule="$(jq -c '.packageRules[] | select(.matchFileNames == ["nix/spike/**"])' \
    "$RENOVATE_FILE" | head -1)"

  if [ -z "$rule" ]; then
    fail "no packageRule matches nix/spike/**"
  fi
  check_passed "found a packageRule for matchFileNames=[nix/spike/**]"

  assert_eq "the nix/spike/** packageRule sets enabled to false" \
    "false" "$(jq -r '.enabled' <<<"$rule")"
  # A manager filter would leave the other managers, pep621 among them, on.
  assert_eq "the nix/spike/** packageRule names no manager" \
    "null" "$(jq -r '.matchManagers // "null"' <<<"$rule")"
}

@test "a packageRule disables every update under nix/locks/" {
  require_tool jq

  local rule
  rule="$(jq -c '.packageRules[] | select(.matchFileNames == ["nix/locks/**"])' \
    "$RENOVATE_FILE" | head -1)"

  if [ -z "$rule" ]; then
    fail "no packageRule matches nix/locks/**"
  fi
  check_passed "found a packageRule for matchFileNames=[nix/locks/**]"

  assert_eq "the nix/locks/** packageRule sets enabled to false" \
    "false" "$(jq -r '.enabled' <<<"$rule")"
  # A manager filter would leave the pep621 and uv managers on.
  assert_eq "the nix/locks/** packageRule names no manager" \
    "null" "$(jq -r '.matchManagers // "null"' <<<"$rule")"
}

# The packageRule above applies only once dependencies are looked up, so
# `renovate --dry-run=extract` would still list the pep621 dependencies of
# every lock. ignorePaths keeps the files out of extraction. A repository
# ignorePaths replaces the one config:recommended sets through
# :ignoreModulesAndTests, so the value has to repeat those paths, or the
# vendored trees would be scanned from then on. **/tests/** is left out,
# because customManagers read pins under tests/ (see ignore_paths.bats).
@test "ignorePaths keeps nix/locks/ out of extraction and keeps the preset's paths but **/tests/**" {
  require_tool jq

  local path
  for path in 'nix/locks/**' '**/node_modules/**' '**/bower_components/**' '**/vendor/**' \
    '**/examples/**' '**/__tests__/**' '**/test/**' '**/__fixtures__/**'; do
    soft assert_eq "ignorePaths lists $path" "true" \
      "$(jq --arg p "$path" '(.ignorePaths // []) | index($p) != null' "$RENOVATE_FILE")"
  done
}

@test "flake.lock carries both nixpkgs inputs as github channel branches and the three pyproject-nix inputs as github inputs" {
  require_tool jq

  local lock="$PROJECT_ROOT/flake.lock"
  assert_eq "the nixpkgs input follows nixos-unstable" \
    "nixos-unstable" "$(jq -r '.nodes.nixpkgs.original.ref' "$lock")"
  assert_eq "the nixpkgs input is a github input" \
    "github" "$(jq -r '.nodes.nixpkgs.original.type' "$lock")"
  assert_eq "the nixpkgs-images input follows nixos-26.05" \
    "nixos-26.05" "$(jq -r '.nodes["nixpkgs-images"].original.ref' "$lock")"
  assert_eq "the nixpkgs-images input is a github input" \
    "github" "$(jq -r '.nodes["nixpkgs-images"].original.type' "$lock")"

  # A rev in original would pin the input, and the re-lock would never move
  # it.
  local input
  for input in pyproject-nix uv2nix pyproject-build-systems; do
    soft assert_eq "the $input input is a github input" \
      "github" "$(jq -r --arg n "$input" '.nodes[$n].original.type' "$lock")"
    soft assert_eq "the $input input pins no rev" \
      "null" "$(jq -r --arg n "$input" '.nodes[$n].original.rev // "null"' "$lock")"
  done
}
