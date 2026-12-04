#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/ovn/ovn-chassis-crd.md reference page documents the
# CRD's conditions and the names its children take. An OVNChassis projects two
# DaemonSets, two ConfigMaps and three per-node maintenance Jobs onto the nodes
# it selects, and a fabric chassis adds a route probe Job and one
# FRRConfiguration per fabric node, so the vocabulary it has to pin down is the
# sub-conditions plus the aggregate, RoutesAdvertised, and the component suffix
# each child carries.
#
#   1. The "### Conditions" section exists and documents every condition type:
#      CentralReady, NodesReady, the two DaemonSet conditions OVSReady and
#      ControllerReady, MaintenanceReady, FabricReady, RoutesAdvertised, and
#      the aggregate Ready reason AllReady.
#   2. The "## Sub-Resource Naming Convention" section documents the suffix of
#      every child: the two DaemonSets, the nodes and scripts ConfigMaps, the
#      hashed apply, evacuate and chassis-del Jobs, the route probe Job and the
#      hashed FRRConfiguration.
#
# CRD_DOC overrides the page under test, so the script can also be pointed at a
# scratch copy or at a path that does not exist.
#
# Usage: bin/bats tests/unit/docs/ovn_chassis_crd_naming_convention.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

CRD_DOC="${CRD_DOC:-$PROJECT_ROOT/docs/reference/ovn/ovn-chassis-crd.md}"
SECTION_HEADING="Sub-Resource Naming Convention"

# section_body prints the lines of $CRD_DOC between the "## $SECTION_HEADING"
# heading and the next "## " heading. Test 2 asserts against that body rather
# than the whole file: the nodes ConfigMap and the DaemonSet suffixes also occur
# in the condition table and the node contract, so an unscoped grep would still
# pass with the naming table deleted.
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
  assert_file_matches "documents CentralReady" \
    "$CRD_DOC" \
    'CentralReady'
  assert_file_matches "documents NodesReady" \
    "$CRD_DOC" \
    'NodesReady'
  assert_file_matches "documents OVSReady" \
    "$CRD_DOC" \
    'OVSReady'
  assert_file_matches "documents ControllerReady" \
    "$CRD_DOC" \
    'ControllerReady'
  assert_file_matches "documents MaintenanceReady" \
    "$CRD_DOC" \
    'MaintenanceReady'
  assert_file_matches "documents FabricReady" \
    "$CRD_DOC" \
    'FabricReady'
  assert_file_matches "documents RoutesAdvertised" \
    "$CRD_DOC" \
    'RoutesAdvertised'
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

  assert_contains "documents the {name}-ovs DaemonSet" \
    "$body" \
    '-ovs'
  assert_contains "documents the {name}-ovn-controller DaemonSet" \
    "$body" \
    '-ovn-controller'
  assert_contains "documents the {name}-nodes ConfigMap" \
    "$body" \
    '-nodes'
  assert_contains "documents the {name}-chassis-scripts ConfigMap" \
    "$body" \
    '-chassis-scripts'
  assert_contains "documents the {name}-apply-<hash> Job" \
    "$body" \
    '-apply-'
  assert_contains "documents the {name}-evacuate-<hash> Job" \
    "$body" \
    '-evacuate-'
  assert_contains "documents the {name}-chassis-del-<hash> Job" \
    "$body" \
    '-chassis-del-'
  assert_contains "documents the {name}-route-probe Job" \
    "$body" \
    '{name}-route-probe'
  assert_contains "documents the {name}-fabric-<hash> FRRConfiguration" \
    "$body" \
    '{name}-fabric-<8 hex>'
}
