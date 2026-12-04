#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/c5c3/keystoneapplicationcredential-crd.md reference
# page documents the CRD's conditions and the two naming contracts a
# KeystoneApplicationCredential order projects: the Secret delivered beside the
# order and the prefix every child in the ControlPlane's namespace carries.
#
#   1. The "### Conditions" section exists and documents the two condition
#      types the reconciler owns (CredentialReady, DeliveryReady), the
#      aggregate Ready, and the reasons a reader diagnoses a stuck order by:
#      NamespaceNotAssigned, NoRoleOnProject, CredentialFailed and
#      KeystoneNotPublished.
#   2. The "## Delivered Secret contract" section documents the stable
#      <metadata.name>-credentials name, the three data keys (clouds.yaml,
#      application_credential_id and application_credential_secret), and the
#      OpenBao path the credential is backed up to.
#   3. The projected-child naming convention (the -applicationcredential-
#      prefix), the cluster label and the teardown finalizer are documented.
#
# Usage: bin/bats tests/unit/docs/keystoneapplicationcredential_crd_naming_convention.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

CRD_DOC="$PROJECT_ROOT/docs/reference/c5c3/keystoneapplicationcredential-crd.md"

# --- Test 1: conditions section documents the full condition set ---
@test "'### Conditions' section documents the reconciler's condition set" {
  if [[ ! -f "$CRD_DOC" ]]; then
    fail "$CRD_DOC does not exist"
  fi

  assert_file_matches "conditions heading present" "$CRD_DOC" '^### Conditions'

  local body
  body="$(section "$CRD_DOC" '### Conditions')"
  assert_not_empty "the Conditions section has a body" "$body"
  local term
  for term in CredentialReady DeliveryReady '`Ready`' AllReady NamespaceNotAssigned \
    NoRoleOnProject CredentialFailed KeystoneNotPublished; do
    soft assert_contains "the Conditions section documents ${term}" "$body" "$term"
  done
}

# --- Test 2: delivered Secret contract ---
@test "the delivered Secret contract is documented" {
  assert_file_matches "delivered-secret heading present" \
    "$CRD_DOC" '^## Delivered Secret contract'

  local body key
  body="$(section "$CRD_DOC" '## Delivered Secret contract')"
  assert_contains "documents the <metadata.name>-credentials Secret name" \
    "$body" '<metadata.name>-credentials'
  for key in '`clouds.yaml`' '`application_credential_id`' '`application_credential_secret`'; do
    soft assert_contains "documents the ${key} data key" "$body" "$key"
  done
  assert_contains "documents the OpenBao backup path" "$body" \
    'openstack/keystone/<controlplane namespace>/<name>-<hash>-applicationcredential/service-accounts/application-credential'
}

# --- Test 3: projected-child naming convention ---
@test "the projected-child naming convention is documented" {
  assert_file_matches "documents the -applicationcredential- child prefix" \
    "$CRD_DOC" '<metadata.name>-<8 hex>-applicationcredential-<discriminator>'
  assert_file_matches "documents the cluster label" \
    "$CRD_DOC" 'c5c3.io/keystoneapplicationcredential-cluster'
  assert_file_matches "documents the teardown finalizer name" \
    "$CRD_DOC" 'c5c3.io/keystoneapplicationcredential-teardown'
}
