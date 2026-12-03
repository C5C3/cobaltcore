#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Exercise the public deployment stages as a consumer would: render under the
# default load restrictions, check ownership and references across stages, and
# require all reusable assets to live in bases. Use real dashboard data in a temporary copy;
# this test neither contacts a cluster nor changes a developer's staged assets.
# The copy and the renders of the five public stages are made once for the
# file, and no test changes them; each test writes its other renders under its
# own $BATS_TEST_TMPDIR. A failed public render fails setup_file, and with it
# every test of the file, including the three that read no public render.
#
# Usage: bin/bats tests/unit/deploy/base_catalog.bats

load '../../lib/bats/common'

PUBLIC_STAGES="operators tls shared-openbao eso-store controlplane-operator"

# bats sets errexit but not pipefail. Without it, a yq that fails in front of
# the jq of canonicalize would go unnoticed, in setup_file as in a test.
setup_file() {
  require_tool kustomize yq jq
  set -o pipefail
  TEST_ROOT="$BATS_FILE_TMPDIR/root"
  mkdir -p "$TEST_ROOT"
  cp -R "$PROJECT_ROOT/deploy" "$TEST_ROOT/deploy"
  cp "$PROJECT_ROOT/operators/keystone/dashboards/keystone-operator.json" \
    "$TEST_ROOT/deploy/bases/prometheus/keystone-operator.json"
  export TEST_ROOT
  local public
  for public in $PUBLIC_STAGES; do
    render "deploy/bases/$public" "$BATS_FILE_TMPDIR/public-$public"
  done
}

setup() {
  set -o pipefail
}

# Canonicalize complete objects, retaining list order and every field value.
# Resource ordering and YAML key ordering are not deployment behavior.
canonicalize() {
  yq -o=json -I0 '.' - |
    jq -S -s 'map(select(. != null)) |
      sort_by(.apiVersion, .kind, .metadata.namespace // "", .metadata.name)'
}

render() {
  local path="$1" output="$2"
  if ! kustomize build "$TEST_ROOT/$path" > "$output.yaml" 2> "$output.stderr"; then
    cat "$output.stderr" >&2
    fail "kustomize build $path"
  fi
  canonicalize < "$output.yaml" > "$output.json"
}

assert_json() {
  assert_eq "$1" "true" "$(jq -r "$3" "$2")"
}

# Kubernetes resource identity is group/kind/namespace/name. Different served
# versions of the same resource must not hide an ownership collision.
UNIQUE_IDENTITIES='def identity:
  [(.apiVersion | split("/") | if length == 1 then "" else .[0] end),
   .kind, .metadata.namespace // "", .metadata.name];
  length == (unique_by(identity) | length)'

@test "public stage inventory" {
for public in $PUBLIC_STAGES; do
  soft assert_json "$public has unique resource identities" \
    "$BATS_FILE_TMPDIR/public-$public.json" "$UNIQUE_IDENTITIES"
done
assert_eq "deployment root contains only bases, overlays and examples" \
  "bases examples overlays" "$(find "$PROJECT_ROOT/deploy" -mindepth 1 -maxdepth 1 -type d -exec basename {} \; | sort | paste -sd ' ' -)"

OPERATORS="$BATS_FILE_TMPDIR/public-operators.json"
assert_json "operators contain only namespaces, sources and operator reconciliation objects" \
  "$OPERATORS" 'all(.[];
    .kind == "Namespace" or .kind == "HelmRepository" or .kind == "GitRepository" or
    .kind == "OCIRepository" or .kind == "HelmRelease" or
    (.kind == "Kustomization" and .apiVersion == "kustomize.toolkit.fluxcd.io/v1"))'
assert_json "operators exclude Flux bootstrap and both delayed server/operator releases" \
  "$OPERATORS" 'all(.[]; .kind != "FluxInstance" and
    (.kind != "HelmRelease" or (.metadata.name != "openbao" and .metadata.name != "c5c3-operator")))'
assert_json "operators protect every owned namespace from Flux pruning" "$OPERATORS" \
  '[.[] | select(.kind == "Namespace")] |
    length > 0 and all(.[]; .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] == "disabled")'
assert_eq "operators retain the three Git-sourced installer controllers" \
  "k-orc,messaging-topology-operator,rabbitmq-cluster-operator" \
  "$(jq -r '[.[] | select(.kind == "Kustomization") | .metadata.name] | sort | join(",")' "$OPERATORS")"
assert_json "operators include cert-manager, ESO and the separate OpenBao instance operator" \
  "$OPERATORS" '[.[] | select(.kind == "HelmRelease") | .metadata.name] as $names |
    ["cert-manager", "external-secrets", "openbao-operator"] | all(.[]; . as $name | $names | index($name) != null)'

assert_eq "TLS stage owns the four issuer identities" \
  "openbao-ca-issuer,openstack-db-ca-issuer,openstack-ovn-ca-issuer,selfsigned-cluster-issuer" \
  "$(jq -r '[.[] | select(.kind == "ClusterIssuer") | .metadata.name] | sort | join(",")' "$BATS_FILE_TMPDIR/public-tls.json")"
assert_json "TLS stage contains certificates and issuers, with no operator or secret backend" \
  "$BATS_FILE_TMPDIR/public-tls.json" 'length > 0 and all(.[]; .kind == "Certificate" or .kind == "ClusterIssuer")'
assert_json "shared OpenBao is one management HelmRelease with environment-selected storage" \
  "$BATS_FILE_TMPDIR/public-shared-openbao.json" 'length == 1 and
    .[0].kind == "HelmRelease" and .[0].metadata.name == "openbao" and
    .[0].metadata.namespace == "shared-services" and
    (.[0].spec.values.server.dataStorage | has("storageClass") | not) and
    .[0].spec.values.server.ha.enabled == true and .[0].spec.values.server.ha.replicas == 3'
assert_json "ESO stage is one shared store, retaining its namespace grant boundary" \
  "$BATS_FILE_TMPDIR/public-eso-store.json" 'length == 1 and
    .[0].kind == "ClusterSecretStore" and .[0].metadata.name == "openbao-cluster-store" and
    (.[0].spec.conditions | map(.namespaces) | add | sort) == ["openstack", "shared-services"]'
assert_json "controlplane-operator stage owns one operator release, not a ControlPlane instance" \
  "$BATS_FILE_TMPDIR/public-controlplane-operator.json" 'length == 1 and
    .[0].kind == "HelmRelease" and .[0].metadata.name == "c5c3-operator" and
    .[0].metadata.namespace == "c5c3-system"'
assert_json "controlplane-operator release waits for the three infrastructure operators and is not suspended" \
  "$BATS_FILE_TMPDIR/public-controlplane-operator.json" \
  '[.[0].spec.dependsOn[] | .namespace + "/" + .name] == ["external-secrets/external-secrets", "mariadb-system/mariadb-operator", "memcached-system/memcached-operator"] and (.[0].spec | has("suspend") | not)'

jq -s 'add' "$BATS_FILE_TMPDIR"/public-*.json > "$BATS_TEST_TMPDIR/stages.json"
assert_json "five independently reconciled stages have no overlapping resource ownership" \
  "$BATS_TEST_TMPDIR/stages.json" "$UNIQUE_IDENTITIES"
assert_json "every stage namespace is supplied, except pre-existing Flux bootstrap namespace" \
  "$BATS_TEST_TMPDIR/stages.json" '. as $all | all(.[];
    .metadata.namespace as $ns | $ns == null or $ns == "flux-system" or
    any($all[]; .kind == "Namespace" and .metadata.name == $ns))'
assert_json "every chart and Git installer source reference resolves across the stages" \
  "$BATS_TEST_TMPDIR/stages.json" '. as $all |
    [.[] as $owner |
      (if $owner.kind == "HelmRelease" then $owner.spec.chart.spec.sourceRef // $owner.spec.chartRef
       elif $owner.kind == "Kustomization" then $owner.spec.sourceRef else empty end) as $ref |
      any($all[]; .kind == $ref.kind and .metadata.name == $ref.name and
        (.metadata.namespace // "") == ($ref.namespace // $owner.metadata.namespace // ""))] |
    length > 0 and all(.[]; . == true)'
assert_json "every HelmRelease dependency resolves to a release in the stage set" \
  "$BATS_TEST_TMPDIR/stages.json" '. as $all |
    [.[] | select(.kind == "HelmRelease") | . as $owner | .spec.dependsOn[]? as $ref |
      any($all[]; .kind == "HelmRelease" and .metadata.name == $ref.name and
        (.metadata.namespace // "") == ($ref.namespace // $owner.metadata.namespace // ""))] |
    length > 0 and all(.[]; . == true)'
assert_json "certificate issuer references resolve inside the TLS stage" \
  "$BATS_FILE_TMPDIR/public-tls.json" '. as $all |
    [.[] | select(.kind == "Certificate") | .spec.issuerRef as $ref |
      any($all[]; .kind == $ref.kind and .metadata.name == $ref.name)] |
    length > 0 and all(.[]; . == true)'
}

@test "checked-in examples customize public bases under default load restrictions" {
OPERATORS="$BATS_FILE_TMPDIR/public-operators.json"
render "deploy/examples/base-customization/shared-openbao" "$BATS_TEST_TMPDIR/customized-openbao"
assert_json "the OpenBao example selects its storage class and volume size" \
  "$BATS_TEST_TMPDIR/customized-openbao.json" '.[0].spec.values.server.dataStorage.storageClass == "example-fast-storage" and
    .[0].spec.values.server.dataStorage.size == "20Gi"'
assert_eq "a storage customization preserves every unrelated OpenBao field" \
  "$(jq -S 'map(del(.spec.values.server.dataStorage.storageClass, .spec.values.server.dataStorage.size))' "$BATS_FILE_TMPDIR/public-shared-openbao.json")" \
  "$(jq -S 'map(del(.spec.values.server.dataStorage.storageClass, .spec.values.server.dataStorage.size))' "$BATS_TEST_TMPDIR/customized-openbao.json")"
render "deploy/examples/base-customization/operators" "$BATS_TEST_TMPDIR/customized-operators"
assert_json "the operator example sets Keystone replicas and resource requests" \
  "$BATS_TEST_TMPDIR/customized-operators.json" '[.[] | select(.kind == "HelmRelease" and
    .metadata.name == "keystone-operator" and .metadata.namespace == "keystone-system")] |
    length == 1 and .[0].spec.values.replicas == 2 and
    .[0].spec.values.resources == {requests: {cpu: "100m", memory: "192Mi"}}'
WITHOUT_KEYSTONE_SIZING='map(if .kind == "HelmRelease" and .metadata.name == "keystone-operator" and
  .metadata.namespace == "keystone-system" then del(.spec.values.replicas, .spec.values.resources) else . end)'
assert_eq "the operator example preserves all other operators and Keystone settings" \
  "$(jq -S "$WITHOUT_KEYSTONE_SIZING" "$OPERATORS")" \
  "$(jq -S "$WITHOUT_KEYSTONE_SIZING" "$BATS_TEST_TMPDIR/customized-operators.json")"
}

@test "bootstrap files remain independently consumable" {
canonicalize < "$PROJECT_ROOT/deploy/bases/operators/namespaces.yaml" > "$BATS_TEST_TMPDIR/raw-namespaces.json"
assert_json "raw namespace file remains a nonempty Namespace stream" \
  "$BATS_TEST_TMPDIR/raw-namespaces.json" 'length > 0 and all(.[]; .kind == "Namespace")'
canonicalize < "$PROJECT_ROOT/deploy/bases/flux/fluxinstance.yaml" > "$BATS_TEST_TMPDIR/raw-fluxinstance.json"
assert_json "raw FluxInstance remains the bootstrap CR without automatic Git synchronization" \
  "$BATS_TEST_TMPDIR/raw-fluxinstance.json" 'length == 1 and .[0].kind == "FluxInstance" and
    .[0].metadata.name == "flux" and .[0].metadata.namespace == "flux-system" and
    (.[0].spec | has("sync") | not)'
render "deploy/bases/flux" "$BATS_TEST_TMPDIR/flux-runtime"
assert_eq "the Flux base owns exactly the independently applied runtime CR" \
  "$(cat "$BATS_TEST_TMPDIR/raw-fluxinstance.json")" "$(cat "$BATS_TEST_TMPDIR/flux-runtime.json")"

for raw in cert-manager external-secrets garage-operator mariadb-operator openbao \
  c5c3-charts k-orc openbao-operator prometheus-community rabbitmq-cluster-operator \
  messaging-topology-operator; do
  canonicalize < "$PROJECT_ROOT/deploy/bases/operators/sources/$raw.yaml" > "$BATS_TEST_TMPDIR/raw-source.json"
  soft assert_json "$raw source remains readable inside its owning base" \
    "$BATS_TEST_TMPDIR/raw-source.json" 'length == 1 and
      (.[0].kind == "HelmRepository" or .[0].kind == "GitRepository" or .[0].kind == "OCIRepository")'
done
}

@test "environment overlays are independent consumers of shared bases" {
# A base may not depend on an environment. An overlay may depend on its own
# environment and shared bases, but not on a sibling environment's choices.
while IFS= read -r recipe; do
  recipe_dir="$(dirname "$recipe")"
  while IFS= read -r resource; do
    [[ -d "$recipe_dir/$resource" ]] || continue
    resolved="$(cd "$recipe_dir/$resource" && pwd -P)"
    case "$recipe" in
      */deploy/bases/*) forbidden="/deploy/overlays/" ;;
      */deploy/overlays/kind/*) forbidden="/deploy/overlays/metal-stack/" ;;
      */deploy/overlays/metal-stack/*) forbidden="/deploy/overlays/kind/" ;;
    esac
    soft assert_eq "${recipe#"$TEST_ROOT/"} does not import a dependent/sibling environment" \
      "false" "$(case "$resolved/" in *"$forbidden"*) echo true ;; *) echo false ;; esac)"
  done < <(yq -r '.resources[]' "$recipe")
done < <(find "$TEST_ROOT/deploy/bases" "$TEST_ROOT/deploy/overlays" -name kustomization.yaml -type f | sort)
}

@test "monitoring namespace has one owner in managed deployments" {
render "deploy/overlays/kind/prometheus" "$BATS_TEST_TMPDIR/prometheus-standalone"
render "deploy/overlays/kind/prometheus-managed" "$BATS_TEST_TMPDIR/prometheus-managed"
render "deploy/overlays/metal-stack/prometheus" "$BATS_TEST_TMPDIR/prometheus-lab"
render "deploy/overlays/kind/base" "$BATS_TEST_TMPDIR/kind-base"
assert_json "standalone Prometheus still supplies monitoring" \
  "$BATS_TEST_TMPDIR/prometheus-standalone.json" '[.[] | select(.kind == "Namespace" and .metadata.name == "monitoring")] | length == 1'
assert_json "managed Prometheus delegates namespaces to the environment base" \
  "$BATS_TEST_TMPDIR/prometheus-managed.json" 'all(.[]; .kind != "Namespace")'
assert_json "lab Prometheus also delegates namespaces to the environment base" \
  "$BATS_TEST_TMPDIR/prometheus-lab.json" 'all(.[]; .kind != "Namespace")'
assert_eq "managed Prometheus changes only namespace ownership" \
  "$(jq -S 'map(select(.kind != "Namespace"))' "$BATS_TEST_TMPDIR/prometheus-standalone.json")" \
  "$(cat "$BATS_TEST_TMPDIR/prometheus-managed.json")"
jq -s 'add' "$BATS_TEST_TMPDIR/kind-base.json" "$BATS_TEST_TMPDIR/prometheus-managed.json" \
  > "$BATS_TEST_TMPDIR/kind-with-monitoring.json"
assert_json "kind base plus managed Prometheus owns each resource once" \
  "$BATS_TEST_TMPDIR/kind-with-monitoring.json" "$UNIQUE_IDENTITIES"
}
