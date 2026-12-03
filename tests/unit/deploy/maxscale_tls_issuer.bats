#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the production MaxScale CR takes its client listener and admin
# REST API certificates from the OpenStack DB trust domain. No CI job or lab
# run deploys MaxScale: the kind overlay deletes the CR, and the metal-stack
# lab builds on that overlay. This render is CI's only check of the refs.
# Each test runs kustomize build deploy/bases/infrastructure and checks its
# output:
#
#   1. MaxScale/openstack-db-maxscale renders exactly once.
#   2. It renders in namespace openstack.
#   3. spec.tls.enabled is true.
#   4. spec.tls.listenerCertIssuerRef names the ClusterIssuer
#      openstack-db-ca-issuer (group cert-manager.io).
#   5. spec.tls.adminCertIssuerRef names the same ClusterIssuer.
#   6. spec.tls.listenerCertIssuerRef equals spec.tls.serverCertIssuerRef of
#      MariaDB/openstack-db, so renaming one issuer ref without the other
#      fails.
#   7. to 10. spec.tls.listenerCertSecretRef, adminCertSecretRef,
#      listenerCASecretRef and adminCASecretRef are unset. The webhook
#      rejects a cert Secret ref beside an issuer ref, and a CA ref would
#      replace the ca.crt that cert-manager writes into each certificate
#      Secret.
#   11. ClusterIssuer/openstack-db-ca-issuer renders exactly once.
#
# A field of a MaxScale that does not render reads as empty, not as null, so
# checks 3 to 10 fail together with check 1. render (tests/lib/bats/
# kustomize_render.bash) skips both tests without kustomize or yq, and fails
# them when the build fails or renders nothing.
#
# Usage: bin/bats tests/unit/deploy/maxscale_tls_issuer.bats

load '../../lib/bats/common'
load '../../lib/bats/kustomize_render'

INFRA_DIR="deploy/bases/infrastructure"
RENDERED=""

# The yq suffix that prints a value as compact JSON with sorted keys, and the
# issuer ref both MaxScale certificates use, in that form.
AS_JSON='sort_keys(..) | @json'
ISSUER_REF='{"group":"cert-manager.io","kind":"ClusterIssuer","name":"openstack-db-ca-issuer"}'

# --- Checks 1 to 10: the MaxScale and its TLS block ---
@test "MaxScale openstack/openstack-db-maxscale spec.tls" {
  render "$PROJECT_ROOT/$INFRA_DIR" || return

  local mxs=(MaxScale openstack-db-maxscale) field
  assert_eq "MaxScale/openstack-db-maxscale renders once" "1" "$(count_named "${mxs[@]}")"
  assert_eq "MaxScale/openstack-db-maxscale renders in namespace openstack" "openstack" \
    "$(val "${mxs[@]}" '.metadata.namespace')"
  assert_eq "spec.tls.enabled" "true" "$(val "${mxs[@]}" '.spec.tls.enabled')"
  assert_eq "spec.tls.listenerCertIssuerRef names ClusterIssuer openstack-db-ca-issuer" \
    "$ISSUER_REF" "$(val "${mxs[@]}" ".spec.tls.listenerCertIssuerRef | $AS_JSON")"
  assert_eq "spec.tls.adminCertIssuerRef names ClusterIssuer openstack-db-ca-issuer" \
    "$ISSUER_REF" "$(val "${mxs[@]}" ".spec.tls.adminCertIssuerRef | $AS_JSON")"
  assert_eq "spec.tls.listenerCertIssuerRef equals the MariaDB's spec.tls.serverCertIssuerRef" \
    "$(val MariaDB openstack-db ".spec.tls.serverCertIssuerRef | $AS_JSON")" \
    "$(val "${mxs[@]}" ".spec.tls.listenerCertIssuerRef | $AS_JSON")"
  for field in listenerCertSecretRef adminCertSecretRef listenerCASecretRef adminCASecretRef; do
    soft assert_eq "spec.tls.$field is unset" "null" "$(val "${mxs[@]}" ".spec.tls.$field")"
  done
}

# --- Check 11: the issuer both refs name ---
@test "the ClusterIssuer the refs name" {
  render "$PROJECT_ROOT/$INFRA_DIR" || return

  assert_eq "ClusterIssuer/openstack-db-ca-issuer renders once" "1" \
    "$(count_named ClusterIssuer openstack-db-ca-issuer)"
}
