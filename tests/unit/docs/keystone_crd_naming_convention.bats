#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/keystone-crd.md "Sub-Resource Naming Convention"
# section shipped with:
#   1. The section heading "## Sub-Resource Naming Convention"
#      exists.
#   2. The section asserts the new convention (no `-api` suffix) — checks
#      for the bare `keystone.openstack.svc.cluster.local` Service DNS
#      example.
#   3. The section cross-links to the upgrade-flow reference for migration
#      semantics.
#
# Usage: bin/bats tests/unit/docs/keystone_crd_naming_convention.bats

load '../../lib/bats/common'

CRD_DOC="$PROJECT_ROOT/docs/reference/keystone/keystone-crd.md"

# --- Test 1: heading exists ---
test_heading_exists() {
  echo "Test: '## Sub-Resource Naming Convention' heading exists"

  if [[ ! -f "$CRD_DOC" ]]; then
    fail "$CRD_DOC does not exist"
  fi

  assert_file_matches "naming-convention heading present" \
    "$CRD_DOC" \
    '## Sub-Resource Naming Convention'
}

# --- Test 2: section asserts the bare-name convention ---
test_bare_name_convention_described() {
  echo "Test: section describes the bare CR-name convention (no '-api' suffix)"

  assert_file_matches "section calls out 'no \`-api\` suffix'" \
    "$CRD_DOC" \
    'no `-api` suffix'
  assert_file_matches "section shows bare-name Service DNS example" \
    "$CRD_DOC" \
    'keystone.openstack.svc.cluster.local'
}

# --- Test 3: cross-link to the upgrade-flow reference ---
test_cross_link_to_upgrade_flow() {
  echo "Test: section links to keystone-upgrade-flow.md for migration semantics"

  assert_file_matches "cross-link to upgrade-flow reference" \
    "$CRD_DOC" \
    './keystone-upgrade-flow.md'
}

# The functions stay, with the echo of their name, and are registered one by
# one: as @test blocks, git would no longer see this file as a rename of its
# old script (below 50 percent similarity).
bats_test_function --description "'## Sub-Resource Naming Convention' heading exists" -- test_heading_exists
bats_test_function --description "section describes the bare CR-name convention (no '-api' suffix)" -- test_bare_name_convention_described
bats_test_function --description "section links to keystone-upgrade-flow.md for migration semantics" -- test_cross_link_to_upgrade_flow
