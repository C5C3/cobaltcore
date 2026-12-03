#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify deploy/bases/flux/fluxinstance.yaml renders through kustomize with
# the FluxInstance spec. Covers the three
# test_specifications:
#   - kustomize build renders FluxInstance with required spec
#   - kustomize build of kind overlay renders the same FluxInstance
#   - fluxinstance.yaml has SPDX header
# Usage: bin/bats tests/unit/deploy/flux_system_fluxinstance.bats

load '../../lib/bats/common'

FLUXINSTANCE_FILE="$PROJECT_ROOT/deploy/bases/flux/fluxinstance.yaml"
FLUX_SYSTEM_DIR="$PROJECT_ROOT/deploy/bases/flux"
KIND_BASE_DIR="$PROJECT_ROOT/deploy/overlays/kind/base"

# bats sets errexit but not pipefail. Without it, a kustomize or yq that
# fails in front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# --- Test 1: fluxinstance.yaml has SPDX header ---
@test "deploy/bases/flux/fluxinstance.yaml has SPDX header" {
  if [[ ! -f "$FLUXINSTANCE_FILE" ]]; then
    fail "$FLUXINSTANCE_FILE does not exist"
  fi

  local line1 line2 line3
  line1="$(sed -n '1p' "$FLUXINSTANCE_FILE")"
  line2="$(sed -n '2p' "$FLUXINSTANCE_FILE")"
  line3="$(sed -n '3p' "$FLUXINSTANCE_FILE")"

  assert_eq "line 1 is SPDX-FileCopyrightText" \
    "# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company" \
    "$line1"
  assert_eq "line 2 is blank comment" "#" "$line2"
  assert_eq "line 3 is SPDX-License-Identifier Apache-2.0" \
    "# SPDX-License-Identifier: Apache-2.0" \
    "$line3"
}

# --- Test 2: kustomize build deploy/bases/operators/ renders FluxInstance
#             with required spec ---
@test "kustomize build deploy/bases/operators/ renders FluxInstance with required spec" {
  require_tool kustomize
  require_tool yq

  local rendered
  if ! rendered="$(kustomize build "$FLUX_SYSTEM_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $FLUX_SYSTEM_DIR failed"
  fi

  # Extract the FluxInstance document by kind+name+namespace.
  local fi
  fi="$(printf '%s\n' "$rendered" | yq eval-all \
    'select(.kind == "FluxInstance" and .metadata.name == "flux" and .metadata.namespace == "flux-system")' -)"

  if [[ -z "$fi" ]]; then
    fail "FluxInstance/flux in flux-system not found in kustomize build output"
  fi

  # Count occurrences — must be exactly one.
  local count
  count="$(printf '%s\n' "$rendered" | yq eval-all \
    '[select(.kind == "FluxInstance" and .metadata.name == "flux" and .metadata.namespace == "flux-system")] | length' - \
    | awk '{s+=$1} END {print s+0}')"
  assert_eq "exactly one FluxInstance/flux in flux-system" "1" "$count"

  assert_eq "apiVersion is fluxcd.controlplane.io/v1" \
    "fluxcd.controlplane.io/v1" \
    "$(printf '%s\n' "$fi" | yq -r '.apiVersion')"

  assert_eq "spec.distribution.version is 2.x" \
    "2.x" \
    "$(printf '%s\n' "$fi" | yq -r '.spec.distribution.version')"

  assert_eq "spec.distribution.registry is ghcr.io/fluxcd" \
    "ghcr.io/fluxcd" \
    "$(printf '%s\n' "$fi" | yq -r '.spec.distribution.registry')"

  local components
  components="$(printf '%s\n' "$fi" | yq -r '.spec.components | join(",")')"
  assert_eq "spec.components lists the four controllers" \
    "source-controller,kustomize-controller,helm-controller,notification-controller" \
    "$components"

  local cluster
  cluster="$(printf '%s\n' "$fi" | yq -r \
    '[.spec.cluster.type, (.spec.cluster.size // ""), (.spec.cluster.multitenant|tostring), (.spec.cluster.networkPolicy|tostring)] | join("|")')"
  assert_eq "spec.cluster is {type=kubernetes,size=small,multitenant=false,networkPolicy=false}" \
    "kubernetes|small|false|false" \
    "$cluster"

  local has_sync
  has_sync="$(printf '%s\n' "$fi" | yq -r '.spec | has("sync")')"
  assert_eq "spec.sync is NOT present" "false" "$has_sync"
}

# --- Test 3: kustomize build deploy/overlays/kind/base/ includes the FluxInstance
#             unchanged ---
@test "kustomize build deploy/overlays/kind/base/ renders the FluxInstance unchanged" {
  require_tool kustomize
  require_tool yq

  local rendered
  if ! rendered="$(kustomize build "$KIND_BASE_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $KIND_BASE_DIR failed"
  fi

  local count
  count="$(printf '%s\n' "$rendered" | yq eval-all \
    '[select(.kind == "FluxInstance" and .metadata.name == "flux" and .metadata.namespace == "flux-system")] | length' - \
    | awk '{s+=$1} END {print s+0}')"
  assert_eq "exactly one FluxInstance/flux in kind/base build" "1" "$count"

  local version_from_kind
  version_from_kind="$(printf '%s\n' "$rendered" | yq eval-all \
    'select(.kind == "FluxInstance" and .metadata.name == "flux" and .metadata.namespace == "flux-system") | .spec.distribution.version' -)"
  assert_eq "kind overlay FluxInstance distribution.version unchanged (no patch)" \
    "2.x" \
    "$version_from_kind"
}
