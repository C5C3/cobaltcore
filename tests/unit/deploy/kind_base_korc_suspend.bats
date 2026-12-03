#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the kind base overlay applies the K-ORC Flux Kustomization
# suspended, and that the flux path of hack/deploy-infra.sh still lifts that
# suspension:
#   - deploy/overlays/kind/base/kustomization.yaml carries a patch that sets
#     spec.suspend: true on Kustomization/k-orc in flux-system, the same way
#     it suspends the service-operator HelmReleases. Applied active, the
#     kustomize-controller reconciles K-ORC in the window between the base
#     overlay apply and the suspend patch in hack/deploy-infra.sh, and the
#     out-of-band hack/ci-deploy-korc.sh then conflicts with it on the
#     manager image under server-side apply.
#   - kustomize build deploy/overlays/kind/base/ renders that suspend.
#   - deploy/bases/operators/ (production overlay) is NOT affected: its
#     Kustomization/k-orc renders without spec.suspend.
#   - hack/deploy-infra.sh un-suspends kustomization/k-orc on the
#     CONTROLPLANE_OPERATORS=flux path, so the base-level suspend does not
#     strand the Flux-driven ControlPlane deploy.
#   - main() lifts it before its first HelmRelease wait on the flux path and
#     on no other path, so that the wait for it in front of the c5c3-operator
#     resume is short. Lifted at the end of the run, minutes after the
#     c5c3-operator pod started, the kubelet's back-off outlasted the 120 s
#     admission probe (#1568). Lifted on the external path, the conflict
#     above comes back.
# Usage: bin/bats tests/unit/deploy/kind_base_korc_suspend.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

# Tests 5-7 source hack/deploy-infra.sh in a subshell of the test process.
trace_test_body

KIND_BASE_DIR="$PROJECT_ROOT/deploy/overlays/kind/base"
KIND_KUSTOMIZATION="$PROJECT_ROOT/deploy/bases/devstack/base/kustomization.yaml"
FLUX_SYSTEM_DIR="$PROJECT_ROOT/deploy/bases/operators"
DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# bats sets errexit but not pipefail. Without it, a kustomize that fails in
# front of the yq of render_korc would go unnoticed.
setup() {
  set -o pipefail
}

# The rendered Kustomization/k-orc document, or empty when absent.
render_korc() {
  local dir="$1"
  kustomize build "$dir" | yq eval-all \
    'select(.kind == "Kustomization" and .apiVersion == "kustomize.toolkit.fluxcd.io/v1" and .metadata.name == "k-orc" and .metadata.namespace == "flux-system")' -
}

# --- Test 1: the kind base kustomization carries the k-orc suspend patch ---
#             (source-level, no tools required)
@test "deploy/overlays/kind/base/kustomization.yaml patches Kustomization/k-orc with spec.suspend: true" {
  if [[ ! -f "$KIND_KUSTOMIZATION" ]]; then
    fail "$KIND_KUSTOMIZATION does not exist"
  fi

  # Walk the patches list entry by entry: an entry whose target names the
  # Flux Kustomization k-orc must carry suspend: true in its inline patch.
  local matched
  matched="$(awk '
    /^  - target:/ { if (hit && suspended) found = 1; hit = 0; suspended = 0; next }
    /^      group: kustomize\.toolkit\.fluxcd\.io$/ { group = 1; next }
    /^      kind: Kustomization$/ { if (group) kind = 1; next }
    /^      name: k-orc$/ { if (kind) hit = 1; group = 0; kind = 0; next }
    /^        suspend: true$/ { if (hit) suspended = 1; next }
    END { if (hit && suspended) found = 1; print found + 0 }
  ' "$KIND_KUSTOMIZATION")"

  assert_eq "a patches entry targets kustomize.toolkit.fluxcd.io Kustomization/k-orc and sets suspend: true" \
    "1" "$matched"
}

# --- Test 2: kustomize build of deploy/overlays/kind/base/ renders the suspend ---
@test "kustomize build deploy/overlays/kind/base/ renders Kustomization/k-orc with spec.suspend true" {
  require_tool kustomize
  require_tool yq

  local korc
  if ! korc="$(render_korc "$KIND_BASE_DIR" 2>&1)"; then
    echo "$korc" | head -20
    fail "kustomize build $KIND_BASE_DIR failed"
  fi

  local count
  count="$(printf '%s\n' "$korc" | grep -c '^kind: Kustomization$' || true)"
  assert_eq "exactly one Kustomization/k-orc in flux-system" "1" "$count"

  assert_eq "kind overlay renders Kustomization/k-orc spec.suspend true" \
    "true" \
    "$(printf '%s\n' "$korc" | yq -r '.spec.suspend')"
}

# --- Test 3: the production overlay renders k-orc without a suspend ---
@test "kustomize build deploy/bases/operators/ renders Kustomization/k-orc without spec.suspend" {
  require_tool kustomize
  require_tool yq

  local korc
  if ! korc="$(render_korc "$FLUX_SYSTEM_DIR" 2>&1)"; then
    echo "$korc" | head -20
    fail "kustomize build $FLUX_SYSTEM_DIR failed"
  fi

  local count
  count="$(printf '%s\n' "$korc" | grep -c '^kind: Kustomization$' || true)"
  assert_eq "exactly one Kustomization/k-orc in flux-system" "1" "$count"

  assert_eq "production overlay renders Kustomization/k-orc with no spec.suspend" \
    "null" \
    "$(printf '%s\n' "$korc" | yq -r '.spec.suspend')"
}

# --- Test 4: the flux path of hack/deploy-infra.sh still un-suspends k-orc ---
@test "hack/deploy-infra.sh un-suspends kustomization/k-orc for CONTROLPLANE_OPERATORS=flux" {
  if [[ ! -f "$DEPLOY_INFRA_SH" ]]; then
    fail "$DEPLOY_INFRA_SH does not exist"
  fi

  # The patch spans two lines (kubectl patch ... \ / -p '{"spec":{"suspend":false}}'),
  # so join the continuation before matching.
  local matched
  matched="$(awk '
    /kubectl patch kustomization\/k-orc -n flux-system/ { pending = 1; line = $0; next }
    pending { line = line " " $0; pending = 0
      if (line ~ /"suspend":false/) found = 1 }
    END { print found + 0 }
  ' "$DEPLOY_INFRA_SH")"

  assert_eq "a kubectl patch sets kustomization/k-orc spec.suspend false" "1" "$matched"
}

# run_main_to_first_helmrelease_wait [VAR=value...]
# Runs the real main() on fakes of the cluster tools up to its first
# wait_for_helmreleases: Flux installs the operators from Step 3 on, so what
# main() has not lifted by then lands after they started. $STUB_DIR/calls.log
# gets every faked call in order, then the marker FIRST-HELMRELEASE-WAIT, and
# $BATS_TEST_TMPDIR/main.log the output of main(). Fails when main() ends
# without reaching the wait.
run_main_to_first_helmrelease_wait() {
  local tool
  for tool in kubectl kind helm flux sleep; do
    stub_on "$tool" '*'
  done
  # hack/refresh-operator-image-digests.sh resolves digests with these two.
  # Failing, it reaches no registry and main() logs a warning and goes on.
  stub_on docker '*' --rc 1
  stub_on curl '*' --rc 1

  (
    export PATH="$STUB_DIR/bin:$PATH" SKIP_KIND_CREATE=true HELMRELEASE_TIMEOUT=1
    local override
    for override in "$@"; do
      export "${override?}"
    done
    # shellcheck source=hack/deploy-infra.sh
    source "$DEPLOY_INFRA_SH"
    preflight_checks() { :; }
    cap_node_nofile() { :; }
    check_relocated_infrastructure() { :; }
    wait_for_fluxinstance() { :; }
    install_gateway_api_crds() { :; }
    install_envoy_gateway_crds() { :; }
    reconcile_helmrepository_sources() { :; }
    wait_for_helmreleases() {
      echo 'FIRST-HELMRELEASE-WAIT' >>"$STUB_DIR/calls.log"
      exit 0
    }
    main
  ) >"$BATS_TEST_TMPDIR/main.log" 2>&1 || true

  grep -qx 'FIRST-HELMRELEASE-WAIT' "$STUB_DIR/calls.log"
}

# korc_lifts_before_wait <trace>
# Counts the patches that lift the Kustomization before the wait's marker.
korc_lifts_before_wait() {
  sed '/^FIRST-HELMRELEASE-WAIT$/q' "$1" |
    grep -cE '^kubectl patch kustomization[ /]k-orc .*"suspend":false' || true
}

# --- Tests 5-7: main() lifts k-orc before the first HelmRelease wait, on the ---
#               flux path only
# test_main_lifts_korc_before_the_first_helmrelease_wait <name> <want> [VAR=value...]
# <name> is the path the registration below names in the test's description.
test_main_lifts_korc_before_the_first_helmrelease_wait() {
  local want="$2"
  shift 2

  if ! run_main_to_first_helmrelease_wait "$@"; then
    tail -5 "$BATS_TEST_TMPDIR/main.log"
    fail "main() ended before its first HelmRelease wait"
  fi

  assert_eq "kustomization/k-orc lifts before the first HelmRelease wait" \
    "$want" "$(korc_lifts_before_wait "$STUB_DIR/calls.log")"
}

bats_test_function \
  --description "main() on the flux path lifts kustomization/k-orc 1 time(s) before its first HelmRelease wait" \
  -- test_main_lifts_korc_before_the_first_helmrelease_wait flux 1 \
  WITH_CONTROLPLANE=true CONTROLPLANE_OPERATORS=flux
bats_test_function \
  --description "main() on the external path lifts kustomization/k-orc 0 time(s) before its first HelmRelease wait" \
  -- test_main_lifts_korc_before_the_first_helmrelease_wait external 0 \
  WITH_CONTROLPLANE=true CONTROLPLANE_OPERATORS=external
bats_test_function \
  --description "main() on the default path lifts kustomization/k-orc 0 time(s) before its first HelmRelease wait" \
  -- test_main_lifts_korc_before_the_first_helmrelease_wait default 0 \
  WITH_CONTROLPLANE=false
