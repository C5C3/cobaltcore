#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that workflows use a pinned Helm CLI and avoid bare helm push.
#
# A setup-helm step without `version:` installs whatever helm release is newest
# when the job starts, so the push path above could change under a run with no
# commit to blame. Renovate moves the pin in ci.yaml's env instead. A called
# workflow does not inherit that env, so e2e-operator-upgrade.yaml repeats the
# pin, and the copy must agree with ci.yaml's.
#
# Usage: bin/bats tests/unit/ci/helm_wiring.bats

load '../../lib/bats/common'

CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

@test "no workflow or composite action runs helm push directly" {
  local bare
  bare="$(grep --exclude-dir=node_modules -rnE '^[^#]*\bhelm push\b' "$PROJECT_ROOT/.github" | sed "s|^$PROJECT_ROOT/||")"
  assert_eq "no uncommented helm push under .github/" "" "$bare"
}

# setup_helm_versions — For every azure/setup-helm step under .github/, echo
# the `version:` input it passes, or <none>.
setup_helm_versions() {
  local f
  for f in "$PROJECT_ROOT"/.github/workflows/*.yaml "$PROJECT_ROOT"/.github/actions/*/action.yaml \
    "$PROJECT_ROOT"/.github/actions/*/*/action.yaml; do
    [ -f "$f" ] || continue
    awk '
      function flush() { if (in_step) print (version == "" ? "<none>" : version); in_step = 0; version = "" }
      /^ *- / { flush() }
      /^ *(- )?uses: azure\/setup-helm@/ { in_step = 1; next }
      in_step && /^ *version: / { sub(/^ *version: */, ""); version = $0 }
      END { flush() }
    ' "$f"
  done
}

@test "every azure/setup-helm step installs HELM_VERSION" {
  local versions count
  versions="$(setup_helm_versions)"
  count="$(printf '%s\n' "$versions" | grep -c . | tr -d ' ')"
  assert_gte "the workflows have setup-helm steps" "$count" 3
  assert_eq "every setup-helm step passes version: \${{ env.HELM_VERSION }}" \
    '${{ env.HELM_VERSION }}' "$(printf '%s\n' "$versions" | sort -u)"
  local ci_helm f
  ci_helm="$(helm_version_pin "$CI_YAML")"
  assert_not_empty "ci.yaml pins HELM_VERSION" "$ci_helm"
  # Every other workflow with a setup-helm step repeats the pin in its own env.
  for f in "$PROJECT_ROOT"/.github/workflows/*.yaml; do
    [ "$f" = "$CI_YAML" ] && continue
    grep -q 'uses: azure/setup-helm@' "$f" || continue
    soft assert_eq "$(basename "$f") pins the HELM_VERSION of ci.yaml" "$ci_helm" "$(helm_version_pin "$f")"
  done
}

# helm_version_pin <workflow> — the workflow-level HELM_VERSION literal.
helm_version_pin() {
  sed -n 's/^  HELM_VERSION: \(v[0-9][0-9.]*\)$/\1/p' "$1" | head -1
}
