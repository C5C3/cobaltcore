#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the fake-compute opt-in overlay the ControlPlane quick start applies:
#   1. deploy/overlays/kind/fake-compute/{kustomization,fake-compute}.yaml exist with
#      SPDX headers.
#   2. The kustomization's resources list names fake-compute.yaml and nothing
#      else, and the file names no parent-directory path (kubectl's embedded
#      kustomize cannot lift the load restrictor, kubernetes/kubectl#948).
#   3. The e2e fixture the overlay mirrors exists. The overlay is that fixture
#      renamed for the quick start's ControlPlane, so a fixture that moved
#      leaves the overlay pinned to nothing.
#   4. The fixture with controlplane-keystone replaced by controlplane equals
#      the overlay, document by document, once both are parsed (yq). The
#      tutorial and the full-ControlPlane suite therefore run one Deployment.
#   5. Every secretKeyRef and the compute-config volume name the quick start's
#      contract Secret, controlplane-nova-compute-config (yq).
#   6. kustomize build of the overlay renders the ConfigMap and the Deployment
#      in openstack and nothing else (kustomize, yq).
#   7. Nothing applies the overlay by default: no non-comment line of
#      hack/deploy-infra.sh names fake-compute, and kustomize build of
#      deploy/bases/operators and deploy/overlays/kind/base render no
#      controlplane-fake-compute object (kustomize).
#
# Checks 4-6 and the kustomize half of check 7 skip when yq or kustomize is
# not on PATH.
#
# Usage: bin/bats tests/unit/deploy/fake_compute_overlay.bats
#   FAKE_COMPUTE_FIXTURE=<path> overrides the e2e fixture under comparison.

load '../../lib/bats/common'

DEPLOY_INFRA_SCRIPT="$PROJECT_ROOT/hack/deploy-infra.sh"
FLUX_SYSTEM_DIR="$PROJECT_ROOT/deploy/bases/operators"
KIND_BASE_DIR="$PROJECT_ROOT/deploy/overlays/kind/base"
OVERLAY_DIR="$PROJECT_ROOT/deploy/overlays/kind/fake-compute"
OVERLAY_KUSTOMIZATION="$OVERLAY_DIR/kustomization.yaml"
OVERLAY_MANIFEST="$OVERLAY_DIR/fake-compute.yaml"
FAKE_COMPUTE_FIXTURE="${FAKE_COMPUTE_FIXTURE:-$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone/06-fake-compute.yaml}"

CONTRACT_SECRET="controlplane-nova-compute-config"
# transport_url plus the keystone_authtoken, service_user, placement, neutron
# and cinder passwords. The floor keeps check 5 from passing on a manifest that
# references no Secret at all.
MIN_CONTRACT_SECRET_REFS=6

# Parse a YAML stream into one compact JSON line per non-empty document. The
# comment-only header in front of the first "---" parses as a null document,
# which the select drops.
json_documents() {
  yq -o=json -I=0 'select(. != null)' "$@"
}

# Count objects named controlplane-fake-compute* in a rendered stream on stdin.
count_fake_compute_objects() {
  { grep -E '^[[:space:]]*name:[[:space:]]+controlplane-fake-compute' || true; } | wc -l
}

# --- Test 1: overlay files exist with SPDX headers ---
@test "deploy/overlays/kind/fake-compute/{kustomization,fake-compute}.yaml exist with SPDX headers" {
  local f
  for f in "$OVERLAY_KUSTOMIZATION" "$OVERLAY_MANIFEST"; do
    if [[ ! -f "$f" ]]; then
      soft fail "$f does not exist"
      continue
    fi
    soft assert_file_matches "$(basename "$f") has SPDX FileCopyrightText header" \
      "$f" "SPDX-FileCopyrightText: Copyright 2026 SAP SE"
    soft assert_file_matches "$(basename "$f") has SPDX-License-Identifier: Apache-2.0" \
      "$f" "SPDX-License-Identifier: Apache-2.0"
  done
}

# --- Test 2: the kustomization lists fake-compute.yaml alone, no parent dirs ---
@test "kustomization lists fake-compute.yaml alone and names no parent directory" {
  if [[ ! -f "$OVERLAY_KUSTOMIZATION" ]]; then
    fail "$OVERLAY_KUSTOMIZATION does not exist"
  fi

  # The items of the top-level resources key only: the range ends at the next
  # top-level key, so the list of an images: or patches: block is not read as a
  # resource.
  local entries
  entries="$(awk '
    /^resources:/ { in_list = 1; next }
    in_list && /^[^[:space:]#-]/ { in_list = 0 }
    in_list && /^[[:space:]]*-[[:space:]]+/ {
      sub(/^[[:space:]]*-[[:space:]]+/, ""); sub(/[[:space:]]+$/, ""); print
    }
  ' "$OVERLAY_KUSTOMIZATION")"
  assert_eq "kustomization.yaml's resources list names exactly fake-compute.yaml" \
    "fake-compute.yaml" "$entries"

  # Comments may explain the rule; only a non-comment line can break it.
  local parent_refs
  parent_refs="$( { grep -vE '^[[:space:]]*#' "$OVERLAY_KUSTOMIZATION" | grep -F '../' || true; } | wc -l)"
  assert_eq "kustomization.yaml names no '../' path" "0" "${parent_refs// /}"
}

# --- Test 3: the e2e fixture the overlay mirrors exists ---
@test "the e2e fixture the overlay mirrors exists" {
  if [[ -f "$FAKE_COMPUTE_FIXTURE" ]]; then
    check_passed "$FAKE_COMPUTE_FIXTURE exists"
  else
    fail "$FAKE_COMPUTE_FIXTURE does not exist; the overlay mirrors it"
  fi
}

# --- Test 4: the renamed fixture equals the overlay document by document ---
@test "the fixture renamed to controlplane equals the overlay, document by document" {
  require_tool yq
  if [[ ! -f "$FAKE_COMPUTE_FIXTURE" || ! -f "$OVERLAY_MANIFEST" ]]; then
    skip "fixture or overlay missing, reported above"
  fi

  local want got
  if ! want="$(sed 's/controlplane-keystone/controlplane/g' "$FAKE_COMPUTE_FIXTURE" | json_documents - 2>&1)"; then
    fail "yq could not parse the renamed fixture: $want"
  fi
  if ! got="$(json_documents "$OVERLAY_MANIFEST" 2>&1)"; then
    fail "yq could not parse $OVERLAY_MANIFEST: $got"
  fi

  local want_count got_count
  want_count="$(printf '%s\n' "$want" | grep -c . || true)"
  got_count="$(printf '%s\n' "$got" | grep -c . || true)"
  assert_eq "the overlay carries as many documents as the fixture" "$want_count" "$got_count"

  local i want_doc got_doc differing=""
  for ((i = 1; i <= want_count; i++)); do
    want_doc="$(printf '%s\n' "$want" | sed -n "${i}p")"
    got_doc="$(printf '%s\n' "$got" | sed -n "${i}p")"
    if [[ "$want_doc" != "$got_doc" ]]; then
      differing="${differing} ${i}"
    fi
  done
  if [[ -z "$differing" ]]; then
    check_passed "every overlay document equals its renamed fixture document"
  else
    fail "overlay documents differ from the renamed fixture at position(s):${differing}"
  fi
}

# --- Test 5: every Secret reference names the quick start's contract ---
@test "every Secret reference names controlplane-nova-compute-config" {
  require_tool yq
  if [[ ! -f "$OVERLAY_MANIFEST" ]]; then
    skip "overlay missing, reported above"
  fi

  local names total foreign
  names="$(yq -N -r '.. | select(tag == "!!map" and has("secretKeyRef")) | .secretKeyRef.name' "$OVERLAY_MANIFEST")"
  total="$(printf '%s\n' "$names" | grep -c . || true)"
  foreign="$(printf '%s\n' "$names" | grep -v -x -F -- "$CONTRACT_SECRET" | grep -c . || true)"
  if [[ "$total" -ge "$MIN_CONTRACT_SECRET_REFS" && "$foreign" -eq 0 ]]; then
    check_passed "all $total secretKeyRef names are $CONTRACT_SECRET"
  else
    printf '%s\n' "$names" | sed 's/^/    /'
    fail "want at least $MIN_CONTRACT_SECRET_REFS secretKeyRef names, all $CONTRACT_SECRET; got $total, $foreign foreign"
  fi

  local volume_secret
  volume_secret="$(yq -N -r 'select(.kind == "Deployment") | .spec.template.spec.volumes[] | select(.name == "compute-config") | .secret.secretName' "$OVERLAY_MANIFEST")"
  assert_eq "the compute-config volume mounts $CONTRACT_SECRET" "$CONTRACT_SECRET" "$volume_secret"
}

# --- Test 6: kustomize build renders the two objects in openstack ---
@test "kustomize build deploy/overlays/kind/fake-compute renders the ConfigMap and the Deployment in openstack" {
  require_tool kustomize
  require_tool yq

  # No --load-restrictor: kubectl apply -k cannot pass one either.
  local rendered
  if ! rendered="$(kustomize build "$OVERLAY_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $OVERLAY_DIR failed (default LoadRestrictionsRootOnly)"
  fi

  local objects
  objects="$(printf '%s\n' "$rendered" \
    | yq -N -r 'select(. != null) | .kind + "/" + .metadata.name + "/" + .metadata.namespace' - \
    | sort)"
  assert_eq "the overlay renders exactly the ConfigMap and the Deployment in openstack" \
    "$(printf '%s\n%s' 'ConfigMap/controlplane-fake-compute-conf/openstack' 'Deployment/controlplane-fake-compute/openstack')" \
    "$objects"
}

# --- Test 7: the default overlays render no fake compute ---
@test "hack/deploy-infra.sh, deploy/bases/operators and deploy/overlays/kind/base apply no fake compute" {
  # deploy-infra.sh applies its kind overlays with kubectl apply -k directly,
  # not through the two kustomizations below. Comments may name the overlay;
  # only a non-comment line can apply it.
  if [[ ! -f "$DEPLOY_INFRA_SCRIPT" ]]; then
    fail "$DEPLOY_INFRA_SCRIPT does not exist"
  else
    local script_refs
    script_refs="$( { grep -vE '^[[:space:]]*#' "$DEPLOY_INFRA_SCRIPT" | grep -F 'fake-compute' || true; } | wc -l)"
    assert_eq "hack/deploy-infra.sh never names fake-compute outside a comment" "0" "${script_refs// /}"
  fi

  require_tool kustomize

  local dir rendered count
  for dir in "$FLUX_SYSTEM_DIR" "$KIND_BASE_DIR"; do
    if ! rendered="$(kustomize build "$dir" 2>&1)"; then
      echo "$rendered" | head -20
      soft fail "kustomize build $dir failed"
      continue
    fi
    count="$(printf '%s\n' "$rendered" | count_fake_compute_objects)"
    soft assert_eq "${dir#"$PROJECT_ROOT"/} renders zero controlplane-fake-compute objects" \
      "0" "${count// /}"
  done
}
