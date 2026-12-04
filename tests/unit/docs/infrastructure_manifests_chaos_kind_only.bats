#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify docs/reference/infrastructure-manifests.md contracts:
#   - The Namespaces table no longer lists chaos-mesh as an always-on
#     production namespace.
#   - The HelmRelease–HelmRepository cross-reference table no longer lists
#     chaos-mesh as an always-on entry.
#   - A `### Chaos Mesh (development opt-in)` subsection exists under the
#     `## Kind Overlay Demo Addons` section and points at
#     `deploy/overlays/kind/chaos-mesh/kustomization.yaml`.
#   - The kind-only subsection documents the WITH_CHAOS_MESH opt-in flag.
#
#
#
# Usage: bin/bats tests/unit/docs/infrastructure_manifests_chaos_kind_only.bats

load '../../lib/bats/common'

DOC="$PROJECT_ROOT/docs/reference/infrastructure/infrastructure-manifests.md"

setup_file() {
  [[ -f "$DOC" ]] || fail "$DOC does not exist"
}

# Extract the section between `## Namespaces` and the next `## ` heading.
extract_namespaces_section() {
  awk '
    /^## Namespaces[[:space:]]*$/ { in_block = 1; print; next }
    in_block && /^## / { exit }
    in_block { print }
  ' "$DOC"
}

# Extract the section between `## HelmRelease–HelmRepository Cross-Reference`
# and the next `## ` heading. The dash is a Unicode en-dash (U+2013) which
# encodes as three bytes in UTF-8 — POSIX awk's `.` matches a single byte,
# so use `.+` to span the multi-byte separator portably across awk impls.
extract_cross_reference_section() {
  awk '
    /^## HelmRelease.+HelmRepository Cross-Reference/ { in_block = 1; print; next }
    in_block && /^## / { exit }
    in_block { print }
  ' "$DOC"
}

# Extract the section between `## Kind Overlay Demo Addons` and EOF (or
# the next `## ` heading if one is added later).
extract_kind_overlay_section() {
  awk '
    /^## Kind Overlay Demo Addons[[:space:]]*$/ { in_block = 1; print; next }
    in_block && /^## / { exit }
    in_block { print }
  ' "$DOC"
}

# --- Test 1: Namespaces table has no chaos-mesh row ---
@test "Namespaces table no longer lists chaos-mesh as an always-on namespace" {
  local namespaces_section
  namespaces_section="$(extract_namespaces_section)"

  if [[ -z "$namespaces_section" ]]; then
    fail "'## Namespaces' section not found"
  fi

  # A namespace row uses the form `| `chaos-mesh` | <description> |`. We
  # anchor on the leading backticked name in the first column so prose
  # mentions of chaos-mesh in the surrounding paragraphs do not match.
  if grep -qE '^\|[[:space:]]*`chaos-mesh`' <<<"$namespaces_section"; then
    fail "Namespaces table still has a chaos-mesh row"
  else
    check_passed "Namespaces table has no chaos-mesh row"
  fi
}

# --- Test 2: Cross-reference table has no chaos-mesh row ---
@test "HelmRelease–HelmRepository cross-reference table has no chaos-mesh row" {
  local xref_section
  xref_section="$(extract_cross_reference_section)"

  if [[ -z "$xref_section" ]]; then
    fail "'HelmRelease–HelmRepository Cross-Reference' section not found"
  fi

  # First column is the HelmRelease name in backticks. Prose mentions of
  # chaos-mesh outside table rows do not satisfy this regex.
  if grep -qE '^\|[[:space:]]*`chaos-mesh`' <<<"$xref_section"; then
    fail "Cross-reference table still has a chaos-mesh row"
  else
    check_passed "Cross-reference table has no chaos-mesh row"
  fi
}

# --- Test 3: Kind-only opt-in subsection exists ---
@test "'### Chaos Mesh (development opt-in)' subsection exists in 'Kind Overlay Demo Addons'" {
  local kind_section
  kind_section="$(extract_kind_overlay_section)"

  if [[ -z "$kind_section" ]]; then
    fail "'## Kind Overlay Demo Addons' section not found"
  fi

  if grep -qE '^### Chaos Mesh \(development opt-in\)' <<<"$kind_section"; then
    check_passed "'### Chaos Mesh (development opt-in)' subsection found"
  else
    fail "'### Chaos Mesh (development opt-in)' subsection missing"
  fi
}

# --- Test 4: Subsection points at deploy/overlays/kind/chaos-mesh/kustomization.yaml ---
@test "Kind-only subsection 'File:' line points at deploy/overlays/kind/chaos-mesh/kustomization.yaml" {
  local subsection
  subsection="$(awk '
    /^### Chaos Mesh \(development opt-in\)/ { in_block = 1 }
    in_block && /^### / && !/Chaos Mesh \(development opt-in\)/ { exit }
    in_block && /^## / && !/Kind Overlay Demo Addons/ { exit }
    in_block { print }
  ' "$DOC")"

  if [[ -z "$subsection" ]]; then
    fail "Kind-only Chaos Mesh subsection not found — cannot check file pointer"
  fi

  assert_contains \
    "Kind-only subsection points at deploy/overlays/kind/chaos-mesh/kustomization.yaml" \
    "$subsection" \
    "deploy/overlays/kind/chaos-mesh/kustomization.yaml"

  # Also check that the obsolete deploy/bases/operators/releases/chaos-mesh.yaml
  # path (used pre-) is NOT cited as the primary file in the
  # subsection's "File:" line. The on-disk file is reused from the kind
  # overlay, which the subsection prose can mention, but the **File:**
  # marker should point at the new overlay-root kustomization.
  if grep -qE '^\*\*File:\*\*[[:space:]]+`deploy/bases/operators/releases/chaos-mesh\.yaml`' <<<"$subsection"; then
    fail "subsection 'File:' marker still points at the legacy production-base release path"
  else
    check_passed "subsection 'File:' marker no longer pins to the legacy production-base release path"
  fi
}

# --- Test 5: Subsection documents WITH_CHAOS_MESH opt-in flag ---
@test "Kind-only subsection documents 'WITH_CHAOS_MESH=true make deploy-infra'" {
  assert_file_matches \
    "infrastructure-manifests.md cites WITH_CHAOS_MESH=true make deploy-infra" \
    "$DOC" \
    'WITH_CHAOS_MESH=true make deploy-infra'
}
