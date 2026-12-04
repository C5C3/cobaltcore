#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/barbican/barbican-crd.md "Sub-Resource Naming
# Convention" section shipped with:
#   1. The section heading "## Sub-Resource Naming Convention" exists.
#   2. The section asserts the bare-CR-name convention — checks for the bare
#      `barbican.openstack.svc.cluster.local:9311` Service DNS example.
#   3. The section names the five derived-resource exceptions: the
#      content-hashed config Secret, the derived db-connection Secret, the
#      db-sync and db-index Jobs, and the db-clean CronJob.
#
# Usage: bin/bats tests/unit/docs/barbican_crd_naming_convention.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

CRD_DOC="$PROJECT_ROOT/docs/reference/barbican/barbican-crd.md"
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
    "barbican-crd.md carries the naming-convention heading" \
    "$CRD_DOC" \
    "^## Sub-Resource Naming Convention"
}

# --- Test 2: bare-name Service DNS example ---
@test "section shows the bare-CR-name Service DNS example" {
  assert_contains \
    "the naming-convention section shows the bare Service DNS name" \
    "$(section_body "$CRD_DOC" "$SECTION_HEADING")" \
    "barbican.openstack.svc.cluster.local:9311"
}

# --- Test 3: the derived-resource exceptions are documented ---
@test "section documents the five derived-resource naming exceptions" {
  local body
  body="$(section_body "$CRD_DOC" "$SECTION_HEADING")"

  assert_contains \
    "the section documents the {name}-config-<hash> Secret" \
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
  assert_contains \
    "the section documents the {name}-db-index Job" \
    "$body" \
    "-db-index"
  assert_contains \
    "the section documents the {name}-db-clean CronJob" \
    "$body" \
    "-db-clean"
}
