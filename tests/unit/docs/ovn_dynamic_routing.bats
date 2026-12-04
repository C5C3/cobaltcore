#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify docs/reference/networking/ovn-dynamic-routing.md stays in step with the
# suite it imports and the OVN options it documents:
#   - the page opens with frontmatter carrying title: and quadrant:, the
#     sidebar lists it after BGP Node Substrate, and its six sections come in
#     the documented order
#   - its one code import is page-relative and resolves to routers.sh of the
#     fabric-advertised-route suite
#   - every router option and every port option the page documents has a row
#     of its section's table, and every option routers.sh sets is documented
#   - the five values of dynamic-routing-redistribute are named
#
# Runs under Bash 3.2.
#
# Usage: bin/bats tests/unit/docs/ovn_dynamic_routing.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

PAGE="$PROJECT_ROOT/docs/reference/networking/ovn-dynamic-routing.md"
PAGE_DIR="$(dirname "$PAGE")"
SIDEBAR="$PROJECT_ROOT/docs/.vitepress/sidebar.ts"
ROUTERS="$PROJECT_ROOT/tests/e2e-ovn-overlay/fabric-advertised-route/routers.sh"

setup_file() {
  [[ -f "$PAGE" ]] || fail "$PAGE does not exist"
}

# bats sets errexit but not pipefail. Without it, a grep or awk that fails in
# front of a pipe, such as the one of table_row_names, would go unnoticed.
setup() {
  set -o pipefail
}

# table_row_names <heading>: the backticked first cell of every table row of
# the section, one per line.
table_row_names() {
  section "$PAGE" "$1" | awk -F'|' '/^\| `/ { gsub(/[ `]/, "", $2); print $2 }'
}

@test "frontmatter, sidebar entry and section order" {
  local front sections
  front="$(head -4 "$PAGE")"
  assert_contains "frontmatter starts on line 1 and carries the title" \
    "$front" $'---\ntitle: OVN Dynamic Routing'
  assert_contains "frontmatter carries the quadrant" "$front" "quadrant: operator"
  assert_file_contains_fixed "sidebar.ts lists the page" "$SIDEBAR" \
    "{ text: 'OVN Dynamic Routing', link: '/reference/networking/ovn-dynamic-routing' }"
  assert_eq "the page follows BGP Node Substrate in the sidebar" \
    "OVN Dynamic Routing" \
    "$(grep -A1 "text: 'BGP Node Substrate'" "$SIDEBAR" | tail -1 | sed -e "s/.*text: '//" -e "s/'.*//")"

  sections="$(grep '^## ' "$PAGE" | paste -sd'|' -)"
  assert_eq "the six sections come in order" \
    "## Who sets what|## Router options|## Port options|## What ovn-controller does on a chassis|## Worked example|## Observing" \
    "$sections"
}

@test "the code import is page-relative and resolves to routers.sh" {
  local imports target
  imports="$(grep '^<<< ' "$PAGE" || true)"
  assert_eq "the page has one code import" "1" "$(grep -c . <<<"$imports" || true)"
  assert_file_not_matches "no import starts with @/, which cobaltcore.dev cannot resolve" "$PAGE" '^<<< @/'
  target="${imports#<<< }"
  if [[ -f "$PAGE_DIR/$target" && "$(cd "$PAGE_DIR" && cd "$(dirname "$target")" && pwd)/$(basename "$target")" == "$ROUTERS" ]]; then
    check_passed "import $target resolves to the suite's routers.sh"
  else
    fail "import $target does not resolve to $ROUTERS"
  fi
}

@test "every documented option has a row, and every option routers.sh sets is documented" {
  local router_rows port_rows option
  router_rows="$(table_row_names '## Router options')"
  port_rows="$(table_row_names '## Port options')"
  for option in dynamic-routing dynamic-routing-redistribute dynamic-routing-redistribute-local-only \
    dynamic-routing-vrf-id dynamic-routing-vrf-name dynamic-routing-no-learning \
    dynamic-routing-v4-prefix-nexthop dynamic-routing-v6-prefix-nexthop; do
    soft assert_eq "the router options table has a row for $option" "1" \
      "$(grep -cx -- "$option" <<<"$router_rows" || true)"
  done
  for option in dynamic-routing-maintain-vrf dynamic-routing-port-name dynamic-routing-redistribute \
    dynamic-routing-no-learning routing-protocol-redirect routing-protocols; do
    soft assert_eq "the port options table has a row for $option" "1" \
      "$(grep -cx -- "$option" <<<"$port_rows" || true)"
  done

  # Every option routers.sh writes is one a reader of the example can look up.
  local used
  used="$(grep -oE 'options:[a-z-]+' "$ROUTERS" | sed 's/^options://' | sort -u | grep -v '^chassis$')"
  assert_not_empty "routers.sh sets dynamic routing options" "$used"
  while IFS= read -r option; do
    if grep -qx -- "$option" <<<"$router_rows"$'\n'"$port_rows"; then
      check_passed "$option, which routers.sh sets, has a row"
    else
      soft fail "$option, which routers.sh sets, has no row"
    fi
  done <<<"$used"
}

@test "the five values of dynamic-routing-redistribute are named" {
  local row value
  row="$(section "$PAGE" '## Router options' | grep '^| `dynamic-routing-redistribute` |')"
  for value in connected connected-as-host static nat lb; do
    soft assert_contains "the redistribute row names \`$value\`" "$row" "\`$value\`"
  done
}

# A table row check that cannot fail is no check: drop a row from a copy and
# the extraction has to miss it.
@test "the row extraction misses a row a copy of the page drops" {
  local copy
  copy="$(mktemp "$BATS_TEST_TMPDIR/page.XXXXXX")"
  grep -v '^| `dynamic-routing-vrf-name` |' "$PAGE" >"$copy"
  assert_eq "a copy without the vrf-name row has none" "0" \
    "$(PAGE="$copy" table_row_names '## Router options' | grep -cx 'dynamic-routing-vrf-name' || true)"
}
