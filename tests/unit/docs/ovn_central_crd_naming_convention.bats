#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/ovn/ovn-central-crd.md reference page documents the
# CRD's conditions and the names its children take. An OVNCentral projects two
# Raft databases, northd, an optional relay and a backup pair into one
# namespace, so the vocabulary it has to pin down is the seven sub-conditions
# plus the aggregate, and the component suffix each child carries.
#
#   1. The "### Conditions" section exists and documents every condition type:
#      TLSReady, the two database conditions NorthboundReady and
#      SouthboundReady, EndpointsReady, NorthdReady, RelayReady, BackupReady,
#      and the aggregate Ready with its AllReady reason.
#   2. The "## Sub-Resource Naming Convention" section documents the suffix of
#      every child: the two database StatefulSets, the per-member pods and
#      Services, northd, the relay, the server and client Secrets, the scripts
#      ConfigMap and the backup claim plus CronJob.
#
# CRD_DOC overrides the page under test, so the script can also be pointed at a
# scratch copy or at a path that does not exist.
#
# Usage: bin/bats tests/unit/docs/ovn_central_crd_naming_convention.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

CRD_DOC="${CRD_DOC:-$PROJECT_ROOT/docs/reference/ovn/ovn-central-crd.md}"
SECTION_HEADING="Sub-Resource Naming Convention"

# section_body prints the lines of $CRD_DOC between the "## $SECTION_HEADING"
# heading and the next "## " heading. Test 2 asserts against that body rather
# than the whole file: the backup and client suffixes also occur in the Backup
# and Status sections, so an unscoped grep would still pass with the naming
# table deleted.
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
  assert_file_matches "documents TLSReady" \
    "$CRD_DOC" \
    'TLSReady'
  assert_file_matches "documents NorthboundReady" \
    "$CRD_DOC" \
    'NorthboundReady'
  assert_file_matches "documents SouthboundReady" \
    "$CRD_DOC" \
    'SouthboundReady'
  assert_file_matches "documents EndpointsReady" \
    "$CRD_DOC" \
    'EndpointsReady'
  assert_file_matches "documents NorthdReady" \
    "$CRD_DOC" \
    'NorthdReady'
  assert_file_matches "documents RelayReady" \
    "$CRD_DOC" \
    'RelayReady'
  assert_file_matches "documents BackupReady" \
    "$CRD_DOC" \
    'BackupReady'
  # The aggregate is matched with its backticks: a bare 'Ready' is a substring
  # of every sub-condition above and would pass on a page that never names it.
  assert_file_matches "documents the aggregate Ready condition" \
    "$CRD_DOC" \
    "\`Ready\`"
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

  assert_contains "documents the {name}-nb StatefulSet and headless Service" \
    "$body" \
    '-nb'
  assert_contains "documents the {name}-sb StatefulSet and headless Service" \
    "$body" \
    '-sb'
  assert_contains "documents the {name}-nb-0 per-member pod and Service" \
    "$body" \
    '-nb-0'
  assert_contains "documents the {name}-northd Deployment" \
    "$body" \
    '-northd'
  assert_contains "documents the {name}-sb-relay Deployment and Service" \
    "$body" \
    '-sb-relay'
  assert_contains "documents the {name}-client Secret" \
    "$body" \
    '-client'
  assert_contains "documents the {name}-nb-server Secret" \
    "$body" \
    '-nb-server'
  assert_contains "documents the {name}-central-scripts ConfigMap" \
    "$body" \
    '-central-scripts'
  assert_contains "documents the {name}-backup claim and CronJob" \
    "$body" \
    '-backup'
}
