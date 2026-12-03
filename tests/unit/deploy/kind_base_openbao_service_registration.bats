#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the OpenBao server config of the kind base overlay, which the
# lab overlay deploy/overlays/metal-stack/base builds on, has no Kubernetes service
# registration:
#   - the kind base renders OpenBao in standalone mode, and its standalone
#     config has no service_registration stanza. The chart grants the Role
#     that lets the server label its own pod only in HA mode. Without it every
#     GET of the pod gets a 403, the server retries every 5 seconds, and
#     OpenBao 2.7.1 leaks one goroutine per retry until the pod is OOMKilled
#     and comes back sealed;
#   - deploy/bases/shared-openbao/ (production) keeps HA mode and its
#     service_registration stanza, for which the chart grants that Role.
#
# Usage: bin/bats tests/unit/deploy/kind_base_openbao_service_registration.bats

load '../../lib/bats/common'

KIND_BASE_DIR="$PROJECT_ROOT/deploy/overlays/kind/base"
FLUX_SYSTEM_DIR="$PROJECT_ROOT/deploy/bases/shared-openbao"
OPENBAO='.kind == "HelmRelease" and .metadata.name == "openbao"'

# render <dir> <file>
# Renders <dir> into <file>; prints kustomize's stderr and fails the test on
# a failed build.
render() {
  local dir="$1" out="$2" err
  if ! err="$(kustomize build "$dir" 2>&1 >"$out")"; then
    echo "$err" | head -20
    fail "kustomize build $dir failed"
  fi
}

# field <file> <path>
# Prints <path> of the OpenBao HelmRelease in <file>.
field() {
  yq eval-all "select(${OPENBAO}) | $2" "$1"
}

setup() {
  require_tool kustomize yq
}

# ---------------------------------------------------------------------------
# Test 1: the kind base runs standalone without service registration
# ---------------------------------------------------------------------------
@test "the kind base's standalone OpenBao has no service registration" {
  local file="$BATS_TEST_TMPDIR/kind.yaml" config
  render "$KIND_BASE_DIR" "$file"

  assert_eq "OpenBao runs in standalone mode" \
    "true" "$(field "$file" '.spec.values.server.standalone.enabled')"
  assert_eq "with HA disabled" \
    "false" "$(field "$file" '.spec.values.server.ha.enabled')"
  config="$(field "$file" '.spec.values.server.standalone.config')"
  assert_contains "the standalone config is the overlay's" "$config" 'storage "raft"'
  assert_not_contains "and has no service_registration stanza" "$config" "service_registration"
}

# ---------------------------------------------------------------------------
# Test 2: production keeps HA mode and its service registration
# ---------------------------------------------------------------------------
@test "deploy/bases/shared-openbao/ keeps HA mode and its service registration" {
  local file="$BATS_TEST_TMPDIR/prod.yaml"
  render "$FLUX_SYSTEM_DIR" "$file"

  assert_eq "production OpenBao runs in HA mode" \
    "true" "$(field "$file" '.spec.values.server.ha.enabled')"
  assert_contains "with the service_registration stanza" \
    "$(field "$file" '.spec.values.server.ha.raft.config')" 'service_registration "kubernetes" {}'
}
