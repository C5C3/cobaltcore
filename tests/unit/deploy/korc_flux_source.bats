#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the K-ORC Flux source checks out only the directory its
# Kustomization builds:
#   - deploy/bases/operators/sources/k-orc.yaml sets spec.sparseCheckout. Without
#     it the source-controller populates the worktree with the tip of upstream
#     main and then hard-resets to the pinned commit, and that reset removes
#     every path the tip has and the pin lacks. Upstream added the symlink
#     charts/orc-crds/crds -> ../../config/crd/bases after the pin; go-git
#     fails to remove it ("remove .../config/crd/bases: directory not empty"),
#     the source never becomes Ready, and the c5c3-operator crash-loops for
#     want of the K-ORC CRDs. A sparse checkout starts from an empty worktree,
#     so nothing outside the listed directories is ever removed.
#   - the spec.path of deploy/bases/operators/releases/k-orc.yaml lies inside a
#     sparse directory, so a path change (the planned return to ./dist) cannot
#     leave the Kustomization pointing at a directory the checkout skipped.
#   - the production overlay, the kind base and the metal-stack base all
#     render the field.
#   - hack/deploy-infra.sh stops when the k-orc Kustomization does not become
#     Ready on the CONTROLPLANE_OPERATORS=flux path. It used to log "not Ready
#     yet (continuing)" and finish, which left a deploy that reported success
#     with a c5c3-operator that could not start.
# Usage: bin/bats tests/unit/deploy/korc_flux_source.bats

load '../../lib/bats/common'

KORC_SOURCE_YAML="$PROJECT_ROOT/deploy/bases/operators/sources/k-orc.yaml"
KORC_RELEASE_YAML="$PROJECT_ROOT/deploy/bases/operators/releases/k-orc.yaml"
DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# bats sets errexit but not pipefail. Without it, a kustomize or yq that
# fails in front of a pipe would go unnoticed.
setup() {
  set -o pipefail
}

# The entries of spec.sparseCheckout in the source manifest, one per line.
sparse_dirs() {
  awk '
    /^  sparseCheckout:[[:space:]]*$/ { in_list = 1; next }
    in_list && /^[[:space:]]*#/ { next }
    in_list && /^    - / { sub(/^    - /, ""); gsub(/["'\'']/, ""); print; next }
    in_list { in_list = 0 }
  ' "$KORC_SOURCE_YAML"
}

# --- Test 1: the source declares a sparse checkout ---
#             (source-level, no tools required)
@test "deploy/bases/operators/sources/k-orc.yaml sets spec.sparseCheckout" {
  assert_not_empty "GitRepository/k-orc lists at least one sparse checkout directory" \
    "$(sparse_dirs)"
}

# --- Test 2: the Kustomization path lies inside a sparse directory ---
#             (source-level, no tools required)
@test "the k-orc Kustomization builds a path the sparse checkout materialises" {
  local path dir covered=0
  path="$(awk '/^  path:[[:space:]]*/{print $2; exit}' "$KORC_RELEASE_YAML")"
  assert_not_empty "Kustomization/k-orc carries a spec.path" "$path"
  path="${path#./}"

  while IFS= read -r dir; do
    [[ -z "$dir" ]] && continue
    dir="${dir#./}"
    dir="${dir%/}"
    if [[ "$path" == "$dir" || "$path" == "$dir"/* ]]; then
      covered=1
    fi
  done < <(sparse_dirs)

  assert_eq "spec.path '${path}' is inside a spec.sparseCheckout directory" "1" "$covered"
}

# --- Test 3: every overlay that ships the source renders the field ---
@test "the production, kind and metal-stack overlays render GitRepository/k-orc with spec.sparseCheckout" {
  local overlays=(deploy/bases/operators deploy/overlays/kind/base deploy/overlays/metal-stack/base)

  require_tool kustomize
  require_tool yq

  # An empty source list must not match an overlay that renders none either.
  local expected overlay rendered
  expected="$(sparse_dirs | paste -sd, -)"
  expected="${expected:-<no spec.sparseCheckout in the source manifest>}"

  for overlay in "${overlays[@]}"; do
    if ! rendered="$(kustomize build "$PROJECT_ROOT/$overlay" 2>&1)"; then
      echo "$rendered" | head -20
      soft fail "kustomize build $overlay failed"
      continue
    fi
    soft assert_eq "$overlay renders GitRepository/k-orc spec.sparseCheckout" \
      "$expected" \
      "$(printf '%s\n' "$rendered" | yq eval-all -r \
        'select(.kind == "GitRepository" and .metadata.name == "k-orc" and .metadata.namespace == "flux-system") | .spec.sparseCheckout // [] | join(",")' -)"
  done
}

# --- Test 4: deploy-infra.sh fails when the k-orc Kustomization is not Ready ---
#             (source-level, no tools required)
@test "hack/deploy-infra.sh exits when kustomization/k-orc does not become Ready" {
  # The wait and its failure branch form one block that ends at the first
  # blank line.
  local block
  block="$(awk '
    /kubectl wait kustomization\/k-orc -n flux-system/ { in_block = 1 }
    in_block && /^[[:space:]]*$/ { exit }
    in_block { print }
  ' "$DEPLOY_INFRA_SH")"

  assert_not_empty "the flux path waits on kustomization/k-orc" "$block"
  assert_contains "a wait that fails ends the run" "$block" "exit 1"
  assert_contains "the failure prints the state of the K-ORC source" \
    "$block" "kubectl get gitrepository/k-orc kustomization/k-orc"
  assert_file_not_matches "the tolerant k-orc wait is gone" \
    "$DEPLOY_INFRA_SH" "k-orc Kustomization not Ready yet (continuing)"
}
