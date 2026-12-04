#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/horizon/horizon-crd.md "Sub-Resource Naming
# Convention" section shipped with:
#   1. The section heading "## Sub-Resource Naming Convention" exists.
#   2. The section asserts the bare-CR-name convention — checks for the bare
#      `horizon.openstack.svc.cluster.local` Service DNS example.
#   3. The section names the one derived exception (the content-addressed
#      config ConfigMap).
#
# Usage: bin/bats tests/unit/docs/horizon_crd_naming_convention.bats

load '../../lib/bats/common'

CRD_DOC="$PROJECT_ROOT/docs/reference/horizon/horizon-crd.md"

# --- Test 1: heading exists ---
@test "'## Sub-Resource Naming Convention' heading exists" {
  if [[ ! -f "$CRD_DOC" ]]; then
    fail "$CRD_DOC does not exist"
  fi

  assert_file_matches \
    "horizon-crd.md carries the naming-convention heading" \
    "$CRD_DOC" \
    "^## Sub-Resource Naming Convention"
}

# --- Test 2: bare-name Service DNS example ---
@test "section shows the bare-CR-name Service DNS example" {
  assert_file_matches \
    "horizon-crd.md shows the bare Service DNS name" \
    "$CRD_DOC" \
    "horizon.openstack.svc.cluster.local:8080"
}

# --- Test 3: the derived ConfigMap exception is documented ---
@test "section documents the content-addressed ConfigMap exception" {
  assert_file_matches \
    "horizon-crd.md documents the {name}-config-<hash> exception" \
    "$CRD_DOC" \
    "config-<content-hash>"
}
