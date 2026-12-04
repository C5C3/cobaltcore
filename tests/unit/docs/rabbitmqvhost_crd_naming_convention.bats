#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the docs/reference/c5c3/rabbitmqvhost-crd.md reference page documents
# the CRD's conditions and the two naming contracts a RabbitMQVhost order
# projects: the Secret delivered beside the order and the prefix every child in
# the ControlPlane's namespace carries.
#
#   1. The "### Conditions" section exists and documents the two condition
#      types the reconciler owns (VhostReady, DeliveryReady), the aggregate
#      Ready, and the reasons a reader diagnoses a stuck order by:
#      MessagingNotManaged, MessagingNotPublished and
#      TopologyOperatorNotInstalled.
#   2. The "## Delivered Secret contract" section documents the stable
#      <metadata.name>-credentials name, the six data keys, and the OpenBao
#      path the credentials are backed up to.
#   3. The projected-child naming convention (the -vhost- prefix), the cluster
#      label and the teardown finalizer are documented.
#
# Usage: bin/bats tests/unit/docs/rabbitmqvhost_crd_naming_convention.bats

load '../../lib/bats/common'
load '../../lib/bats/markdown'

CRD_DOC="$PROJECT_ROOT/docs/reference/c5c3/rabbitmqvhost-crd.md"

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
  for term in VhostReady DeliveryReady '`Ready`' AllReady MessagingNotManaged \
    MessagingNotPublished TopologyOperatorNotInstalled; do
    soft assert_contains "the Conditions section documents ${term}" "$body" "$term"
  done
}

# --- Test 2: delivered Secret contract ---
@test "the delivered Secret contract is documented" {
  assert_file_matches "delivered-secret heading present" \
    "$CRD_DOC" '^## Delivered Secret contract'

  local body
  body="$(section "$CRD_DOC" '## Delivered Secret contract')"
  assert_contains "documents the <metadata.name>-credentials Secret name" \
    "$body" '<metadata.name>-credentials'
  local key
  for key in transport_url host port username password vhost; do
    soft assert_contains "documents the ${key} data key" "$body" "\`${key}\`"
  done
  assert_contains "documents the OpenBao backup path" \
    "$body" 'openstack/rabbitmq/<controlplane namespace>/<name>-<hash>-vhost/credentials'
}

# --- Test 3: projected-child naming convention ---
@test "the projected-child naming convention is documented" {
  assert_file_matches "documents the -vhost- child prefix" \
    "$CRD_DOC" '<metadata.name>-<8 hex>-vhost-<discriminator>'
  assert_file_matches "documents the cluster label" \
    "$CRD_DOC" 'c5c3.io/rabbitmqvhost-cluster'
  assert_file_matches "documents the teardown finalizer name" \
    "$CRD_DOC" 'c5c3.io/rabbitmqvhost-teardown'
}
