#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/placement/placement-crd.md "Sub-Resource Naming
# Convention" section shipped with:
#   1. The section heading "## Sub-Resource Naming Convention" exists.
#   2. The section asserts the bare-CR-name convention — checks for the bare
#      `placement.openstack.svc.cluster.local:8778` Service DNS example.
#   3. The section names the three derived-resource exceptions: the
#      content-hashed config ConfigMap, the derived db-connection Secret, and
#      the db-sync Job.
#
# Usage: bin/bats tests/unit/docs/placement_crd_naming_convention.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

CRD_DOC="$PROJECT_ROOT/docs/reference/placement/placement-crd.md"
SECTION_HEADING="Sub-Resource Naming Convention"

# section_body prints the lines of $CRD_DOC between the "## $SECTION_HEADING"
# heading and the next "## " heading. Tests 2 and 3 assert against that body
# rather than the whole file, so deleting the section fails the gate even when
# the same strings still appear elsewhere in the doc.
#
# A missing $CRD_DOC yields an empty body, and test 1 reports the missing
# file.

# --- Test 1: heading exists ---
@test "'## Sub-Resource Naming Convention' heading exists" {
  if [[ ! -f "$CRD_DOC" ]]; then
    fail "$CRD_DOC does not exist"
  fi

  assert_file_matches \
    "placement-crd.md carries the naming-convention heading" \
    "$CRD_DOC" \
    "^## Sub-Resource Naming Convention"
}

# --- Test 2: bare-name Service DNS example ---
@test "section shows the bare-CR-name Service DNS example" {
  assert_contains \
    "the naming-convention section shows the bare Service DNS name" \
    "$(section_body "$CRD_DOC" "$SECTION_HEADING")" \
    "placement.openstack.svc.cluster.local:8778"
}

# --- Test 3: the derived-resource exceptions are documented ---
@test "section documents the three derived-resource naming exceptions" {
  local body
  body="$(section_body "$CRD_DOC" "$SECTION_HEADING")"

  assert_contains \
    "the section documents the {name}-config-<hash> ConfigMap" \
    "$body" \
    "config-<hash>"
  assert_contains \
    "the section documents the {name}-db-connection Secret" \
    "$body" \
    "-db-connection"
  assert_contains \
    "the section documents the {name}-db-sync Job" \
    "$body" \
    "-db-sync"
}
