#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh `check_relocated_infrastructure` refuses to run
# against a cluster that still holds infrastructure from before the
# shared-services relocation.
#
# The relocation moves namespace-scoped StatefulSet storage, so the data does
# NOT come along and nothing prunes what stays behind — `kubectl apply -k` does
# not prune and the FluxInstance declares no spec.sync. Continuing would leave a
# second, unsealed OpenBao serving every historical secret (root token and unseal
# keys in plaintext) that nobody watches any more, and a Garage cluster still
# holding the objects Glance's database points at. The guard converts that silent
# split-brain into a hard stop with the deletion commands.
#
# Usage: bin/bats tests/unit/hack/deploy_infra_relocation_guard.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_kubectl_stub <present>...
# Installs a kubectl stub that succeeds only for the `get` lookups
# whose joined arguments appear in <present>. Every other lookup reproduces how
# the real kubectl reports a definite miss — a NotFound error on stderr — which
# is what the guard distinguishes from "I could not ask".
make_kubectl_stub() {
  # shellcheck disable=SC2016
  stub_on kubectl '*' --exec '
# The guard only ever runs read-only `kubectl get` lookups.
args="$*"
while IFS= read -r want; do
  [ -n "$want" ] || continue
  [ "$args" = "$want" ] && exit 0
done <"$STUB_DIR/state/present.txt"
echo "Error from server (NotFound): ${args} not found" >&2
exit 1
'
  printf '%s\n' "$@" >"$STUB_DIR/state/present.txt"
}

# make_unreachable_kubectl_stub
# Installs a kubectl stub that fails the way an API server which is not
# answering does — the state deploy-infra is in whenever cap_node_nofile has
# just restarted containerd (and with it the static kube-apiserver pod) and the
# best-effort wait_for_node_ready gave up. This is NOT evidence of absence.
make_unreachable_kubectl_stub() {
  stub_on kubectl '*' --rc 1 \
    --err "The connection to the server 127.0.0.1:6443 was refused - did you specify the right host or port?"
}

# run_guard [allow_pre_relocation]
# Sources deploy-infra.sh in a subshell with the kubectl stub prepended to PATH
# and invokes check_relocated_infrastructure. Echoes combined stdout/stderr;
# returns the exit status of the guard.
run_guard() {
  local allow="${1:-false}"
  (
    PATH="$STUB_DIR/bin:$PATH"
    ALLOW_PRE_RELOCATION="$allow"
    export PATH ALLOW_PRE_RELOCATION
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    check_relocated_infrastructure
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: a retired openbao-system namespace aborts the run
# ---------------------------------------------------------------------------
@test "check_relocated_infrastructure aborts when openbao-system still exists" {
  make_kubectl_stub "get namespace openbao-system"

  run run_guard

  assert_nonzero_exit "the guard exits non-zero on a pre-relocation cluster" "$status"
  assert_contains "the error names the retired namespace" \
    "$output" "namespace 'openbao-system' still exists"
  assert_contains "the error explains that the raft store does not move" \
    "$output" "raft store does NOT move with it"
  assert_contains "the error hands over the deletion command" \
    "$output" "kubectl delete namespace openbao-system"
  # That deletion destroys the sole copy of the root token and the unseal-key
  # shares, so the abort must also name the way to keep both stacks running.
  assert_contains "the abort names the ALLOW_PRE_RELOCATION escape hatch" \
    "$output" "ALLOW_PRE_RELOCATION=true"
}

# ---------------------------------------------------------------------------
# Test 2: a retired GarageCluster in openstack aborts the run
# ---------------------------------------------------------------------------
@test "check_relocated_infrastructure aborts when the openstack GarageCluster still exists" {
  make_kubectl_stub "get garagecluster garage -n openstack"

  run run_guard

  assert_nonzero_exit "the guard exits non-zero on a pre-relocation Garage cluster" "$status"
  assert_contains "the error names the retired GarageCluster" \
    "$output" "GarageCluster 'garage' still exists in 'openstack'"
  assert_contains "the error hands over the deletion command" \
    "$output" "kubectl delete garagecluster garage -n openstack"
  # An unfiltered `kubectl get pvc -n openstack` lists the MariaDB volume holding
  # the Keystone database next to the Garage ones, under an instruction to delete
  # from the list.
  assert_contains "the PVC listing is scoped to the Garage volumes" \
    "$output" "kubectl get pvc -n openstack | grep garage"
  # The OpenBao half must not fire on its own evidence: this cluster has already
  # taken the OpenBao move, only the Garage one is outstanding.
  assert_not_contains "the guard reports only what it actually found" \
    "$output" "namespace 'openbao-system' still exists"
}

# ---------------------------------------------------------------------------
# Test 3: a clean cluster passes
# ---------------------------------------------------------------------------
@test "check_relocated_infrastructure is a no-op on a clean cluster" {
  # Nothing is present: every lookup fails, exactly as on a fresh kind cluster
  # (and on any cluster already deployed from this branch).
  make_kubectl_stub

  run run_guard

  assert_eq "the guard exits 0 on a clean cluster" "0" "$status"
  assert_not_contains "the guard stays silent on a clean cluster" "$output" "ERROR:"
}

# ---------------------------------------------------------------------------
# Test 4: an unregistered garagecluster Kind is still a clean cluster
# ---------------------------------------------------------------------------
@test "check_relocated_infrastructure treats an unregistered GarageCluster Kind as absent" {
  # The guard runs before Step 5 installs any CRD, so on a fresh cluster the
  # GarageCluster lookup misses with a discovery error rather than a NotFound.
  # shellcheck disable=SC2016
  stub_on kubectl '*' --exec '
    echo "Error from server (NotFound): $* not found" >&2
    exit 1'
  stub_on kubectl '*garagecluster*' --rc 1 \
    --err 'error: the server doesn'"'"'t have a resource type "garagecluster"'

  run run_guard

  assert_eq "the guard exits 0 when the Kind was never registered" "0" "$status"
  assert_not_contains "the guard stays silent when the Kind was never registered" \
    "$output" "ERROR:"
}

# ---------------------------------------------------------------------------
# Test 5: an unreadable cluster aborts instead of passing green
# ---------------------------------------------------------------------------
@test "check_relocated_infrastructure aborts when it cannot read the cluster" {
  make_unreachable_kubectl_stub

  run run_guard

  # Before the fix both lookups were `kubectl get ... >/dev/null 2>&1`, so a
  # refused connection was indistinguishable from a missing object and the guard
  # silently waved a pre-relocation cluster through to Step 2.
  assert_nonzero_exit "the guard exits non-zero when the lookup is inconclusive" "$status"
  assert_contains "the error says the verdict could not be determined" \
    "$output" "cannot determine whether this cluster predates"
  assert_contains "the error quotes the underlying kubectl failure" \
    "$output" "connection to the server"
}

# ---------------------------------------------------------------------------
# Test 6: ALLOW_PRE_RELOCATION downgrades the abort to a warning
# ---------------------------------------------------------------------------
@test "ALLOW_PRE_RELOCATION=true continues against a pre-relocation cluster" {
  make_kubectl_stub "get namespace openbao-system"

  run run_guard true

  # Without an override the only way past the guard is deleting the old stack,
  # which destroys the sole copy of the root token and the unseal-key shares
  # before the replacement has been proven.
  assert_eq "the guard continues under the override" "0" "$status"
  assert_contains "the override still reports what it found" \
    "$output" "namespace 'openbao-system' still exists"
  assert_contains "the override warns that both stacks now run side by side" \
    "$output" "ALLOW_PRE_RELOCATION=true"
}

# ---------------------------------------------------------------------------
# Test 7: the side-by-side window the override opens is actually waitable
#
# The override leaves HelmRelease/openbao running in openbao-system while Step 3
# creates the second one in shared-services. wait_for_helmreleases resolves a
# bare release name with an all-namespaces lookup, so that name now matches two
# objects: every poll would query the two-line result as one namespace, fail
# RFC-1123 validation, read no Ready status, and burn the full
# HELMRELEASE_TIMEOUT before aborting a deploy that has already applied half the
# new stack — with the old one untouched. Waiting on the qualified
# 'shared-services/openbao' is what makes the escape hatch deliver its promise.
# ---------------------------------------------------------------------------

# make_helmrelease_kubectl_stub
# Installs a kubectl stub for a cluster in the ALLOW_PRE_RELOCATION window:
# HelmRelease/openbao exists twice, Ready only in shared-services.
make_helmrelease_kubectl_stub() {
  # shellcheck disable=SC2016
  stub_on kubectl '*' --exec '
    echo "error: unexpected kubectl invocation: $*" >&2
    exit 1'
  stub_on kubectl "get helmrelease openbao -n openbao-system -o json" \
    --out '{"status":{"conditions":[{"type":"Ready","status":"False","reason":"Retired"}]}}'
  stub_on kubectl "get helmrelease openbao -n shared-services -o json" \
    --out '{"status":{"conditions":[{"type":"Ready","status":"True"}]}}'
  stub_on kubectl "get helmrelease --all-namespaces -o json" \
    --out '{"items":[{"metadata":{"name":"openbao","namespace":"openbao-system"}},{"metadata":{"name":"openbao","namespace":"shared-services"}}]}'
}

# run_wait_for_helmreleases <timeout> <release>...
run_wait_for_helmreleases() {
  local timeout="$1"
  shift
  (
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    wait_for_helmreleases "$timeout" "$@"
  ) 2>&1
}

@test "wait_for_helmreleases handles the openbao name existing in two namespaces" {
  make_helmrelease_kubectl_stub

  # A namespace-qualified entry ignores the duplicate and returns as soon as the
  # release is Ready in the namespace named.
  run run_wait_for_helmreleases 1 shared-services/openbao

  assert_eq "the qualified release is awaited in its own namespace" "0" "$status"
  assert_contains "the wait reports success" "$output" "All HelmReleases are Ready."

  # A bare name that matches two namespaces cannot be waited on at all. It must
  # say so at once instead of polling an invalid namespace until the timeout.
  local started elapsed
  started=$(date +%s)
  run run_wait_for_helmreleases 1 openbao
  elapsed=$(( $(date +%s) - started ))

  assert_nonzero_exit "an ambiguous bare release name fails" "$status"
  assert_contains "the error names the ambiguity" \
    "$output" "exists in more than one namespace"
  assert_contains "the error lists both namespaces" \
    "$output" "openbao-system, shared-services"
  assert_contains "the error names the qualified form to use instead" \
    "$output" "namespace/openbao"
  # Before the fix this path polled `-n "openbao-system\nshared-services"` and
  # only gave up after HELMRELEASE_TIMEOUT (600s by default).
  assert_eq "the ambiguity is reported without waiting out the timeout" \
    "true" "$([ "$elapsed" -lt 5 ] && echo true || echo false)"
}

# ---------------------------------------------------------------------------
# Test 8: production-caller contract — Phase 3 waits on the qualified name
#
# The function-level test above is only worth its runtime if the deploy path
# actually passes the qualified entry.
# ---------------------------------------------------------------------------
@test "the Phase 3 wait list names openbao with its namespace" {
  assert_file_matches \
    "the helm_releases array qualifies openbao as shared-services/openbao" \
    "$DEPLOY_INFRA_SH" \
    'helm_releases=(prometheus-operator-crds shared-services/openbao mariadb-operator-crds'
}
