#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/c5c3/keystoneroleassignment-crd.md reference page documents
# the CRD's conditions and the naming contract of the children a KeystoneRoleAssignment
# order projects into the ControlPlane's namespace.
#
#   1. The "### Conditions" section exists and documents the condition type
#      the reconciler owns (AssignmentReady), the aggregate Ready, and the reasons a
#      reader diagnoses a stuck order by: NamespaceNotAssigned,
#      RoleNotAllowed and DuplicateRoleAssignment.
#   2. The projected-child naming convention (the -roleassignment- prefix), the
#      cluster label and the teardown finalizer are documented.
#
# Usage: bin/bats tests/unit/docs/keystoneroleassignment_crd_naming_convention.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

CRD_DOC="$PROJECT_ROOT/docs/reference/c5c3/keystoneroleassignment-crd.md"

# --- Test 1: conditions section documents the full condition set ---
test_conditions_documented() {
  echo "Test: '### Conditions' section documents the reconciler's condition set"

  if [[ ! -f "$CRD_DOC" ]]; then
    fail "$CRD_DOC does not exist"
  fi

  assert_file_matches "conditions heading present" "$CRD_DOC" '^### Conditions'

  local body
  body="$(section "$CRD_DOC" '### Conditions')"
  assert_not_empty "the Conditions section has a body" "$body"
  local term
  for term in AssignmentReady '`Ready`' AllReady NamespaceNotAssigned RoleNotAllowed DuplicateRoleAssignment; do
    soft assert_contains "the Conditions section documents ${term}" "$body" "$term"
  done
}

# --- Test 2: projected-child naming convention ---
test_projected_child_naming() {
  echo "Test: the projected-child naming convention is documented"

  assert_file_matches "documents the -roleassignment- child prefix" \
    "$CRD_DOC" '<metadata.name>-<8 hex>-roleassignment-<discriminator>'
  assert_file_matches "documents the cluster label" \
    "$CRD_DOC" 'c5c3.io/keystoneroleassignment-cluster'
  assert_file_matches "documents the teardown finalizer name" \
    "$CRD_DOC" 'c5c3.io/keystoneroleassignment-teardown'
}

# The functions stay, with the echo of their name, and are registered one by
# one: as @test blocks, git would no longer see this file as a rename of its
# old script (below 50 percent similarity).
bats_test_function --description "'### Conditions' section documents the reconciler's condition set" -- test_conditions_documented
bats_test_function --description "the projected-child naming convention is documented" -- test_projected_child_naming
