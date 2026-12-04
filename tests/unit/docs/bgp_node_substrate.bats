#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify docs/reference/networking/bgp-node-substrate.md stays in step with the
# overlay, the suite and the lab it cites:
#   - the page opens with frontmatter carrying title: and quadrant:, the
#     sidebar lists it, and its sections come in the documented order
#   - the three code imports are page-relative and resolve: the two
#     FRRConfigurations of the suite and the lab node's FRR configuration
#   - the page records D1 to D5, quotes upstream's warning on the raw snippet
#     and names the four outbound lists the snippet widens
#   - the suite table has a row per step S1 to S9, the hardware table a row
#     per check H1 to H4, and the hardware record states that no run was
#     taken
#   - the chart version, both image pins of release.yaml and the FRR pin of
#     the lab appear on the page; a copy of release.yaml with another tag
#     proves the comparison names the stale pin
#   - the contract page links the page and no longer says that its CI job
#     belongs to a later phase
#
# Runs under Bash 3.2.
#
# Usage: bin/bats tests/unit/docs/bgp_node_substrate.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

PAGE="$PROJECT_ROOT/docs/reference/networking/bgp-node-substrate.md"
PAGE_DIR="$(dirname "$PAGE")"
CONTRACT="$PROJECT_ROOT/docs/reference/networking/bgp-fabric-contract.md"
SIDEBAR="$PROJECT_ROOT/docs/.vitepress/sidebar.ts"
RELEASE="$PROJECT_ROOT/deploy/overlays/kind/frr-k8s/release.yaml"
CLAB="$PROJECT_ROOT/tests/lab/bgp-fabric/bgp-fabric.clab.yml"

setup_file() {
  [[ -f "$PAGE" ]] || fail "$PAGE does not exist"

  # The page with its line breaks folded, for phrases a rewrap may split.
  PAGE_FLAT="$(tr '\n' ' ' <"$PAGE")"
  export PAGE_FLAT
}

# bats sets errexit but not pipefail. Without it, a sed that fails in front
# of the paste of the section list would go unnoticed.
setup() {
  set -o pipefail
  TMP_ROOT="$BATS_TEST_TMPDIR"
}

# assert_page_says <description> <phrase>: the folded page contains <phrase>.
assert_page_says() {
  if [[ "$PAGE_FLAT" == *"$2"* ]]; then
    check_passed "$1"
  else
    echo "    expected the page to contain: $2"
    fail "$1"
  fi
}

# check_pins <page> <release> <clab>: prints one line per pin of <release>
# (the chart version and each repository:tag of its values) and <clab> (the
# FRR image) that <page> does not name; nothing when the page is current.
check_pins() {
  local page="$1" release="$2" clab="$3" pin
  {
    awk '/^      version: / { gsub(/"/, "", $2); print $2; exit }' "$release"
    awk '
      /^[[:space:]]+repository: / { repo = $2 }
      /^[[:space:]]+tag: / && repo != "" { tag = $2; gsub(/"/, "", tag); print repo ":" tag; repo = "" }
    ' "$release"
    awk '/^[[:space:]]+image: quay\.io\/frrouting\/frr:/ { print $2; exit }' "$clab"
  } | while IFS= read -r pin; do
    if ! grep -qF -- "$pin" "$page"; then
      echo "not on the page: $pin"
    fi
  done
}

@test "frontmatter, sidebar entry and section order" {
  local front
  front="$(head -n 4 "$PAGE")"
  assert_contains "frontmatter starts on line 1 and carries the title" \
    "$front" "---
title: BGP Node Substrate"
  assert_contains "frontmatter carries the quadrant" "$front" "quadrant: operator"
  assert_file_contains_fixed "sidebar.ts lists the page" "$SIDEBAR" \
    "{ text: 'BGP Node Substrate', link: '/reference/networking/bgp-node-substrate' }"

  local want got
  want="Decisions|Install|Node prerequisites|The per-node FRRConfiguration|What the typed API cannot say|Nodes with a host FRR|Observing|What the suite proves|Hardware acceptance|Pins|See also"
  got="$(sed -n 's/^## //p' "$PAGE" | paste -sd'|' -)"
  assert_eq "the page has its eleven sections in order" "$want" "$got"
}

@test "the three code imports are page-relative and resolve" {
  local line target count=0
  assert_file_not_matches "no import starts with @/, which cobaltcore.dev cannot resolve" "$PAGE" '^<<< @/'
  while IFS= read -r line; do
    count=$((count + 1))
    target="${line#<<< }"
    target="${target%%\{*}"
    target="${target%"${target##*[![:space:]]}"}"
    if [[ "$target" == ../* && -f "$PAGE_DIR/$target" ]]; then
      check_passed "import $target is page-relative and exists"
    else
      soft fail "import $target is not a page-relative path to an existing file"
    fi
  done < <(grep '^<<< ' "$PAGE" || true)
  assert_eq "the page has three code imports" "3" "$count"
  assert_file_contains_fixed "the page imports the per-node FRRConfiguration" "$PAGE" \
    "<<< ../../../tests/e2e-bgp-fabric/frr-k8s-fabric-peering/03-frrconfiguration.yaml"
  assert_file_contains_fixed "the page imports the raw snippet" "$PAGE" \
    "<<< ../../../tests/e2e-bgp-fabric/frr-k8s-fabric-peering/04-frrconfiguration-kernel-routes.yaml"
  assert_file_contains_fixed "the page imports the lab node's FRR configuration" "$PAGE" \
    "<<< ../../../tests/lab/bgp-fabric/node1/frr.conf"
}

@test "D1 to D5, upstream's warning and the generated list names" {
  local d
  for d in "D1, speaker." "D2, ownership." "D3, nodes that already run FRR." "D4, placement." "D5, hardware."; do
    soft assert_contains "the decisions record $d" "$(section "$PAGE" "## Decisions")" "**$d**"
  done
  assert_page_says "the page quotes upstream's warning verbatim" \
    "\"The RawConfig feature is UNSUPPORTED and intended ONLY FOR EXPERIMENTATION\""
  local list
  for list in fab1-fabric-allowed-ipv4 fab2-fabric-allowed-ipv4 fab1-fabric-allowed-ipv6 fab2-fabric-allowed-ipv6; do
    soft assert_page_says "the page names the generated list $list" "\`$list\`"
  done
  assert_eq "the page has one callout box" "1" "$(grep -c '^::: ' "$PAGE")"
}

@test "the suite table S1 to S9, the hardware table H1 to H4 and an empty record" {
  local suite hardware record id
  suite="$(section "$PAGE" "## What the suite proves")"
  for id in S1 S2 S3 S4 S5 S6 S7 S8 S9; do
    soft assert_contains "the suite table has a row for $id" "$suite" "| $id |"
  done
  hardware="$(section "$PAGE" "## Hardware acceptance")"
  for id in H1 H2 H3 H4; do
    soft assert_contains "the hardware table has a row for $id" "$hardware" "| $id |"
  done
  record="$(section "$PAGE" "### Hardware record")"
  assert_contains "the hardware record states that no run was taken" "$record" \
    "No hardware run has been recorded yet."
  assert_eq "the hardware record holds no table" "" "$(grep '^|' <<<"$record" || true)"
}

@test "the page names the pins of release.yaml and of the lab" {
  assert_eq "every pin of release.yaml and the lab is on the page" "" \
    "$(check_pins "$PAGE" "$RELEASE" "$CLAB")"

  # A release.yaml with a newer controller tag proves check_pins reads the
  # file and names the pin the page lacks.
  sed 's/tag: "v0.0.27@sha256:[0-9a-f]*"/tag: "v0.0.28@sha256:0000000000000000000000000000000000000000000000000000000000000000"/' \
    "$RELEASE" >"$TMP_ROOT/release.yaml"
  assert_eq "a changed controller tag is reported" \
    "not on the page: quay.io/metallb/frr-k8s:v0.0.28@sha256:0000000000000000000000000000000000000000000000000000000000000000" \
    "$(check_pins "$PAGE" "$TMP_ROOT/release.yaml" "$CLAB")"
}

@test "the contract page links the page and drops the deferral" {
  assert_eq "the contract page links bgp-node-substrate.md" "true" \
    "$(grep -q 'bgp-node-substrate\.md' "$CONTRACT" && echo true || echo false)"
  assert_file_not_matches "the contract page no longer defers its CI job" "$CONTRACT" \
    "that job belongs to #1362"
}
