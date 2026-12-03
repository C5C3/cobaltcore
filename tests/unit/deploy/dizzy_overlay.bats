#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the opt-in dizzy observability overlay (deploy/overlays/kind/dizzy):
#   - all 7 tracked overlay files carry the repo SPDX header.
#   - with the three dashboard JSONs staged into the git-ignored
#     deploy/bases/dizzy/dashboards/ dir, `kustomize build deploy/overlays/kind/dizzy`
#     renders exactly the expected resource set under the default
#     LoadRestrictionsRootOnly security check (no --load-restrictor flag):
#     one Namespace (dizzy), two HelmRepositories (victoria-metrics + grafana in
#     flux-system), two HelmReleases (dizzy-victoria-metrics + dizzy-grafana in
#     dizzy), one HTTPRoute (dizzy-grafana), and one ConfigMap
#     (grafana-dashboards) wrapping the three dashboard files.
#   - with dashboards/ absent, `kustomize build` FAILS — the documented staging
#     contract (hack/dizzy.sh stage-dashboards must run first).
#   - the victoria-metrics-single chart version pins to a single 0.x minor
#     window (>=0.N.x <0.(N+1).0), never a range spanning the whole 0.x line,
#     since a 0.x chart may break on any minor bump.
#
# STAGED-ASSET SAFETY a developer may have REAL dashboards staged at
# deploy/bases/dizzy/dashboards/ (hack/dizzy.sh stage-dashboards writes them
# there). Each test renders from a copy of deploy/bases/dizzy and
# deploy/overlays/kind/dizzy under $BATS_TEST_TMPDIR without that dir, so it
# never reads or changes staged assets and never fails spuriously; the
# placeholder JSONs it stages for the render assertions are `{}` and go with
# the copy.
#
# Usage: bin/bats tests/unit/deploy/dizzy_overlay.bats

load '../../lib/bats/common'

DASHBOARD_FILES=(overview.json api-operations.json time-to-ready.json)

# Copies the two directories the overlay reads without the git-ignored
# dashboards/ dir, and points DASHBOARDS_DIR and DIZZY_DIR at the copy.
setup() {
  local root="$BATS_TEST_TMPDIR/root" dir
  for dir in bases/dizzy overlays/kind/dizzy; do
    mkdir -p "$root/deploy/${dir%/*}"
    cp -R "$PROJECT_ROOT/deploy/$dir" "$root/deploy/$dir"
  done
  rm -rf "$root/deploy/bases/dizzy/dashboards"
  DASHBOARDS_DIR="$root/deploy/bases/dizzy/dashboards"
  DIZZY_DIR="$root/deploy/overlays/kind/dizzy"
}

# Stage the three placeholder dashboard JSONs so the configMapGenerator's
# `files:` resolve. Content is `{}` — the render assertions only care that the
# files exist and become ConfigMap data keys.
stage_placeholder_dashboards() {
  mkdir -p "$DASHBOARDS_DIR"
  local f
  for f in "${DASHBOARD_FILES[@]}"; do
    printf '{}' > "$DASHBOARDS_DIR/$f"
  done
}

# Count documents of a given kind in a rendered manifest stream read on stdin.
count_kind() {
  local kind="$1"
  grep -cE "^kind: ${kind}\$" 2>/dev/null || true
}

# --- Test 1: all 7 tracked overlay files carry the SPDX header ---
@test "every tracked deploy/overlays/kind/dizzy file carries the SPDX header" {
  local tracked
  tracked="$(git -C "$PROJECT_ROOT" ls-files 'deploy/bases/dizzy')"

  local count
  count="$(printf '%s\n' "$tracked" | grep -c . || true)"
  assert_eq "deploy/bases/dizzy has exactly 7 tracked files" "7" "$count"

  local f
  while IFS= read -r f; do
    [[ -z "$f" ]] && continue
    soft assert_file_matches "$(basename "$f") has SPDX FileCopyrightText header" \
      "$PROJECT_ROOT/$f" "SPDX-FileCopyrightText: Copyright 2026 SAP SE"
    soft assert_file_matches "$(basename "$f") has SPDX-License-Identifier: Apache-2.0" \
      "$PROJECT_ROOT/$f" "SPDX-License-Identifier: Apache-2.0"
  done <<< "$tracked"
}

# --- Test 2: kustomize build FAILS when dashboards/ is unstaged ---
@test "kustomize build deploy/overlays/kind/dizzy FAILS when dashboards/ is absent" {
  require_tool kustomize

  run kustomize build "$DIZZY_DIR"
  assert_nonzero_exit "kustomize build fails without the staged dashboards/ dir" "$status"
}

# --- Test 3: kustomize build renders the expected set with dashboards staged ---
@test "kustomize build deploy/overlays/kind/dizzy renders the expected resource set" {
  require_tool kustomize
  require_tool yq

  stage_placeholder_dashboards

  # Mirror the production invocation: NO --load-restrictor flag. kubectl's
  # embedded kustomize (used by hack/deploy-infra.sh) does not expose one.
  local rendered
  if ! rendered="$(kustomize build "$DIZZY_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $DIZZY_DIR failed (default LoadRestrictionsRootOnly)"
  fi

  # Namespace: exactly one, named dizzy.
  assert_eq "renders exactly one Namespace" \
    "1" "$(printf '%s\n' "$rendered" | count_kind Namespace)"
  assert_eq "the Namespace is named dizzy" \
    "dizzy" "$(printf '%s\n' "$rendered" | yq -r 'select(.kind == "Namespace") | .metadata.name' | head -n1)"

  # HelmRepositories: exactly two, both in flux-system.
  assert_eq "renders exactly two HelmRepositories" \
    "2" "$(printf '%s\n' "$rendered" | count_kind HelmRepository)"
  assert_eq "HelmRepository/victoria-metrics lives in flux-system" \
    "flux-system" "$(printf '%s\n' "$rendered" | yq -r 'select(.kind == "HelmRepository" and .metadata.name == "victoria-metrics") | .metadata.namespace' | head -n1)"
  assert_eq "HelmRepository/grafana lives in flux-system" \
    "flux-system" "$(printf '%s\n' "$rendered" | yq -r 'select(.kind == "HelmRepository" and .metadata.name == "grafana") | .metadata.namespace' | head -n1)"

  # HelmReleases: exactly two, both in dizzy.
  assert_eq "renders exactly two HelmReleases" \
    "2" "$(printf '%s\n' "$rendered" | count_kind HelmRelease)"
  assert_eq "HelmRelease/dizzy-victoria-metrics lives in dizzy" \
    "dizzy" "$(printf '%s\n' "$rendered" | yq -r 'select(.kind == "HelmRelease" and .metadata.name == "dizzy-victoria-metrics") | .metadata.namespace' | head -n1)"
  assert_eq "HelmRelease/dizzy-grafana lives in dizzy" \
    "dizzy" "$(printf '%s\n' "$rendered" | yq -r 'select(.kind == "HelmRelease" and .metadata.name == "dizzy-grafana") | .metadata.namespace' | head -n1)"

  # HTTPRoute: exactly one, named dizzy-grafana in dizzy.
  assert_eq "renders exactly one HTTPRoute" \
    "1" "$(printf '%s\n' "$rendered" | count_kind HTTPRoute)"
  assert_eq "HTTPRoute/dizzy-grafana lives in dizzy" \
    "dizzy" "$(printf '%s\n' "$rendered" | yq -r 'select(.kind == "HTTPRoute" and .metadata.name == "dizzy-grafana") | .metadata.namespace' | head -n1)"

  # ConfigMap: exactly one, named grafana-dashboards, with the three data keys.
  assert_eq "renders exactly one ConfigMap" \
    "1" "$(printf '%s\n' "$rendered" | count_kind ConfigMap)"
  assert_eq "the ConfigMap is named grafana-dashboards in dizzy" \
    "dizzy" "$(printf '%s\n' "$rendered" | yq -r 'select(.kind == "ConfigMap" and .metadata.name == "grafana-dashboards") | .metadata.namespace' | head -n1)"

  local keys
  keys="$(printf '%s\n' "$rendered" | yq -r 'select(.kind == "ConfigMap" and .metadata.name == "grafana-dashboards") | .data | keys | .[]' | sort | tr '\n' ' ' | sed 's/ $//')"
  assert_eq "the ConfigMap wraps the three dashboard JSONs" \
    "api-operations.json overview.json time-to-ready.json" "$keys"
}

# --- Test 4: the victoria-metrics chart pins to a single 0.x minor ---
@test "the dizzy-victoria-metrics chart version pins to a single 0.x minor" {
  require_tool yq

  local version
  version="$(yq -r '.spec.chart.spec.version' "$PROJECT_ROOT/deploy/bases/dizzy/release-victoria-metrics.yaml")"

  # victoria-metrics-single is a 0.x chart, so SemVer permits breaking changes
  # on every minor bump and the constraint MUST bound a single minor
  # (>=0.N.x <0.(N+1).0). A range spanning the whole 0.x line (>=0.40.0 <1.0.0)
  # lets Flux auto-pull a breaking minor that can rename the server Service the
  # hard-coded Grafana datasource URL depends on — silent "no data" dashboards.
  if [[ "$version" =~ ^\>=0\.([0-9]+)\.[0-9]+\ \<0\.([0-9]+)\.0$ ]]; then
    local lower_minor="${BASH_REMATCH[1]}" upper_minor="${BASH_REMATCH[2]}"
    assert_eq "the version window spans exactly one 0.x minor ($version)" \
      "$((lower_minor + 1))" "$upper_minor"
  else
    fail "version '$version' is not a single 0.x minor window (>=0.N.x <0.(N+1).0)"
  fi
}
