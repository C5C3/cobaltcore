#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/glance/glance-crd.md "Sub-Resource Naming
# Convention" section shipped with:
#   1. The section heading "## Sub-Resource Naming Convention" exists.
#   2. The section asserts the bare-CR-name convention — checks for the bare
#      `glance.openstack.svc.cluster.local:9292` Service DNS example.
#   3. The section names the derived-resource exceptions: the content-hashed
#      config ConfigMap and backends Secret, the derived db-connection Secret,
#      and the db-sync Job.
#
# Usage: bin/bats tests/unit/docs/glance_crd_naming_convention.bats

load '../../lib/bats/common'

CRD_DOC="$PROJECT_ROOT/docs/reference/glance/glance-crd.md"

# --- Test 1: heading exists ---
test_heading_exists() {
  echo "Test: '## Sub-Resource Naming Convention' heading exists"

  if [[ ! -f "$CRD_DOC" ]]; then
    fail "$CRD_DOC does not exist"
  fi

  assert_file_matches \
    "glance-crd.md carries the naming-convention heading" \
    "$CRD_DOC" \
    "^## Sub-Resource Naming Convention"
}

# --- Test 2: bare-name Service DNS example ---
test_bare_name_dns_example() {
  echo "Test: section shows the bare-CR-name Service DNS example"

  assert_file_matches \
    "glance-crd.md shows the bare Service DNS name" \
    "$CRD_DOC" \
    "glance.openstack.svc.cluster.local:9292"
}

# --- Test 3: the derived-resource exceptions are documented ---
test_derived_names_documented() {
  echo "Test: section documents the derived-resource naming exceptions"

  assert_file_matches \
    "glance-crd.md documents the {name}-config-<hash> ConfigMap" \
    "$CRD_DOC" \
    "config-<hash>"
  assert_file_matches \
    "glance-crd.md documents the {name}-backends-<hash> Secret" \
    "$CRD_DOC" \
    "backends-<hash>"
  assert_file_contains_fixed \
    "glance-crd.md documents the {name}-db-connection Secret" \
    "$CRD_DOC" \
    "-db-connection"
  assert_file_contains_fixed \
    "glance-crd.md documents the {name}-db-sync Job" \
    "$CRD_DOC" \
    "-db-sync"
}

# The functions stay, with the echo of their name, and are registered one by
# one: as @test blocks, git would no longer see this file as a rename of its
# old script (below 50 percent similarity).
bats_test_function --description "'## Sub-Resource Naming Convention' heading exists" -- test_heading_exists
bats_test_function --description "section shows the bare-CR-name Service DNS example" -- test_bare_name_dns_example
bats_test_function --description "section documents the derived-resource naming exceptions" -- test_derived_names_documented
