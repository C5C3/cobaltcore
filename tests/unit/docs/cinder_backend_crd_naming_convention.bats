#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/cinder/cinder-backend-crd.md reference page
# documents the CRD's conditions and its projected-artefact naming convention.
# A CinderBackend projects no Service of its own — it renders one backend
# section and one cinder-volume Deployment under the referenced Cinder — so the
# vocabulary it has to pin down is the condition set (per-backend plus the
# Cinder-side aggregate), the content-hashed projection Secret with its data
# keys, the detach contract, and the extraOptions denylist.
#
#   1. The "## Conditions" section exists and documents every condition type
#      and reason: CredentialsReady with CredentialsNotRequired,
#      CredentialsAvailable, WaitingForCredentials and WaitingForParent,
#      ConfigProjected with WaitingForProjection, the
#      aggregate Ready with AllReady / NotAllReady / Detaching, the Cinder-side
#      BackendsReady with AllBackendsProjected / WaitingForBackends /
#      NoBackends, and the CinderBackendSkipped fault-isolation event.
#   2. The "## Retained Artefacts" section documents the content-hashed
#      <cinder>-backend-<name>-<hash> Secret and its data keys: backend.conf,
#      shares and volume.conf of an NFS backend, ceph.conf and keyring of an
#      RBD one.
#   3. The detach contract names the finalizer, the Job and the tolerated
#      exit code.
#   4. The extraOptions denylist names the keys the projection owns, the RBD
#      key rbd_pool among them.
#
# Usage: bin/bats tests/unit/docs/cinder_backend_crd_naming_convention.bats

load '../../lib/bats/common'

CRD_DOC="$PROJECT_ROOT/docs/reference/cinder/cinder-backend-crd.md"

# --- Test 1: conditions section documents the full condition set ---
test_conditions_documented() {
  echo "Test: '## Conditions' section documents the controller's condition set"

  if [[ ! -f "$CRD_DOC" ]]; then
    fail "$CRD_DOC does not exist"
  fi

  assert_file_matches "conditions heading present" \
    "$CRD_DOC" '^## Conditions'
  assert_file_matches "documents CredentialsReady" \
    "$CRD_DOC" 'CredentialsReady'
  assert_file_matches "documents the CredentialsNotRequired reason" \
    "$CRD_DOC" 'CredentialsNotRequired'
  assert_file_matches "documents the CredentialsAvailable reason" \
    "$CRD_DOC" 'CredentialsAvailable'
  assert_file_matches "documents the WaitingForCredentials reason" \
    "$CRD_DOC" 'WaitingForCredentials'
  assert_file_matches "documents the WaitingForParent reason" \
    "$CRD_DOC" 'WaitingForParent'
  assert_file_matches "documents ConfigProjected" \
    "$CRD_DOC" 'ConfigProjected'
  assert_file_matches "documents the WaitingForProjection reason" \
    "$CRD_DOC" 'WaitingForProjection'
  assert_file_matches "documents the aggregate Ready reason AllReady" \
    "$CRD_DOC" 'AllReady'
  assert_file_matches "documents the Detaching reason" \
    "$CRD_DOC" 'Detaching'
  assert_file_matches "documents the Cinder-side aggregate BackendsReady" \
    "$CRD_DOC" 'BackendsReady'
  assert_file_matches "documents the AllBackendsProjected reason" \
    "$CRD_DOC" 'AllBackendsProjected'
  assert_file_matches "documents the WaitingForBackends reason" \
    "$CRD_DOC" 'WaitingForBackends'
  assert_file_matches "documents the NoBackends reason" \
    "$CRD_DOC" 'NoBackends'
  assert_file_matches "documents the CinderBackendSkipped fault-isolation event" \
    "$CRD_DOC" 'CinderBackendSkipped'
}

# --- Test 2: retained-artefact Secret naming convention ---
test_retained_artefact_naming() {
  echo "Test: '## Retained Artefacts' documents the content-hashed Secret naming"

  assert_file_matches "retained-artefacts heading present" \
    "$CRD_DOC" '^## Retained Artefacts'
  assert_file_matches "documents the <cinder>-backend-<name>-<hash> Secret name" \
    "$CRD_DOC" '<cinder>-backend-<name>-<hash>'
  assert_file_matches "documents the backend.conf data key" \
    "$CRD_DOC" 'backend.conf'
  assert_file_matches "documents the shares data key" \
    "$CRD_DOC" '.shares'
  assert_file_matches "documents the volume.conf data key" \
    "$CRD_DOC" 'volume.conf'
  assert_file_matches "documents the ceph.conf data key" \
    "$CRD_DOC" '`ceph.conf`'
  assert_file_matches "documents the keyring data key" \
    "$CRD_DOC" '`keyring`'
}

# --- Test 3: the detach contract ---
test_detach_contract() {
  echo "Test: the detach contract names the finalizer, the Job and the tolerated exit"

  assert_file_matches "documents the service-remove finalizer" \
    "$CRD_DOC" 'cinder.openstack.c5c3.io/service-remove'
  assert_file_matches "documents the service-remove Job name" \
    "$CRD_DOC" '<cinder>-<name>-service-remove'
  assert_file_matches "documents the tolerated exit code" \
    "$CRD_DOC" 'Exit code 2'
  assert_file_matches "documents the ServiceRemoveJobFailed reason" \
    "$CRD_DOC" 'ServiceRemoveJobFailed'
}

# --- Test 4: the extraOptions denylist ---
test_extra_options_denylist() {
  echo "Test: the extraOptions denylist names the keys the projection owns"

  assert_file_matches "denylist heading present" \
    "$CRD_DOC" '^## extraOptions Denylist'
  assert_file_matches "documents the volume_driver key" \
    "$CRD_DOC" 'volume_driver'
  assert_file_matches "documents the volume_backend_name key" \
    "$CRD_DOC" 'volume_backend_name'
  assert_file_matches "documents the nfs_shares_config key" \
    "$CRD_DOC" 'nfs_shares_config'
  assert_file_matches "documents the image_volume_cache_enabled key" \
    "$CRD_DOC" 'image_volume_cache_enabled'
  assert_file_matches "documents the rbd_pool key" \
    "$CRD_DOC" 'rbd_pool'
}

# The functions stay, with the echo of their name, and are registered one by
# one: as @test blocks, git would no longer see this file as a rename of its
# old script (below 50 percent similarity).
bats_test_function --description "'## Conditions' section documents the controller's condition set" -- test_conditions_documented
bats_test_function --description "'## Retained Artefacts' documents the content-hashed Secret naming" -- test_retained_artefact_naming
bats_test_function --description "the detach contract names the finalizer, the Job and the tolerated exit" -- test_detach_contract
bats_test_function --description "the extraOptions denylist names the keys the projection owns" -- test_extra_options_denylist
