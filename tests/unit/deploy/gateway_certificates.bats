#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the subject of the Gateway certificates. The CA file of the
# metal-stack quick start (docs/quick-start-metal-stack.md, Part 1, Step 7)
# holds every TLS Secret in openstack whose name ends in -nip-io-tls, so the
# suite checks every Certificate of that Secret name in the render of
# deploy/overlays/kind/infrastructure, which the lab's infrastructure overlay takes as
# its base, whatever file declares it:
#
#   1. There are twelve, the count the page names, and each has one dnsNames
#      entry and a commonName equal to it.
#   2. No two name the same commonName.
#
# The issuer is self-signed, so a Certificate without a commonName gets an
# empty subject and issuer. OpenSSL finds a trust anchor by its subject and,
# of several such certificates in one CA file, trusts only the first. On the
# lab only the first hostname verified (#1189).
#
# The tests skip when kustomize or yq is not on PATH.
#
# Usage: bin/bats tests/unit/deploy/gateway_certificates.bats

load '../../lib/bats/common'
load '../../lib/bats/kustomize_render'

INFRASTRUCTURE_DIR="$PROJECT_ROOT/deploy/overlays/kind/infrastructure"

# gateway_certificates <yq expression>
# <expression> over every rendered Certificate in openstack whose Secret name
# ends in -nip-io-tls, the Secrets Part 1, Step 7 collects into its CA file.
gateway_certificates() {
  printf '%s\n' "$RENDERED" |
    yq -N -r "select(.kind == \"Certificate\" and .metadata.namespace == \"openstack\"
      and (.spec.secretName | test(\"-nip-io-tls\$\"))) | $1" -
}

# --- Test 1: one hostname per Certificate, named as its subject ---
@test "each Gateway Certificate names its one hostname as commonName" {
  render "$INFRASTRUCTURE_DIR" || return

  assert_eq "the CA file collects twelve Gateway Certificates" "12" \
    "$(gateway_certificates '.metadata.name' | grep -c .)"
  assert_eq "the Gateway Certificates without one hostname named as commonName" "" \
    "$(gateway_certificates \
      'select((.spec.dnsNames | length) != 1 or .spec.commonName != .spec.dnsNames[0]) | .metadata.name' |
      tr '\n' ' ')"
}

# --- Test 2: the subjects differ ---
@test "no two Gateway Certificates share a commonName" {
  render "$INFRASTRUCTURE_DIR" || return

  assert_eq "the commonNames that occur more than once" "" \
    "$(gateway_certificates '.spec.commonName' | sort | uniq -d | tr '\n' ' ')"
}
