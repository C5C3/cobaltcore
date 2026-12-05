#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json declares the two customManagers of the BGP fabric
# containerlab and their paired packageRules:
#   - quay.io/frrouting/frr in tests/lab/bgp-fabric/bgp-fabric.clab.yml, the
#     image every lab node runs, and in the two Pod files of the
#     e2e-bgp-fabric suite (01-fabric-node.yaml, 02-fabric-peers.yaml under
#     tests/e2e-bgp-fabric/frr-k8s-fabric-peering/) and in the peers files of
#     the fabric-advertised-route suite (03-fabric-peers.yaml under
#     tests/e2e-ovn-overlay/fabric-advertised-route/) and the
#     neutron-bgp-floating-ip suite (08-fabric-peers.yaml under
#     tests/e2e-ovn-overlay/neutron-bgp-floating-ip/), so the lab and every
#     suite's fabric peers move together
#   - ghcr.io/srl-labs/clab in tests/lab/bgp-fabric/run.sh, the
#     CLAB_IMAGE_DEFAULT the runner deploys and destroys the lab with
# For each: the docker-datasource regex captures depName, tag (currentValue)
# and digest (currentDigest) from the pinned line, the versioning is docker,
# major bumps are disabled, and minor/patch/digest wait 3 days WITHOUT
# automerge in the "bgp-fabric lab" group.
#
# Why no automerge: the e2e-bgp-fabric job runs the fabric peers on the bumped
# image, but no CI job runs the lab, so the lab stays unverified until run.sh
# is run by hand and the run record on
# docs/reference/networking/bgp-fabric-contract.md is refreshed.
#
# This is the regression test the check-renovate-coverage skill requires for
# every customManager. It does NOT run renovate-config-validator itself; the
# sibling fluxoperator_custommanager.bats exercises that gate over the
# whole file.
#
# Usage: bin/bats tests/unit/renovate/bgp_fabric_lab_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"

FRR_PACKAGE="quay.io/frrouting/frr"
FRR_PATH="tests/lab/bgp-fabric/bgp-fabric.clab.yml"
CLAB_PACKAGE="ghcr.io/srl-labs/clab"
CLAB_PATH="tests/lab/bgp-fabric/run.sh"

# The pins as package|file|grep pattern of the pinned line.
PINS="$FRR_PACKAGE|$FRR_PATH|image: quay\.io/frrouting/frr:
$CLAB_PACKAGE|$CLAB_PATH|^CLAB_IMAGE_DEFAULT=\"ghcr\.io/srl-labs/clab:"

# manager_for <path>: the customManagers entry whose managerFilePatterns name
# <path> (Renovate regexes, so the backslash escapes are dropped first).
manager_for() {
  jq -c --arg f "$1" '.customManagers[]
    | select((.managerFilePatterns // []) | map(gsub("\\\\"; "")) | join(",") | contains($f))' \
    "$RENOVATE_FILE"
}

# bats sets errexit but not pipefail. Without it, a jq or grep that fails in
# front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# --- Test 1: each customManager captures depName/tag/digest from its pin ---
@test "each customManager captures depName, tag and digest from its pinned line" {
  require_tool jq perl

  local pkg path pattern entry line captured
  while IFS='|' read -r pkg path pattern; do
    entry="$(manager_for "$path")"
    if [ -z "$entry" ]; then
      soft fail "no customManagers entry for $path"
      continue
    fi
    soft assert_eq "the manager for $path has one entry" "1" "$(wc -l <<<"$entry" | tr -d '[:space:]')"
    soft assert_eq "the manager for $path uses the docker datasource" \
      "docker" "$(jq -r '.datasourceTemplate' <<<"$entry")"
    soft assert_eq "the manager for $path uses docker versioning" \
      "docker" "$(jq -r '.versioningTemplate' <<<"$entry")"

    line="$(grep -E "$pattern" "$PROJECT_ROOT/$path" || true)"
    soft assert_not_empty "the pinned line is present in $path" "$line"

    # perl speaks the PCRE named-group syntax Renovate's regex manager uses.
    captured="$(REGEX="$(jq -r '.matchStrings[0]' <<<"$entry")" LINE="$line" perl -e '
      my $re = $ENV{REGEX}; my $l = $ENV{LINE};
      if ($l =~ /$re/) {
        print "depName=$+{depName}\n";
        print "currentValue=$+{currentValue}\n";
        print "currentDigest=$+{currentDigest}\n";
      }
    ')"
    soft assert_contains "the regex captures depName $pkg in $path" "$captured" "depName=$pkg"
    soft assert_contains "the regex captures a dotted tag as currentValue in $path" \
      "$(grep '^currentValue=' <<<"$captured" || true)" "."
    soft assert_contains "the regex captures the sha256 digest in $path" "$captured" "currentDigest=sha256:"
  done <<<"$PINS"
}

# --- Test 2: packageRules disable major, gate minor/patch/digest, no automerge ---
@test "packageRules disable major bumps and never automerge minor/patch/digest" {
  require_tool jq

  local pkg path pattern major_rule minor_rule
  while IFS='|' read -r pkg path pattern; do
    major_rule="$(jq -c --arg p "$pkg" --arg f "$path" '.packageRules[]
      | select(((.matchPackageNames // []) | index($p)) != null
               and ((.matchFileNames // []) | index($f)) != null
               and ((.matchUpdateTypes // []) | index("major")) != null)' "$RENOVATE_FILE")"
    minor_rule="$(jq -c --arg p "$pkg" --arg f "$path" '.packageRules[]
      | select(((.matchPackageNames // []) | index($p)) != null
               and ((.matchFileNames // []) | index($f)) != null
               and ((.matchUpdateTypes // []) | index("minor")) != null)' "$RENOVATE_FILE")"

    if [ -z "$major_rule" ]; then
      soft fail "no packageRule scoping major updates of $pkg in $path"
    else
      soft assert_eq "major updates of $pkg are disabled" \
        "false" "$(jq -r '.enabled' <<<"$major_rule")"
    fi

    if [ -z "$minor_rule" ]; then
      soft fail "no packageRule scoping minor/patch updates of $pkg in $path"
      continue
    fi
    soft assert_eq "minor/patch updates of $pkg are NOT automerged" \
      "false" "$(jq -r '.automerge' <<<"$minor_rule")"
    soft assert_eq "the $pkg rule also covers digest refreshes" \
      "true" "$(jq -r '(.matchUpdateTypes // []) | index("digest") != null' <<<"$minor_rule")"
    soft assert_eq "the $pkg rule waits minimumReleaseAge=3 days" \
      "3 days" "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
    soft assert_eq "the $pkg rule is in the bgp-fabric lab group" \
      "bgp-fabric lab" "$(jq -r '.groupName' <<<"$minor_rule")"
    soft assert_eq "the $pkg rule matches the custom.regex manager" \
      '["custom.regex"]' "$(jq -c '.matchManagers' <<<"$minor_rule")"
  done <<<"$PINS"
}

# --- Test 3: each image is pinned once, so the one manager match is the pin ---
@test "each lab image is pinned on exactly one line under tests/lab/" {
  # clab-bgp-fabric/ is the working directory containerlab writes during a
  # run (gitignored, root-owned); it is not part of the lab.
  local lab="$PROJECT_ROOT/tests/lab/bgp-fabric" pkg path pattern count
  while IFS='|' read -r pkg path pattern; do
    count="$(find "$lab" -path "$lab/clab-bgp-fabric" -prune -o -type f -print |
      while IFS= read -r f; do grep -hF "$pkg:" "$f" || true; done | wc -l | tr -d '[:space:]')"
    soft assert_eq "$pkg appears on one line under tests/lab/" "1" "$count"
  done <<<"$PINS"
}

# --- Test 4: the FRR manager and both lab rules also cover the suite's peers ---
@test "the FRR manager and both lab rules cover the two Pod files of the e2e-bgp-fabric suite" {
  require_tool jq perl

  local suite="tests/e2e-bgp-fabric/frr-k8s-fabric-peering"
  local node_file="$suite/01-fabric-node.yaml" peers_file="$suite/02-fabric-peers.yaml"
  local entry matched
  entry="$(manager_for "$FRR_PATH")"

  # Replay the manager's file patterns, written /.../, over every file of the
  # suite tree: the two Pod files match, nothing else does.
  matched="$(cd "$PROJECT_ROOT" && find tests/e2e-bgp-fabric -type f | sort |
    PATTERNS="$(jq -r '.managerFilePatterns[]' <<<"$entry")" perl -ne '
      chomp; my $f = $_;
      for my $p (split /\n/, $ENV{PATTERNS}) {
        (my $re = $p) =~ s{^/|/$}{}g;
        if ($f =~ /$re/) { print "$f\n"; last }
      }' | paste -sd' ' -)"
  assert_eq "the FRR manager reads exactly the two Pod files of the suite" \
    "$node_file $peers_file" "$matched"

  local line captured count=0
  while IFS= read -r line; do
    count=$((count + 1))
    captured="$(REGEX="$(jq -r '.matchStrings[0]' <<<"$entry")" LINE="$line" perl -e '
      my $re = $ENV{REGEX}; my $l = $ENV{LINE};
      print "$+{depName}|$+{currentValue}|$+{currentDigest}" if $l =~ /$re/;
    ')"
    soft assert_contains "the regex captures depName, tag and digest from image line $count of the suite" \
      "$captured" "$FRR_PACKAGE|"
    soft assert_contains "the captured digest of image line $count is a sha256 digest" \
      "$captured" "|sha256:"
  done < <(cd "$PROJECT_ROOT" && grep -h 'image: ' "$node_file" "$peers_file")
  assert_eq "the suite pins the FRR image on three lines" "3" "$count"

  local f type
  for f in "$node_file" "$peers_file"; do
    for type in major minor; do
      soft assert_eq "the $type lab rule lists $f" "1" \
        "$(jq --arg p "$FRR_PACKAGE" --arg f "$f" --arg t "$type" '[.packageRules[]
          | select(((.matchPackageNames // []) | index($p)) != null
                   and ((.matchFileNames // []) | index($f)) != null
                   and ((.matchUpdateTypes // []) | index($t)) != null)] | length' "$RENOVATE_FILE")"
    done
  done
}

# --- Test 5: the FRR manager and both lab rules cover the overlay suites' peers ---
@test "the FRR manager and both lab rules cover the peers files of the overlay suites" {
  require_tool jq perl

  local peers_files="tests/e2e-ovn-overlay/fabric-advertised-route/03-fabric-peers.yaml tests/e2e-ovn-overlay/neutron-bgp-floating-ip/08-fabric-peers.yaml"
  local entry matched peers_file
  entry="$(manager_for "$FRR_PATH")"

  # Of the overlay suites, the manager reads the two peers files and no other.
  matched="$(cd "$PROJECT_ROOT" && find tests/e2e-ovn-overlay -type f | sort |
    PATTERNS="$(jq -r '.managerFilePatterns[]' <<<"$entry")" perl -ne '
      chomp; my $f = $_;
      for my $p (split /\n/, $ENV{PATTERNS}) {
        (my $re = $p) =~ s{^/|/$}{}g;
        if ($f =~ /$re/) { print "$f\n"; last }
      }' | paste -sd' ' -)"
  assert_eq "the FRR manager reads exactly the peers files of the overlay suites" "$peers_files" "$matched"

  local line captured count type
  for peers_file in $peers_files; do
    count=0
    while IFS= read -r line; do
      count=$((count + 1))
      captured="$(REGEX="$(jq -r '.matchStrings[0]' <<<"$entry")" LINE="$line" perl -e '
        my $re = $ENV{REGEX}; my $l = $ENV{LINE};
        print "$+{depName}|$+{currentValue}|$+{currentDigest}" if $l =~ /$re/;
      ')"
      soft assert_contains "the regex captures depName, tag and digest from image line $count of $peers_file" \
        "$captured" "$FRR_PACKAGE|"
    done < <(cd "$PROJECT_ROOT" && grep -h 'image: ' "$peers_file")
    assert_eq "$peers_file pins the FRR image on two lines" "2" "$count"

    for type in major minor; do
      soft assert_eq "the $type lab rule lists $peers_file" "1" \
        "$(jq --arg p "$FRR_PACKAGE" --arg f "$peers_file" --arg t "$type" '[.packageRules[]
          | select(((.matchPackageNames // []) | index($p)) != null
                   and ((.matchFileNames // []) | index($f)) != null
                   and ((.matchUpdateTypes // []) | index($t)) != null)] | length' "$RENOVATE_FILE")"
    done
  done
}
