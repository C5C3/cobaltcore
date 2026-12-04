#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify docs/quick-start.md Step 3 coverage:
#   - The `What happens` table gained a `Step 2b` row for
#     `Install Envoy Gateway + Gateway/openstack-gw`
#   - The `What gets deployed` architecture snapshot lists
#     `envoy-gateway-system   envoy-gateway-*   Ready`
#
#
#
# Usage: bin/bats tests/unit/docs/quick_start_coverage.bats

load '../../lib/bats/common'

QUICK_START="$PROJECT_ROOT/docs/quick-start-extended.md"

setup_file() {
  [[ -f "$QUICK_START" ]] || fail "$QUICK_START does not exist"
}

# bats sets errexit but not pipefail. Without it, a grep that fails in front
# of the sed that reads the 2b row would go unnoticed.
setup() {
  set -o pipefail
}

# --- Test 1: Step 2b row in the "What happens" table ---
# Matches a table row beginning with `| 2b |` describing Envoy Gateway +
# openstack-gw. We check the opening cell and a couple of descriptive
# substrings rather than the full line so we don't break on reword.
test_step_2b_table_row_present() {
  echo "Test: Step 3 'What happens' table contains a 2b row for Envoy Gateway + openstack-gw"

  if ! grep -Eq '^\| 2b \|' "$QUICK_START"; then
    fail "no table row starting with '| 2b |' found"
  fi
  check_passed "found a row starting with '| 2b |'"

  # Extract the single Step 2b row and confirm content.
  local row
  row="$(grep -E '^\| 2b \|' "$QUICK_START" | sed -n 1p)"

  assert_contains "Step 2b row names Envoy Gateway" "$row" "Envoy Gateway"
  assert_contains "Step 2b row names openstack-gw" "$row" "openstack-gw"
}

# --- Test 2: 2b row sits between 2a and 3 ---
test_step_2b_row_position() {
  echo "Test: Step 2b row is positioned between Step 2a and Step 3 in the table"

  local line_2a line_2b line_3
  line_2a="$( { grep -nE '^\| 2a \|' "$QUICK_START" || true; } | sed -n 1p | cut -d: -f1)"
  line_2b="$( { grep -nE '^\| 2b \|' "$QUICK_START" || true; } | sed -n 1p | cut -d: -f1)"
  line_3="$( { grep -nE '^\| 3 \|'  "$QUICK_START" || true; } | sed -n 1p | cut -d: -f1)"

  if [[ -z "$line_2a" || -z "$line_2b" || -z "$line_3" ]]; then
    echo "    2a: '${line_2a:-<none>}'  2b: '${line_2b:-<none>}'  3: '${line_3:-<none>}'"
    fail "could not locate all of Step 2a / 2b / 3 table rows"
  fi

  if (( line_2a < line_2b && line_2b < line_3 )); then
    check_passed "2a (line $line_2a) < 2b (line $line_2b) < 3 (line $line_3)"
  else
    fail "expected 2a < 2b < 3 (got 2a=$line_2a 2b=$line_2b 3=$line_3)"
  fi
}

# --- Test 3: Architecture snapshot lists envoy-gateway-system pod ---
test_snapshot_lists_envoy_gateway() {
  echo "Test: 'What gets deployed' snapshot lists envoy-gateway-system  envoy-gateway-*  Ready"

  # Match the row across whitespace variations. Uses extended regex.
  if grep -Eq 'envoy-gateway-system[[:space:]]+envoy-gateway-\*[[:space:]]+Ready' "$QUICK_START"; then
    check_passed "snapshot contains the envoy-gateway-system entry"
  else
    fail "snapshot missing 'envoy-gateway-system   envoy-gateway-*   Ready'"
  fi
}

# The functions stay, with the echo of their name, and are registered one by
# one: as @test blocks, git would no longer see this file as a rename of its
# old script (below 50 percent similarity).
bats_test_function --description "Step 3 'What happens' table contains a 2b row for Envoy Gateway + openstack-gw" -- test_step_2b_table_row_present
bats_test_function --description "Step 2b row is positioned between Step 2a and Step 3 in the table" -- test_step_2b_row_position
bats_test_function --description "'What gets deployed' snapshot lists envoy-gateway-system  envoy-gateway-*  Ready" -- test_snapshot_lists_envoy_gateway
