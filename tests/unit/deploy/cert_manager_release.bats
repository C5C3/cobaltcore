#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the cert-manager HelmRelease turns Ready only once its webhook
# admits a request:
#
#   1. The production release (deploy/bases/operators/releases/cert-manager.yaml)
#      enables the chart's startupapicheck Job, and the three renders that
#      carry it (deploy/bases/operators, the kind base overlay and the metal-stack
#      lab base overlay) show the value.
#   2. No render disables install hooks, which is what runs the Job.
#   3. Neither base overlay carries a startupapicheck patch of its own: both
#      inherit the value from the production release.
#
# Every release that depends on cert-manager creates an Issuer or a
# Certificate. With the check off, the release was Ready up to 78 seconds
# before the webhook admitted on the metal-stack lab, and a dependent release
# used up its install retries and stayed Stalled (#1189, #1207).
#
# The render test skips when kustomize or yq is not on PATH; the file test
# always runs.
#
# Usage: bin/bats tests/unit/deploy/cert_manager_release.bats

load '../../lib/bats/common'
load '../../lib/bats/kustomize_render'

RENDERED=""

# --- Tests 1 and 2: the production release and the two base overlays ---
@test "the production, the kind and the lab base render enable the startup API check" {
  local dir
  for dir in deploy/bases/operators deploy/overlays/kind/base deploy/overlays/metal-stack/base; do
    render "$PROJECT_ROOT/$dir" || continue
    soft assert_eq "$dir renders HelmRelease/cert-manager with the check enabled" "true" \
      "$(val HelmRelease cert-manager '.spec.values.startupapicheck.enabled')"
    soft assert_eq "$dir does not disable the release's install hooks" "false" \
      "$(val HelmRelease cert-manager '.spec.install.disableHooks // false')"
  done
}

# --- Test 3: neither overlay patches the value ---
@test "neither base overlay carries a startupapicheck patch" {
  local file
  for file in deploy/overlays/kind/base/kustomization.yaml deploy/overlays/metal-stack/base/kustomization.yaml; do
    soft assert_file_not_matches "$file carries no startupapicheck patch" \
      "$PROJECT_ROOT/$file" "startupapicheck"
  done
}
