#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the Chaos Mesh opt-in overlay:
#   - deploy/bases/operators/kustomization.yaml no longer references
#     sources/chaos-mesh.yaml or releases/chaos-mesh.yaml in its resources
#     list, and the corresponding files are no longer present under
#     deploy/bases/operators/{sources,releases}/ (they were relocated into the opt-in overlay so the overlay is self-contained).
#   - deploy/bases/operators/namespaces.yaml no longer creates the chaos-mesh
#     Namespace.
#   - deploy/overlays/kind/base/kustomization.yaml no longer carries the chaos-mesh
#     HelmRelease patch (kustomize would otherwise refuse to render with a
#     missing target).
#   - deploy/overlays/kind/chaos-mesh/kustomization.yaml exists, references the
#     local source/release/namespace files (no parent-directory paths),
#     and carries the kind-tuning patch.
#   - kustomize build of all three overlays renders the expected document
#     set under the default LoadRestrictionsRootOnly security check
#     (no --load-restrictor flag): production renders no chaos-mesh
#     resources; kind/base succeeds without an orphan patch error;
#     kind/chaos-mesh renders Namespace + HelmRepository + HelmRelease
#     with the kind-tuning values applied and dependsOn: cert-manager
#     preserved.
# Usage: bin/bats tests/unit/deploy/chaos_mesh_overlay.bats

load '../../lib/bats/common'

FLUX_SYSTEM_DIR="$PROJECT_ROOT/deploy/bases/operators"
FLUX_SYSTEM_KUSTOMIZATION="$FLUX_SYSTEM_DIR/kustomization.yaml"
FLUX_SYSTEM_NAMESPACES="$FLUX_SYSTEM_DIR/namespaces.yaml"
FLUX_SYSTEM_CHAOS_SOURCE="$FLUX_SYSTEM_DIR/sources/chaos-mesh.yaml"
FLUX_SYSTEM_CHAOS_RELEASE="$FLUX_SYSTEM_DIR/releases/chaos-mesh.yaml"
KIND_BASE_DIR="$PROJECT_ROOT/deploy/overlays/kind/base"
KIND_BASE_KUSTOMIZATION="$KIND_BASE_DIR/kustomization.yaml"
KIND_CHAOS_DIR="$PROJECT_ROOT/deploy/overlays/kind/chaos-mesh"
KIND_CHAOS_KUSTOMIZATION="$PROJECT_ROOT/deploy/bases/chaos-mesh/kustomization.yaml"
KIND_CHAOS_NAMESPACE="$PROJECT_ROOT/deploy/bases/chaos-mesh/namespace.yaml"
KIND_CHAOS_SOURCE="$PROJECT_ROOT/deploy/bases/chaos-mesh/source.yaml"
KIND_CHAOS_RELEASE="$PROJECT_ROOT/deploy/bases/chaos-mesh/release.yaml"

# --- Test 1: production overlay no longer lists chaos-mesh source/release
#             files in its resources block ---
@test "deploy/bases/operators/kustomization.yaml resources list contains no chaos-mesh entries" {
  if [[ ! -f "$FLUX_SYSTEM_KUSTOMIZATION" ]]; then
    fail "$FLUX_SYSTEM_KUSTOMIZATION does not exist"
  fi

  # Match a list-item entry exactly (`- sources/chaos-mesh.yaml`); a comment
  # mentioning the path is fine and expected.
  local source_entry release_entry
  source_entry="$( { grep -E '^[[:space:]]*-[[:space:]]+sources/chaos-mesh\.yaml[[:space:]]*$' "$FLUX_SYSTEM_KUSTOMIZATION" || true; } | wc -l)"
  release_entry="$( { grep -E '^[[:space:]]*-[[:space:]]+releases/chaos-mesh\.yaml[[:space:]]*$' "$FLUX_SYSTEM_KUSTOMIZATION" || true; } | wc -l)"

  assert_eq "no '- sources/chaos-mesh.yaml' entry in resources list" "0" "${source_entry// /}"
  assert_eq "no '- releases/chaos-mesh.yaml' entry in resources list" "0" "${release_entry// /}"
}

# --- Test 2: chaos-mesh source/release files live INSIDE the opt-in shared base
#             so the overlay is self-contained — kustomize build does not need
#             --load-restrictor=LoadRestrictionsNone (/) ---
@test "chaos-mesh source/release files live inside the opt-in shared base" {
  if [[ -f "$KIND_CHAOS_SOURCE" ]]; then
    check_passed "$KIND_CHAOS_SOURCE exists"
  else
    fail "$KIND_CHAOS_SOURCE missing — overlay must be self-contained"
  fi

  if [[ -f "$KIND_CHAOS_RELEASE" ]]; then
    check_passed "$KIND_CHAOS_RELEASE exists"
  else
    fail "$KIND_CHAOS_RELEASE missing — overlay must be self-contained"
  fi

  # The legacy on-disk locations under deploy/bases/operators/ must be gone:
  # leaving stale duplicates would invite drift between the production-omitted
  # files and the overlay-active copies. kubectl apply -k cannot pass
  # --load-restrictor (kubernetes/kubectl#948), so the overlay MUST be
  # self-contained, and the only reason to keep the flux-system copies would
  # be to support a parent-directory reference that no longer exists.
  if [[ -f "$FLUX_SYSTEM_CHAOS_SOURCE" ]]; then
    fail "$FLUX_SYSTEM_CHAOS_SOURCE still exists — should have been moved into the overlay"
  else
    check_passed "$FLUX_SYSTEM_CHAOS_SOURCE no longer present (relocated)"
  fi

  if [[ -f "$FLUX_SYSTEM_CHAOS_RELEASE" ]]; then
    fail "$FLUX_SYSTEM_CHAOS_RELEASE still exists — should have been moved into the overlay"
  else
    check_passed "$FLUX_SYSTEM_CHAOS_RELEASE no longer present (relocated)"
  fi
}

# --- Test 3: production namespaces.yaml no longer declares the chaos-mesh
#             Namespace ---
@test "deploy/bases/operators/namespaces.yaml no longer creates the chaos-mesh Namespace" {
  if [[ ! -f "$FLUX_SYSTEM_NAMESPACES" ]]; then
    fail "$FLUX_SYSTEM_NAMESPACES does not exist"
  fi

  # `name: chaos-mesh` would only appear as a metadata.name of a Namespace
  # in this file; comments referencing the opt-in overlay path are fine
  # because they are not `name:` keys.
  local hits
  hits="$( { grep -E '^[[:space:]]*name:[[:space:]]+chaos-mesh[[:space:]]*$' "$FLUX_SYSTEM_NAMESPACES" || true; } | wc -l)"
  assert_eq "no 'name: chaos-mesh' Namespace entry in namespaces.yaml" "0" "${hits// /}"
}

# --- Test 4: deploy/overlays/kind/base/kustomization.yaml no longer carries a patch
#             whose target is the chaos-mesh HelmRelease ---
@test "deploy/overlays/kind/base/kustomization.yaml no longer patches the chaos-mesh HelmRelease" {
  if [[ ! -f "$KIND_BASE_KUSTOMIZATION" ]]; then
    fail "$KIND_BASE_KUSTOMIZATION does not exist"
  fi

  require_tool yq

  # Walk every patch entry's target.name and assert none equals chaos-mesh.
  # `yq -r` returns "null" for missing keys, which we filter out. Any
  # remaining "chaos-mesh" line is a violation.
  local patch_target_hits
  patch_target_hits="$(yq -r '.patches[]?.target.name // ""' "$KIND_BASE_KUSTOMIZATION" 2>/dev/null \
    | grep -c '^chaos-mesh$' || true)"

  assert_eq "no patch in kind/base/kustomization.yaml targets HelmRelease/chaos-mesh" \
    "0" "${patch_target_hits// /}"
}

# --- Test 5: deploy/overlays/kind/chaos-mesh/ overlay exists with the expected
#             on-disk shape ---
@test "deploy/overlays/kind/chaos-mesh/{kustomization,namespace}.yaml exist with SPDX + Feature ID" {
  if [[ ! -f "$KIND_CHAOS_KUSTOMIZATION" ]]; then
    fail "$KIND_CHAOS_KUSTOMIZATION does not exist"
  fi

  if [[ ! -f "$KIND_CHAOS_NAMESPACE" ]]; then
    fail "$KIND_CHAOS_NAMESPACE does not exist"
  fi

  assert_file_matches "kustomization.yaml has SPDX FileCopyrightText header" \
    "$KIND_CHAOS_KUSTOMIZATION" \
    "SPDX-FileCopyrightText: Copyright 2026 SAP SE"
  assert_file_matches "kustomization.yaml has SPDX-License-Identifier: Apache-2.0" \
    "$KIND_CHAOS_KUSTOMIZATION" \
    "SPDX-License-Identifier: Apache-2.0"
  assert_file_matches "kustomization.yaml references the local source.yaml" \
    "$KIND_CHAOS_KUSTOMIZATION" \
    "source.yaml$"
  assert_file_matches "kustomization.yaml references the local release.yaml" \
    "$KIND_CHAOS_KUSTOMIZATION" \
    "release.yaml$"
  assert_file_matches "kustomization.yaml lists the inline namespace.yaml" \
    "$KIND_CHAOS_KUSTOMIZATION" \
    "namespace.yaml"

  # Pin the no-parent-dir contract: a `../../` reference would re-introduce
  # the kubectl#948 load-restrictor failure documented at the top of this
  # test file.
  local parent_refs
  parent_refs="$( { grep -E '^[[:space:]]*-[[:space:]]+\.\./\.\.' "$KIND_CHAOS_KUSTOMIZATION" || true; } | wc -l)"
  assert_eq "kustomization.yaml has no '../../' parent-directory resource entries" \
    "0" "${parent_refs// /}"

  assert_file_matches "namespace.yaml declares name: chaos-mesh" \
    "$KIND_CHAOS_NAMESPACE" \
    "name: chaos-mesh"
  assert_file_matches "namespace.yaml carries the privileged PodSecurity label" \
    "$KIND_CHAOS_NAMESPACE" \
    "pod-security.kubernetes.io/enforce: privileged"
}

# --- Test 6: kustomize build of production flux-system renders zero
#             chaos-mesh resources ---
@test "kustomize build deploy/bases/operators renders no chaos-mesh resources" {
  require_tool kustomize

  local rendered
  if ! rendered="$(kustomize build "$FLUX_SYSTEM_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $FLUX_SYSTEM_DIR failed"
  fi

  local helmrepo_count helmrelease_count namespace_count
  helmrepo_count="$(printf '%s\n' "$rendered" \
    | awk '
        /^---$/ { kind=""; name="" }
        /^kind:[[:space:]]+HelmRepository[[:space:]]*$/ { kind="HelmRepository" }
        /^[[:space:]]*name:[[:space:]]+chaos-mesh[[:space:]]*$/ {
          if (kind == "HelmRepository" && name == "") { name="chaos-mesh"; print }
        }
      ' | wc -l)"
  helmrelease_count="$(printf '%s\n' "$rendered" \
    | awk '
        /^---$/ { kind=""; name="" }
        /^kind:[[:space:]]+HelmRelease[[:space:]]*$/ { kind="HelmRelease" }
        /^[[:space:]]*name:[[:space:]]+chaos-mesh[[:space:]]*$/ {
          if (kind == "HelmRelease" && name == "") { name="chaos-mesh"; print }
        }
      ' | wc -l)"
  namespace_count="$(printf '%s\n' "$rendered" \
    | awk '
        /^---$/ { kind=""; name="" }
        /^kind:[[:space:]]+Namespace[[:space:]]*$/ { kind="Namespace" }
        /^[[:space:]]*name:[[:space:]]+chaos-mesh[[:space:]]*$/ {
          if (kind == "Namespace" && name == "") { name="chaos-mesh"; print }
        }
      ' | wc -l)"

  assert_eq "production overlay renders zero HelmRepository/chaos-mesh" "0" "${helmrepo_count// /}"
  assert_eq "production overlay renders zero HelmRelease/chaos-mesh" "0" "${helmrelease_count// /}"
  assert_eq "production overlay renders zero Namespace/chaos-mesh" "0" "${namespace_count// /}"
}

# --- Test 7: kustomize build of kind/base succeeds (no orphan patch error)
#             and renders no chaos-mesh resources ---
@test "kustomize build deploy/overlays/kind/base succeeds and renders no chaos-mesh resources" {
  require_tool kustomize

  local rendered
  if ! rendered="$(kustomize build "$KIND_BASE_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $KIND_BASE_DIR failed (likely orphan chaos-mesh patch)"
  fi

  local chaos_resource_count
  chaos_resource_count="$(printf '%s\n' "$rendered" \
    | grep -cE '^[[:space:]]*name:[[:space:]]+chaos-mesh[[:space:]]*$' || true)"

  assert_eq "kind/base build succeeds without orphan patch error" "0" "0"
  assert_eq "kind/base output contains no resource named chaos-mesh" "0" "${chaos_resource_count// /}"
}

# --- Test 8: kustomize build of the new opt-in overlay renders the full
#             Chaos Mesh bundle with kind tuning + dependsOn cert-manager
#             preserved ---
#
# The overlay is self-contained — all resource references are local to
# deploy/overlays/kind/chaos-mesh/. Kustomize's default security model
# (LoadRestrictionsRootOnly) is therefore satisfied without any extra flag,
# and the same default applies to kubectl's embedded kustomize used by
# hack/deploy-infra.sh (kubectl does not expose --load-restrictor —
# kubernetes/kubectl#948 — so the no-flag build is the production caller).
@test "kustomize build deploy/overlays/kind/chaos-mesh renders Namespace + HelmRepository + HelmRelease with kind tuning" {
  require_tool kustomize
  require_tool yq

  # Mirror the production invocation: NO --load-restrictor flag. kubectl's
  # embedded kustomize (used by hack/deploy-infra.sh) does not expose one,
  # so the unit test must pass without it or the test would approve a
  # rendering that fails for the production caller.
  local rendered
  if ! rendered="$(kustomize build "$KIND_CHAOS_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $KIND_CHAOS_DIR failed (default LoadRestrictionsRootOnly)"
  fi

  # Namespace document with the privileged PodSecurity label.
  local ns_label
  ns_label="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "Namespace" and .metadata.name == "chaos-mesh") | .metadata.labels."pod-security.kubernetes.io/enforce" // ""' \
    2>/dev/null | head -n1)"
  assert_eq "Namespace/chaos-mesh carries the privileged PodSecurity label" \
    "privileged" "$ns_label"

  # HelmRepository at the chaos-mesh chart URL.
  local repo_url
  repo_url="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "HelmRepository" and .metadata.name == "chaos-mesh") | .spec.url // ""' \
    2>/dev/null | head -n1)"
  assert_eq "HelmRepository/chaos-mesh points at https://charts.chaos-mesh.org" \
    "https://charts.chaos-mesh.org" "$repo_url"

  # HelmRelease with dependsOn cert-manager preserved verbatim.
  local depends_on_name depends_on_namespace
  depends_on_name="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "HelmRelease" and .metadata.name == "chaos-mesh") | .spec.dependsOn[0].name // ""' \
    2>/dev/null | head -n1)"
  depends_on_namespace="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "HelmRelease" and .metadata.name == "chaos-mesh") | .spec.dependsOn[0].namespace // ""' \
    2>/dev/null | head -n1)"
  assert_eq "HelmRelease.spec.dependsOn[0].name is cert-manager" "cert-manager" "$depends_on_name"
  assert_eq "HelmRelease.spec.dependsOn[0].namespace is cert-manager" "cert-manager" "$depends_on_namespace"

  # Kind-tuning patch applied: containerd runtime, dashboard disabled,
  # reduced controller-manager resource requests.
  local runtime socket_path dashboard_create cm_cpu
  runtime="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "HelmRelease" and .metadata.name == "chaos-mesh") | .spec.values.chaosDaemon.runtime // ""' \
    2>/dev/null | head -n1)"
  socket_path="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "HelmRelease" and .metadata.name == "chaos-mesh") | .spec.values.chaosDaemon.socketPath // ""' \
    2>/dev/null | head -n1)"
  dashboard_create="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "HelmRelease" and .metadata.name == "chaos-mesh") | .spec.values.dashboard.create' \
    2>/dev/null | head -n1)"
  cm_cpu="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "HelmRelease" and .metadata.name == "chaos-mesh") | .spec.values.controllerManager.resources.requests.cpu // ""' \
    2>/dev/null | head -n1)"

  assert_eq "chaosDaemon.runtime is containerd" "containerd" "$runtime"
  assert_eq "chaosDaemon.socketPath is /run/containerd/containerd.sock" \
    "/run/containerd/containerd.sock" "$socket_path"
  assert_eq "dashboard.create is false" "false" "$dashboard_create"
  assert_eq "controllerManager.resources.requests.cpu is 25m" "25m" "$cm_cpu"
}
