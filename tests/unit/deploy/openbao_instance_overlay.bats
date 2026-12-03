#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the kind-only posture of the proving OpenBao instance:
#
#   - kustomize build deploy/overlays/kind/infrastructure renders exactly one
#     OpenBaoCluster/openbao-instance, and it renders `paused: true` — the
#     operator blind-creates the fixed-name unseal Secret on its first
#     reconcile, so it must not run before hack/deploy-infra.sh has
#     materialized and stamped the key custodied in the management OpenBao.
#   - the same build renders exactly one ExternalSecret/openbao-instance-unseal-key,
#     and that ExternalSecret is refreshPolicy: CreatedOnce. The Secret is the
#     instance's STATIC SEAL: a second, different value under a live instance
#     makes its raft store undecryptable for good, so the ExternalSecret must
#     materialize once and never converge.
#   - kustomize build deploy/bases/infrastructure renders ZERO of either.
#     Profile Development (one replica, no PDB, no anti-affinity), a static seal
#     whose key sits in a Secret in the shared openstack namespace, 1Gi of raft
#     storage and a cluster-scoped auth-delegator binding are a proving posture,
#     not a production one; the production instance arrives with the Barbican
#     onboarding.
#   - spec.selfInit.requests still carries exactly the pinned request names.
#     self-init is ONE-SHOT — the stanzas run only against freshly initialized
#     storage — so a request added to a CR whose PVC survived is silently never
#     applied. Pinning the list here means such an edit cannot land without
#     confronting that.
#   - the openbao-operator HelmRelease runs the operator multi-tenant with
#     namespacePodSecurityLabels.mode external, sets no WATCH_NAMESPACE (which
#     would pin the controller to one namespace), and the kind overlay carries
#     the OpenBaoTenant that admits openstack. A namespace without a tenant
#     never gets its instance reconciled. The tenant lives in
#     openbao-operator-system, the only namespace whose tenants may override
#     the default LimitRange and quota, its quota admits 100 pods, and its
#     overrides set no limit.
#
# Usage: bin/bats tests/unit/deploy/openbao_instance_overlay.bats

load '../../lib/bats/common'

KIND_INFRA_DIR="$PROJECT_ROOT/deploy/overlays/kind/infrastructure"
PROD_INFRA_DIR="$PROJECT_ROOT/deploy/bases/infrastructure"
INSTANCE_FILE="$PROJECT_ROOT/deploy/bases/devstack/infrastructure/openbao-instance.yaml"
OPERATOR_RELEASE_FILE="$PROJECT_ROOT/deploy/bases/operators/releases/openbao-operator.yaml"
DEPLOY_SCRIPT="$PROJECT_ROOT/hack/deploy-infra.sh"

# The complete permanent configuration of the instance, in declaration order.
SELF_INIT_REQUESTS="barbican_kv barbican_secretstore_policy approle_auth \
barbican_approle_role kubernetes_auth kubernetes_auth_config provisioner_policy \
provisioner_k8s_role"

# --- Test 1: the kind overlay renders the paused CR and its ExternalSecret ---
@test "kustomize build deploy/overlays/kind/infrastructure renders the paused OpenBaoCluster + its ExternalSecret" {
  require_tool kustomize yq

  local rendered
  if ! rendered="$(kustomize build "$KIND_INFRA_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $KIND_INFRA_DIR failed"
  fi

  local cr_count paused es_count refresh_policy creation_policy
  cr_count="$(printf '%s\n' "$rendered" | yq -r \
    '[select(.kind == "OpenBaoCluster" and .metadata.name == "openbao-instance")] | length' \
    2>/dev/null | awk '{s+=$1} END {print s+0}')"
  paused="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "OpenBaoCluster" and .metadata.name == "openbao-instance") | .spec.paused' \
    2>/dev/null | head -n1)"
  es_count="$(printf '%s\n' "$rendered" | yq -r \
    '[select(.kind == "ExternalSecret" and .metadata.name == "openbao-instance-unseal-key")] | length' \
    2>/dev/null | awk '{s+=$1} END {print s+0}')"
  refresh_policy="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "ExternalSecret" and .metadata.name == "openbao-instance-unseal-key") | .spec.refreshPolicy' \
    2>/dev/null | head -n1)"
  creation_policy="$(printf '%s\n' "$rendered" | yq -r \
    'select(.kind == "ExternalSecret" and .metadata.name == "openbao-instance-unseal-key") | .spec.target.creationPolicy' \
    2>/dev/null | head -n1)"

  assert_eq "the kind overlay renders exactly one OpenBaoCluster/openbao-instance" "1" "$cr_count"
  assert_eq "the rendered instance starts paused" "true" "$paused"
  assert_eq "the kind overlay renders exactly one ExternalSecret/openbao-instance-unseal-key" \
    "1" "$es_count"
  assert_eq "the unseal-key ExternalSecret materializes once and never converges" \
    "CreatedOnce" "$refresh_policy"
  # Orphan keeps the single controller-ownerReference slot free for the
  # OpenBaoCluster. Under Owner, ESO takes it, hack/deploy-infra.sh can attach
  # no ownership proof the operator accepts — its openbao.org/owner-uid
  # annotation is denied to outside writers by the operator's own
  # ValidatingAdmissionPolicy — and the instance never adopts the custodied key.
  assert_eq "the unseal-key ExternalSecret leaves the controller ownerReference slot free" \
    "Orphan" "$creation_policy"
}

# --- Test 2: the production overlay renders neither ---
@test "kustomize build deploy/bases/infrastructure renders no proving instance" {
  require_tool kustomize yq

  local rendered
  if ! rendered="$(kustomize build "$PROD_INFRA_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $PROD_INFRA_DIR failed"
  fi

  local cr_count es_count
  cr_count="$(printf '%s\n' "$rendered" | yq -r \
    '[select(.kind == "OpenBaoCluster")] | length' 2>/dev/null | awk '{s+=$1} END {print s+0}')"
  es_count="$(printf '%s\n' "$rendered" | yq -r \
    '[select(.kind == "ExternalSecret" and .metadata.name == "openbao-instance-unseal-key")] | length' \
    2>/dev/null | awk '{s+=$1} END {print s+0}')"

  assert_eq "the production overlay renders zero OpenBaoCluster resources" "0" "$cr_count"
  assert_eq "the production overlay renders zero openbao-instance-unseal-key ExternalSecrets" \
    "0" "$es_count"
}

# --- Test 3: the one-shot self-init request list is pinned ---
@test "spec.selfInit.requests carries exactly the pinned request names" {
  if [[ ! -f "$INSTANCE_FILE" ]]; then
    fail "$INSTANCE_FILE does not exist"
  fi
  require_tool yq

  local actual expected
  actual="$(yq -r 'select(.kind == "OpenBaoCluster") | .spec.selfInit.requests[].name' \
    "$INSTANCE_FILE" 2>/dev/null | tr '\n' ' ' | sed 's/ *$//')"
  expected="$(printf '%s' "$SELF_INIT_REQUESTS" | tr -s ' \\\n' ' ' | sed 's/ *$//')"

  assert_eq "self-init is one-shot: changing this list means recreating the instance (CR AND PVC)" \
    "$expected" "$actual"
}

# --- Test 4: the operator release runs multi-tenant, and openstack is onboarded ---
@test "the openbao-operator HelmRelease runs multi-tenant and the kind overlay onboards openstack" {
  require_tool yq

  local mode psl_mode values
  mode="$(yq -r '.spec.values.tenancy.mode' "$OPERATOR_RELEASE_FILE" 2>/dev/null | head -n1)"
  psl_mode="$(yq -r '.spec.values.tenancy.namespacePodSecurityLabels.mode' \
    "$OPERATOR_RELEASE_FILE" 2>/dev/null | head -n1)"
  values="$(yq -r '.spec.values' "$OPERATOR_RELEASE_FILE" 2>/dev/null)"

  # The c5c3 operator projects a dedicated instance into service namespaces
  # created at runtime, which no single-tenant controller can reach.
  assert_eq "the release requests multi-tenant mode" "multi" "$mode"
  # Under the chart default (enforce) the provisioner holds update and patch on
  # namespaces cluster-wide and stamps restricted Pod Security labels onto every
  # onboarded namespace, openstack included.
  assert_eq "the provisioner is denied every Namespace mutation" "external" "$psl_mode"
  # The controller derives its tenancy from WATCH_NAMESPACE, which the chart
  # sets in single mode only, so tenancy.mode: multi is what leaves it unset,
  # and any value reintroduced here pins it to one namespace and strands every
  # other one.
  assert_not_contains "no WATCH_NAMESPACE pins the controller to a single namespace" \
    "$values" "WATCH_NAMESPACE"

  require_tool kustomize

  local rendered tenant
  if ! rendered="$(kustomize build "$KIND_INFRA_DIR" 2>&1)"; then
    echo "$rendered" | head -20
    fail "kustomize build $KIND_INFRA_DIR failed"
  fi
  tenant="$(printf '%s\n' "$rendered" | yq \
    'select(.kind == "OpenBaoTenant" and .metadata.name == "openstack")' 2>/dev/null)"

  # Without a tenant admitting the namespace the controller waits for the
  # RoleBinding tenant onboarding creates and pauses every reconcile in it,
  # silently, at V(1), leaving the OpenBaoCluster with an empty status and no
  # StatefulSet until deploy-infra's Available wait times out.
  assert_eq "the kind overlay onboards the openstack namespace" "openstack" \
    "$(printf '%s\n' "$tenant" | yq -r '.spec.targetNamespace' 2>/dev/null)"
  # The chart's admission policy accepts spec.quota and spec.limitRange only on
  # a tenant in the operator namespace; anywhere else the apply is denied.
  assert_eq "the tenant lives in the operator namespace" "openbao-operator-system" \
    "$(printf '%s\n' "$tenant" | yq -r '.metadata.namespace' 2>/dev/null)"
  # The provisioner's default quota of 50 pods refuses the pods of a Standard
  # ControlPlane past the fiftieth.
  assert_eq "the tenant quota admits 100 pods" "100" \
    "$(printf '%s\n' "$tenant" | yq -r '.spec.quota.hard.pods' 2>/dev/null)"
  # The provisioner's default LimitRange gives every container without a CPU
  # limit a 500m one, which throttles each uWSGI cold start; the service
  # operators set no CPU limit.
  assert_eq "the tenant LimitRange sets no default CPU limit" "null" \
    "$(printf '%s\n' "$tenant" | yq -r '.spec.limitRange.limits[0].default.cpu' 2>/dev/null)"
  # Nor a 512Mi one for memory: Standard sets no MariaDB or Memcached memory,
  # and production, which has no tenant, gives them no limit either.
  assert_eq "the tenant LimitRange sets no default memory limit" "null" \
    "$(printf '%s\n' "$tenant" | yq -r '.spec.limitRange.limits[0].default.memory' 2>/dev/null)"
  # A limits.* quota rejects every pod that sets no such limit.
  assert_eq "the tenant quota carries no limits.cpu" "null" \
    "$(printf '%s\n' "$tenant" | yq -r '.spec.quota.hard["limits.cpu"]' 2>/dev/null)"
  assert_eq "the tenant quota carries no limits.memory" "null" \
    "$(printf '%s\n' "$tenant" | yq -r '.spec.quota.hard["limits.memory"]' 2>/dev/null)"
}

# --- Test 5: the deploy resolves the API-server egress and patches it with the un-pause ---
@test "hack/deploy-infra.sh resolves the API-server endpoints and patches them with the un-pause" {
  if [[ ! -f "$DEPLOY_SCRIPT" ]]; then
    fail "$DEPLOY_SCRIPT does not exist"
  fi

  # Resolved from the object kube-apiserver maintains for itself.
  assert_file_matches "the deploy resolves the API-server endpoints from EndpointSlice default/kubernetes" \
    "$DEPLOY_SCRIPT" "kubectl get endpointslice kubernetes -n default"

  # One patch, not two. Un-pausing first would let the operator render its
  # NetworkPolicy without the port-6443 egress rules, and the instance wedges its
  # raft store on that first reconcile — recoverable only by deleting the CR AND
  # its PVC. The single patch is therefore the contract, not a tidiness preference.
  # Backslashes are stripped so the assertions hold for either shell quoting style.
  local unpause_patch
  unpause_patch="$(grep -A2 'kubectl patch openbaocluster openbao-instance' "$DEPLOY_SCRIPT" |
    tr -d '\\' | tr '\n' ' ')"
  assert_contains "the un-pause patch carries apiServerEndpointIPs" \
    "$unpause_patch" "apiServerEndpointIPs"
  assert_contains "the un-pause patch still clears spec.paused" \
    "$unpause_patch" '"paused":false'

  # The overlay must NOT set the field: a kind node address does not survive a
  # cluster re-creation, so a hardcoded value would be wrong on the second cluster.
  # Last, because the skip without yq ends the test.
  require_tool yq
  local overlay_ips
  overlay_ips="$(yq -r \
    'select(.kind == "OpenBaoCluster") | .spec.network.apiServerEndpointIPs // "null"' \
    "$INSTANCE_FILE" 2>/dev/null | head -n1)"
  assert_eq "the overlay hardcodes no API-server endpoint IPs" "null" "$overlay_ips"
}
