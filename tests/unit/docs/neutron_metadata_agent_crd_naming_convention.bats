#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/neutron/neutron-metadata-agent-crd.md reference page
# documents the CRD's conditions and the names its children take. A
# NeutronMetadataAgent projects one DaemonSet onto the nodes of the OVNChassis
# it references, plus the config ConfigMap and the transport-url Secret that
# DaemonSet mounts, so the vocabulary it has to pin down is the three
# sub-conditions plus the aggregate, and the suffix each of the three children
# carries.
#
#   1. The "### Conditions" section exists and documents every condition type:
#      ChassisReady, SecretsReady, DaemonSetReady, and the aggregate Ready
#      reason AllReady.
#   2. The "## Sub-Resource Naming Convention" section documents the
#      metadata-agent DaemonSet, the content-addressed config ConfigMap and the
#      derived transport-url Secret.
#
# CRD_DOC overrides the page under test, so the script can also be pointed at a
# scratch copy or at a path that does not exist.
#
# Usage: bin/bats tests/unit/docs/neutron_metadata_agent_crd_naming_convention.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

CRD_DOC="${CRD_DOC:-$PROJECT_ROOT/docs/reference/neutron/neutron-metadata-agent-crd.md}"
SECTION_HEADING="Sub-Resource Naming Convention"

# section_body prints the lines of $CRD_DOC between the "## $SECTION_HEADING"
# heading and the next "## " heading. Test 2 asserts against that body rather
# than the whole file: the metadata-agent suffix is also the component label
# value quoted elsewhere on the page, so an unscoped grep would still pass with
# the naming table deleted.
#
# A missing $CRD_DOC yields an empty body, and test 1 reports the missing
# file.

# --- Test 1: conditions section documents the full condition set ---
@test "'### Conditions' section documents the reconciler's condition set" {
  if [[ ! -f "$CRD_DOC" ]]; then
    fail "$CRD_DOC does not exist"
  fi

  assert_file_matches "conditions heading present" \
    "$CRD_DOC" \
    '^### Conditions'
  assert_file_matches "documents ChassisReady" \
    "$CRD_DOC" \
    'ChassisReady'
  assert_file_matches "documents SecretsReady" \
    "$CRD_DOC" \
    'SecretsReady'
  assert_file_matches "documents DaemonSetReady" \
    "$CRD_DOC" \
    'DaemonSetReady'
  assert_file_matches "documents the aggregate Ready reason AllReady" \
    "$CRD_DOC" \
    'AllReady'
}

# --- Test 2: every child's naming suffix is documented ---
@test "'## Sub-Resource Naming Convention' documents every child suffix" {
  assert_file_matches "naming-convention heading present" \
    "$CRD_DOC" \
    '^## Sub-Resource Naming Convention'

  local body
  body="$(section_body "$CRD_DOC" "$SECTION_HEADING")"

  assert_contains "documents the {name}-metadata-agent DaemonSet" \
    "$body" \
    '-metadata-agent'
  assert_contains "documents the {name}-config-<hash> ConfigMap" \
    "$body" \
    'config-<hash>'
  assert_contains "documents the {name}-transport-url Secret" \
    "$body" \
    '-transport-url'
}
