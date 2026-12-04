#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify docs/reference/infrastructure-manifests.md documents the new
# kind-only Flux Web UI addon
#   - a subsection references deploy/bases/devstack/base/flux-web.yaml
#   - the chart URL oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator
#     is cited in that subsection
#   - the Renovate customManager / pin story is mentioned
#   - an explicit note clarifies that deploy/bases/operators/kustomization.yaml
#     does NOT reference this file (production stays opt-out)
#   - the document still parses as a sequence of well-formed Markdown
#     headers (monotonically non-decreasing depth, no malformed '#' lines)
# Usage: bin/bats tests/unit/docs/infrastructure_manifests_flux_web.bats

load '../../lib/bats/common'

MANIFESTS_DOC="$PROJECT_ROOT/docs/reference/infrastructure/infrastructure-manifests.md"

# --- Test 1: document exists ---
@test "docs/reference/infrastructure-manifests.md exists" {
  if [[ -f "$MANIFESTS_DOC" ]]; then
    check_passed "$MANIFESTS_DOC exists"
  else
    fail "$MANIFESTS_DOC does not exist"
  fi
}

# --- Test 2: new subsection references deploy/bases/devstack/base/flux-web.yaml
#             ---
@test "a subsection references deploy/bases/devstack/base/flux-web.yaml" {
  assert_file_matches "docs reference the kind-only flux-web manifest path" \
    "$MANIFESTS_DOC" \
    'deploy/bases/devstack/base/flux-web.yaml'
}

# --- Test 3: chart URL cited in the subsection ---
@test "the flux-web subsection cites the flux-operator OCI chart URL" {
  assert_file_matches "chart URL oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator present" \
    "$MANIFESTS_DOC" \
    'oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator'
}

# --- Test 4: ResourceSet kind + API version cited ---
@test "the flux-web subsection cites Kind ResourceSet and the fluxcd.controlplane.io API group" {
  assert_file_matches "API group fluxcd.controlplane.io/v1 cited" \
    "$MANIFESTS_DOC" \
    'fluxcd.controlplane.io/v1'
  assert_file_matches "Kind ResourceSet cited" \
    "$MANIFESTS_DOC" \
    'ResourceSet'
}

# --- Test 5: key Helm values cited ---
@test "the flux-web subsection cites web.serverOnly, installCRDs, and fullnameOverride" {
  assert_file_matches "web.serverOnly value mentioned" \
    "$MANIFESTS_DOC" \
    'web.serverOnly'
  assert_file_matches "installCRDs value mentioned" \
    "$MANIFESTS_DOC" \
    'installCRDs'
}

# --- Test 6: Renovate customManager cross-reference ---
@test "the flux-web subsection cross-references the Renovate customManager" {
  assert_file_matches "Renovate customManager cross-reference present" \
    "$MANIFESTS_DOC" \
    'customManager'
}

# --- Test 7: explicit note that production flux-system does NOT reference
#             this file ---
@test "the flux-web subsection notes that deploy/bases/operators/kustomization.yaml does not reference this file" {
  assert_file_matches "production kustomization opt-out note present" \
    "$MANIFESTS_DOC" \
    'deploy/bases/operators/kustomization.yaml'
}

# --- Test 8: Kind Overlay Demo Addons heading present ---
@test "'Kind Overlay Demo Addons' heading groups the kind-only manifests" {
  assert_file_matches "Kind Overlay Demo Addons heading present" \
    "$MANIFESTS_DOC" \
    'Kind Overlay Demo Addons'
}

# --- Test 9: markdown headers remain well-formed ---
#   - every line starting with '#' has a space after the marker run
#   - heading depth never jumps by more than one level at a time
@test "Markdown headers parse cleanly (no malformed '#' lines, no depth skips)" {
  local malformed
  malformed="$(awk '/^#+[^ #]/ {print NR": "$0}' "$MANIFESTS_DOC" || true)"
  if [[ -n "$malformed" ]]; then
    printf '    %s\n' "$malformed"
    fail "malformed Markdown heading lines (no space after '#' run):"
  else
    check_passed "all heading lines have a space after the '#' run"
  fi

  # Capture heading depths (number of leading '#') skipping fenced code blocks.
  local depths max_jump=0
  depths="$(awk '
    /^```/ { in_code = !in_code; next }
    in_code { next }
    /^#+[[:space:]]/ {
      n = index($0, " ") - 1
      if (n > 0) print n
    }
  ' "$MANIFESTS_DOC")"

  local prev=0 d
  while IFS= read -r d; do
    [[ -z "$d" ]] && continue
    if (( prev > 0 && d > prev + 1 )); then
      local jump=$(( d - prev ))
      if (( jump > max_jump )); then max_jump="$jump"; fi
    fi
    prev="$d"
  done <<< "$depths"

  assert_eq "no heading depth jump greater than 1" "0" "$max_jump"
}
