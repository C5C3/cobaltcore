#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/keystone-upgrade-flow.md "Sub-Resource Rename"
# callout shipped with:
#   1. The section heading "## Sub-Resource Rename" exists.
#   2. The callout enumerates the affected sub-resource kinds.
#   3. The callout describes catalog self-heal via `keystone-manage bootstrap`.
#   4. The callout documents the two operator workflows (Generation bump and
#      manual `openstack endpoint set`).
#   5. The callout cross-links to the CRD reference's naming-convention
#      section.
#
# Usage: bin/bats tests/unit/docs/keystone_upgrade_flow_cc0095_callout.bats

load '../../lib/bats/common'

UPGRADE_DOC="$PROJECT_ROOT/docs/reference/keystone/keystone-upgrade-flow.md"

# --- Test 1: callout heading exists ---
test_callout_heading_exists() {
  echo "Test: '## Sub-Resource Rename' heading exists"

  if [[ ! -f "$UPGRADE_DOC" ]]; then
    fail "$UPGRADE_DOC does not exist"
  fi

  assert_file_matches "rename callout heading present" \
    "$UPGRADE_DOC" \
    '## Sub-Resource Rename'
}

# --- Test 2: affected sub-resources enumerated ---
test_affected_sub_resources_listed() {
  echo "Test: callout enumerates the affected sub-resource kinds"

  assert_file_matches "Deployment listed as affected"            "$UPGRADE_DOC" 'Deployment'
  assert_file_matches "Service (ClusterIP) listed as affected"   "$UPGRADE_DOC" 'Service'
  assert_file_matches "PodDisruptionBudget listed as affected"   "$UPGRADE_DOC" 'PodDisruptionBudget'
  assert_file_matches "HorizontalPodAutoscaler listed"           "$UPGRADE_DOC" 'HorizontalPodAutoscaler'
  assert_file_matches "NetworkPolicy listed as affected"         "$UPGRADE_DOC" 'NetworkPolicy'
  assert_file_matches "HTTPRoute listed as affected"             "$UPGRADE_DOC" 'HTTPRoute'
}

# --- Test 3: catalog self-heal via keystone-manage bootstrap ---
test_catalog_self_heal_described() {
  echo "Test: callout describes catalog self-heal via keystone-manage bootstrap"

  assert_file_matches "catalog self-heal mentions keystone-manage bootstrap" \
    "$UPGRADE_DOC" \
    'keystone-manage bootstrap'
  assert_file_matches "callout mentions catalog self-heal" \
    "$UPGRADE_DOC" \
    'self-heal'
}

# --- Test 4: two operator workflows documented ---
test_two_operator_workflows_documented() {
  echo "Test: callout documents Generation bump and manual openstack endpoint set workflows"

  assert_file_matches "workflow 1: Generation bump" \
    "$UPGRADE_DOC" \
    'Generation bump'
  assert_file_matches "workflow 2: openstack endpoint set" \
    "$UPGRADE_DOC" \
    'openstack endpoint set'
}

# --- Test 5: cross-link to CRD naming-convention section ---
test_cross_link_to_crd_naming_convention() {
  echo "Test: callout cross-links to keystone-crd.md naming-convention section"

  assert_file_matches "cross-link to CRD naming-convention anchor" \
    "$UPGRADE_DOC" \
    './keystone-crd.md#sub-resource-naming-convention'
}

# The functions stay, with the echo of their name, and are registered one by
# one: as @test blocks, git would no longer see this file as a rename of its
# old script (below 50 percent similarity).
bats_test_function --description "'## Sub-Resource Rename' heading exists" -- test_callout_heading_exists
bats_test_function --description "callout enumerates the affected sub-resource kinds" -- test_affected_sub_resources_listed
bats_test_function --description "callout describes catalog self-heal via keystone-manage bootstrap" -- test_catalog_self_heal_described
bats_test_function --description "callout documents Generation bump and manual openstack endpoint set workflows" -- test_two_operator_workflows_documented
bats_test_function --description "callout cross-links to keystone-crd.md naming-convention section" -- test_cross_link_to_crd_naming_convention
