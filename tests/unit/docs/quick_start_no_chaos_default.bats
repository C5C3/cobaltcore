#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify docs/quick-start.md Step 3 contracts:
#   - The default `make deploy-infra` flow does NOT mention chaos-mesh in
#     the `What happens` table or the `What gets deployed` snapshot.
#   - A `::: tip Enabling Chaos Mesh` block documents the
#     `WITH_CHAOS_MESH=true make deploy-infra` opt-in and links to
#     docs/reference/chaos-e2e-tests.md.
# - The opt-in block carries the feature ID for traceability.
#
#
#
# Usage: bin/bats tests/unit/docs/quick_start_no_chaos_default.bats

load '../../lib/bats/common'

QUICK_START="$PROJECT_ROOT/docs/quick-start-extended.md"

setup_file() {
  [[ -f "$QUICK_START" ]] || fail "$QUICK_START does not exist"

  STEP3_BLOCK="$(extract_step3_block)"
  export STEP3_BLOCK
}

setup() {
  set -o pipefail
}

# Extract the section between "## Step 3: Deploy the infrastructure stack"
# and the next "## Step" so we can scope assertions to Step 3 only. The
# `::: tip Enabling Chaos Mesh` block lives inside Step 3 details.
extract_step3_block() {
  awk '
    /^## Step 3[^[:alnum:]]/ { in_block = 1; print; next }
    in_block && /^## Step / { exit }
    in_block { print }
  ' "$QUICK_START"
}

# --- Test 1: Default `make deploy-infra` flow drops chaos-mesh ---
@test "Step 3 'What happens' table does not mention chaos-mesh in the default flow" {
  # The "What happens" table rows are lines starting with `| <step> |`.
  # Any of those rows mentioning chaos-mesh would mean chaos-mesh is part
  # of the default `make deploy-infra` walkthrough, which contradicts.
  local table_rows
  table_rows="$(printf '%s\n' "$STEP3_BLOCK" | grep -E '^\| [0-9]+[a-z]? \|' || true)"

  if [[ -z "$table_rows" ]]; then
    fail "could not locate any 'What happens' table rows in Step 3"
  fi

  if grep -qiE 'chaos[- ]mesh' <<<"$table_rows"; then
    printf '%s\n' "$table_rows" | grep -iE 'chaos[- ]mesh' | sed 's/^/    > /'
    fail "'What happens' table mentions chaos-mesh in default flow"
  else
    check_passed "no chaos-mesh in 'What happens' table"
  fi
}

# --- Test 2: `What gets deployed` snapshot has no chaos-mesh row ---
@test "'What gets deployed' snapshot does not list a chaos-mesh namespace" {
  # The snapshot is the indented block inside `::: details What gets deployed`.
  # Look for a row that places `chaos-mesh` in the namespace column. The
  # opt-in tip block below the snapshot legitimately uses the string
  # "chaos-mesh" in prose, so we anchor on the space-delimited row format
  # used by the snapshot ("namespace<spaces>workload<spaces>state").
  local snapshot_block
  snapshot_block="$(awk '
    /::: details What gets deployed/ { in_block = 1; next }
    in_block && /^:::$/ { exit }
    in_block { print }
  ' <<<"$STEP3_BLOCK")"

  if [[ -z "$snapshot_block" ]]; then
    fail "could not locate the 'What gets deployed' details block"
  fi

  if grep -qE '^chaos-mesh[[:space:]]' <<<"$snapshot_block"; then
    printf '%s\n' "$snapshot_block" | grep -E '^chaos-mesh[[:space:]]' | sed 's/^/    > /'
    fail "snapshot lists a chaos-mesh namespace row"
  else
    check_passed "snapshot has no chaos-mesh namespace row"
  fi
}

# --- Test 3: Opt-in tip block exists ---
@test "Step 3 contains a '::: tip Enabling Chaos Mesh' block" {
  # VitePress/Markdown custom container syntax for tip blocks.
  if grep -qE '^::: tip Enabling Chaos Mesh' <<<"$STEP3_BLOCK"; then
    check_passed "'::: tip Enabling Chaos Mesh' block found"
  else
    fail "missing '::: tip Enabling Chaos Mesh' block"
  fi
}

# --- Test 4: Tip block documents WITH_CHAOS_MESH=true command ---
@test "Tip block documents 'WITH_CHAOS_MESH=true make deploy-infra'" {
  assert_file_matches \
    "WITH_CHAOS_MESH=true make deploy-infra is documented in quick-start.md" \
    "$QUICK_START" \
    'WITH_CHAOS_MESH=true make deploy-infra'
}

# --- Test 5: Tip block links to chaos-e2e-tests reference doc ---
@test "Tip block links to docs/reference/chaos-e2e-tests.md" {
  # Markdown link form is `(./reference/chaos-e2e-tests.md)` from quick-start.md
  # (sibling docs/ directory traversal). Accept any link that resolves to the
  # chaos-e2e-tests page so future link-style refactors do not break this
  # test unnecessarily.
  if grep -qE '\]\([^)]*chaos-e2e-tests\.md[^)]*\)' <<<"$STEP3_BLOCK"; then
    check_passed "tip block links to chaos-e2e-tests.md"
  else
    fail "tip block missing link to chaos-e2e-tests.md"
  fi
}
