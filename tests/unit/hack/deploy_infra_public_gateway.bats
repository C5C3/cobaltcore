#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify how hack/deploy-infra.sh publishes the Gateway openstack-gw in the
# external-cluster mode (EXTERNAL_CLUSTER=true):
#   1. EXTERNAL_LOADBALANCER defaults to true, PUBLIC_SOURCE_RANGES to empty,
#      and GATEWAY_CERTIFICATE to openstack/openstack-gw-tls.
#   2. split_ranges splits at commas and blanks without globbing, and
#      valid_ipv4_cidr takes a.b.c.d/n with octets up to 255 and n up to 32.
#   3. preflight refuses PUBLIC_SOURCE_RANGES beside EXTERNAL_LOADBALANCER other
#      than true, an entry that is no IPv4 CIDR, the knob in kind mode, and an
#      overlay without infrastructure/gateway-certificate.yaml; it needs yq
#      for EXTERNAL_LOADBALANCER other than true and for PUBLIC_SOURCE_RANGES,
#      and not for the default.
#   4. resolve_public_source_ranges appends the pod and node networks of
#      ConfigMap kube-system/shoot-info to PUBLIC_SOURCE_RANGES, each once,
#      and refuses an absent or unreadable ConfigMap, a missing network and a
#      network that is no IPv4 CIDR.
#   5. render_envoy_proxy, on the lab's infrastructure render, leaves every
#      document unchanged for the default, writes the resolved ranges under
#      PUBLIC_SOURCE_RANGES, makes envoy-public a ClusterIP Service without
#      externalTrafficPolicy under EXTERNAL_LOADBALANCER=false, passes the
#      kind mode through, and changes no other document.
#   6. configure_public_gateway issues the certificate for 127-0-0-1.nip.io,
#      waits for the Service's address and issues it again for
#      <a-b-c-d>.nip.io; on a re-run whose Service already has the address it
#      applies once; it waits for Ready at the current generation, moves an
#      existing dizzy route onto the suffix and leaves an absent one alone;
#      it aborts without an address in time, naming EXTERNAL_LOADBALANCER=false,
#      and on a hostname in place of an address; under
#      EXTERNAL_LOADBALANCER=false it issues for 127-0-0-1.nip.io and reads no
#      Service.
#   7. main() wires it: both Step 5 applies pipe through render_envoy_proxy,
#      configure_public_gateway runs behind an EXTERNAL_CLUSTER gate after
#      them and before the Gateway wait, and check_external_cluster calls
#      resolve_public_source_ranges behind a PUBLIC_SOURCE_RANGES gate.
#
# The script is sourced (its BASH_SOURCE guard keeps main() from running) and
# driven against a kubectl stub. Check 5 is skipped when kustomize or yq is
# not on PATH.
#
# Usage: bin/bats tests/unit/hack/deploy_infra_public_gateway.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/deploy_infra'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"
LAB_INFRA="$PROJECT_ROOT/deploy/overlays/metal-stack/infrastructure"

setup() {
  TMP="$BATS_TEST_TMPDIR"
}

# ---------------------------------------------------------------------------
# The kubectl stub. make_stub drops the rules, the calls and the manifests of
# the case before. A case then declares what its cluster answers:
#   $GET_ADDRESS                 the address the Service has; without a rule
#                                it never gets one, and a --times rule without
#                                output holds it back for that many polls
#   'get certificate*-o json*'   the Certificate's JSON
#   '-n dizzy get httproute*'    the HTTPRoute dizzy/dizzy-grafana, when it
#                                exists
#   'get configmap shoot-info*'  the ConfigMap's JSON, nothing for an absent
#                                one (--ignore-not-found), or a failed read
# Each `apply -f -` stores its stdin as $STUB_DIR/state/apply-<n>.yaml.
# ---------------------------------------------------------------------------
GET_ADDRESS='-n envoy-gateway-system get svc*jsonpath*'

make_stub() {
  rm -rf "$BATS_TEST_TMPDIR/stubs"
  stub_on kubectl '*'
  stub_on kubectl 'get certificate*' --out-raw 'openstack-gw-tls'
  # shellcheck disable=SC2016 # expands in the stub
  stub_on kubectl 'apply -f - -o jsonpath*' --exec '
    n=$(( $(ls "$STUB_DIR"/state/apply-*.yaml 2>/dev/null | wc -l) + 1 ))
    cat >"$STUB_DIR/state/apply-$n.yaml"
    printf "openstack/openstack-gw-tls"
'
  stub_on sleep '*'
}

# cert_json <generation> <observedGeneration of Ready=True>
cert_json() {
  printf '{"metadata":{"generation":%s},"status":{"conditions":[{"type":"Ready","status":"True","observedGeneration":%s}]}}' "$1" "$2"
}

# run_fn <command> [VAR=value...] — source deploy-infra.sh in a subshell
# with the stub first on PATH and the lab overlay as OVERLAY_ROOT, set the
# variables, run <command> (eval'd) and print its output and PUBLIC_SUFFIX.
run_fn() {
  local command="$1"
  shift
  (
    PATH="$STUB_DIR/bin:$PATH"
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    # shellcheck disable=SC2034 # read by the sourced script's functions
    EXTERNAL_CLUSTER=true OVERLAY_ROOT="$PROJECT_ROOT/deploy/overlays/metal-stack" POD_TIMEOUT=60
    local assignment
    for assignment in "$@"; do
      eval "${assignment%%=*}=\"\${assignment#*=}\""
    done
    eval "$command"
    echo "PUBLIC_SUFFIX=${PUBLIC_SUFFIX}"
  ) 2>&1
}

# run_preflight <path> [VAR=value...] — preflight_checks with the stubs and
# <path> as PATH.
run_preflight() {
  local path="$1"
  shift
  (
    unset EXTERNAL_CLUSTER EXTERNAL_OVERLAY EXTERNAL_LOADBALANCER PUBLIC_SOURCE_RANGES \
      WITH_CONTROLPLANE WITH_CONTROLPLANE_CR WITH_NFS WITH_CEPH WITH_DIZZY \
      WITH_CHAOS_MESH WITH_PROMETHEUS WITH_VPA WITH_METRICS_SERVER
    local assignment
    for assignment in "$@"; do
      export "${assignment?}"
    done
    PATH="$STUB_DIR/bin:$path"
    export PATH
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    preflight_checks
  ) 2>&1
}

# stub_path <dir> <with yq: true|false> — kubectl that answers `version`, and
# in <dir> the real jq, optionally the real yq, and what sourcing the script
# needs.
stub_path() {
  local dir="$1" cmd
  mkdir -p "$dir"
  for cmd in dirname date jq tr grep; do
    ln -sf "$(command -v "$cmd")" "$dir/$cmd"
  done
  if [[ "$2" == true ]] && command -v yq >/dev/null 2>&1; then
    ln -sf "$(command -v yq)" "$dir/yq"
  fi
  stub_on kubectl '*'
  stub_on kubectl 'config current-context*' --out lab
  stub_on docker '*'
  stub_on kind '*'
}

# ---------------------------------------------------------------------------
# Test 1: the knobs
# ---------------------------------------------------------------------------
@test "the defaults of the Gateway knobs" {
  local out
  out="$(unset EXTERNAL_LOADBALANCER PUBLIC_SOURCE_RANGES
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH" 2>/dev/null
    printf '%s|%s|%s' "$EXTERNAL_LOADBALANCER" "$PUBLIC_SOURCE_RANGES" "$GATEWAY_CERTIFICATE")"
  assert_eq "EXTERNAL_LOADBALANCER is true, PUBLIC_SOURCE_RANGES empty, the certificate openstack/openstack-gw-tls" \
    "true||openstack/openstack-gw-tls" "$out"
  out="$(export EXTERNAL_LOADBALANCER=false PUBLIC_SOURCE_RANGES=10.0.0.0/8
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH" 2>/dev/null
    printf '%s|%s' "$EXTERNAL_LOADBALANCER" "$PUBLIC_SOURCE_RANGES")"
  assert_eq "both pass through verbatim" "false|10.0.0.0/8" "$out"
}

# ---------------------------------------------------------------------------
# Test 2: split_ranges and valid_ipv4_cidr
# ---------------------------------------------------------------------------
@test "split_ranges and valid_ipv4_cidr" {
  local out
  # A file in the working directory, which a glob of * would expand to.
  touch "$TMP/match-me"
  # shellcheck source=/dev/null
  out="$(cd "$TMP" && source "$DEPLOY_INFRA_SH" 2>/dev/null &&
    split_ranges $'1.2.3.4/32, 5.6.7.0/24,,*  9.0.0.0/8\t10.0.0.0/8' | tr '\n' ' ')"
  assert_eq "commas, blanks and tabs separate; empty entries drop; * is not globbed" \
    "1.2.3.4/32 5.6.7.0/24 * 9.0.0.0/8 10.0.0.0/8 " "$out"
  # shellcheck source=/dev/null
  out="$(source "$DEPLOY_INFRA_SH" 2>/dev/null; split_ranges "" | wc -l | tr -d ' ')"
  assert_eq "an empty list yields no line" "0" "$out"

  local cidr verdicts=""
  for cidr in 92.209.233.207/32 0.0.0.0/0 255.255.255.255/32 10.240.0.0/13 \
    1.2.3.4 256.0.0.0/8 1.2.3.4/33 1.2.3/24 a.b.c.d/8 '1.2.3.4/32 ' '*'; do
    # shellcheck source=/dev/null
    if (source "$DEPLOY_INFRA_SH" 2>/dev/null; valid_ipv4_cidr "$cidr"); then
      verdicts+="+"
    else
      verdicts+="-"
    fi
  done
  assert_eq "four CIDRs pass, seven malformed entries fail" "++++-------" "$verdicts"
}

# ---------------------------------------------------------------------------
# Test 3: preflight
# ---------------------------------------------------------------------------
@test "preflight of the Gateway knobs" {
  local with_yq="$TMP/path-yq" without_yq="$TMP/path-no-yq"
  stub_path "$with_yq" true
  stub_path "$without_yq" false

  run run_preflight "$without_yq" EXTERNAL_CLUSTER=true
  assert_eq "the default passes without yq" "0" "$status"
  assert_contains "and reaches the end of preflight" "$output" "Pre-flight checks passed."

  run run_preflight "$without_yq" EXTERNAL_CLUSTER=true EXTERNAL_LOADBALANCER=false
  assert_eq "EXTERNAL_LOADBALANCER=false fails without yq" "1" "$status"
  assert_contains "naming yq" "$output" "need 'yq' on PATH"
  run run_preflight "$without_yq" EXTERNAL_CLUSTER=true PUBLIC_SOURCE_RANGES=10.0.0.0/8
  assert_contains "PUBLIC_SOURCE_RANGES fails without yq as well" "$output" "need 'yq' on PATH"

  if command -v yq >/dev/null 2>&1; then
    run run_preflight "$with_yq" EXTERNAL_CLUSTER=true EXTERNAL_LOADBALANCER=false
    assert_contains "EXTERNAL_LOADBALANCER=false passes with yq" "$output" "Pre-flight checks passed."
    run run_preflight "$with_yq" EXTERNAL_CLUSTER=true 'PUBLIC_SOURCE_RANGES=92.209.233.207/32, 203.0.113.0/24'
    assert_contains "two ranges separated by a comma and a blank pass" "$output" "Pre-flight checks passed."
    run run_preflight "$with_yq" EXTERNAL_CLUSTER=true EXTERNAL_LOADBALANCER=false PUBLIC_SOURCE_RANGES=10.0.0.0/8
    assert_eq "PUBLIC_SOURCE_RANGES beside EXTERNAL_LOADBALANCER=false fails" "1" "$status"
    assert_contains "naming the ClusterIP Service" "$output" "PUBLIC_SOURCE_RANGES needs EXTERNAL_LOADBALANCER=true"
    run run_preflight "$with_yq" EXTERNAL_CLUSTER=true 'PUBLIC_SOURCE_RANGES=10.0.0.0/8,10.1.2.3'
    assert_contains "an entry without a prefix length is refused by name" "$output" \
      "PUBLIC_SOURCE_RANGES holds '10.1.2.3', which is no IPv4 CIDR"
    run run_preflight "$with_yq" EXTERNAL_CLUSTER=true 'PUBLIC_SOURCE_RANGES=300.0.0.0/8'
    assert_contains "an octet over 255 is refused" "$output" "holds '300.0.0.0/8'"
  fi

  run run_preflight "$with_yq" PUBLIC_SOURCE_RANGES=10.0.0.0/8
  assert_eq "the kind mode refuses PUBLIC_SOURCE_RANGES" "1" "$status"
  assert_contains "naming the mode that reads it" "$output" \
    "PUBLIC_SOURCE_RANGES is read only under EXTERNAL_CLUSTER=true EXTERNAL_LOADBALANCER=true"

  mkdir -p "$TMP/no-cert/base" "$TMP/no-cert/infrastructure"
  : >"$TMP/no-cert/base/kustomization.yaml"
  : >"$TMP/no-cert/infrastructure/kustomization.yaml"
  run run_preflight "$with_yq" EXTERNAL_CLUSTER=true "EXTERNAL_OVERLAY=$TMP/no-cert"
  assert_eq "an overlay without gateway-certificate.yaml is refused" "1" "$status"
  assert_contains "naming the template" "$output" "has no infrastructure/gateway-certificate.yaml"

  # The last line, because skip ends the test and only the six checks above
  # need yq.
  command -v yq >/dev/null 2>&1 || skip "yq not installed"
}

# ---------------------------------------------------------------------------
# Test 4: resolve_public_source_ranges
# ---------------------------------------------------------------------------
@test "resolve_public_source_ranges adds the shoot's pod and node networks" {
  make_stub

  stub_on kubectl 'get configmap shoot-info*' --out-raw \
    '{"data":{"podNetwork":"10.240.0.0/13","podNetworks":"10.240.0.0/13","nodeNetwork":"10.128.108.0/22","nodeNetworks":"10.128.108.0/22,10.130.0.0/22"}}'
  run run_fn 'resolve_public_source_ranges; printf "RESOLVED=%s\n" "$(tr "\n" " " <<<"$PUBLIC_SOURCE_RANGES_RESOLVED")"' \
    'PUBLIC_SOURCE_RANGES=92.209.233.207/32 10.240.0.0/13'
  assert_contains "the ranges come first, then every pod and node network, each once" "$output" \
    "RESOLVED=92.209.233.207/32 10.240.0.0/13 10.128.108.0/22 10.130.0.0/22 "
  assert_contains "and are logged" "$output" "Gateway sources     : 92.209.233.207/32 10.240.0.0/13 10.128.108.0/22 10.130.0.0/22"

  stub_on kubectl 'get configmap shoot-info*'
  run run_fn resolve_public_source_ranges PUBLIC_SOURCE_RANGES=1.2.3.4/32
  assert_eq "a cluster without shoot-info is refused" "1" "$status"
  assert_contains "naming the ConfigMap and the way out" "$output" "Deploy without"

  stub_on kubectl 'get configmap shoot-info*' --rc 1 \
    --err 'Error from server (Forbidden): configmaps "shoot-info" is forbidden'
  run run_fn resolve_public_source_ranges PUBLIC_SOURCE_RANGES=1.2.3.4/32
  assert_contains "an unreadable ConfigMap is refused" "$output" "cannot read ConfigMap kube-system/shoot-info"

  stub_on kubectl 'get configmap shoot-info*' --out-raw '{"data":{"podNetworks":"10.240.0.0/13"}}'
  run run_fn resolve_public_source_ranges PUBLIC_SOURCE_RANGES=1.2.3.4/32
  assert_contains "a ConfigMap without a node network is refused" "$output" "names no pod network or no node network"

  stub_on kubectl 'get configmap shoot-info*' --out-raw '{"data":{"podNetworks":"10.240.0.0/13","nodeNetworks":"fd00::/64"}}'
  run run_fn resolve_public_source_ranges PUBLIC_SOURCE_RANGES=1.2.3.4/32
  assert_contains "a network that is no IPv4 CIDR is refused by name" "$output" "names 'fd00::/64' as a pod or node network"
}

# ---------------------------------------------------------------------------
# Test 5: render_envoy_proxy on the lab render
# ---------------------------------------------------------------------------
@test "render_envoy_proxy on deploy/overlays/metal-stack/infrastructure" {
  require_tool kustomize yq
  local render="$TMP/infra.yaml" out
  if ! kustomize build "$LAB_INFRA" >"$render" 2>"$TMP/kustomize.err"; then
    head -5 "$TMP/kustomize.err"
    fail "kustomize build $LAB_INFRA failed"
  fi
  local service='select(.kind == "EnvoyProxy" and .metadata.name == "envoy-public") | .spec.provider.kubernetes.envoyService'
  local others='select(.kind != "EnvoyProxy")'

  filter() {
    (
      # shellcheck source=/dev/null
      source "$DEPLOY_INFRA_SH" 2>/dev/null
      # shellcheck disable=SC2034 # read by render_envoy_proxy
      EXTERNAL_CLUSTER="$1" EXTERNAL_LOADBALANCER="$2" PUBLIC_SOURCE_RANGES_RESOLVED="$3"
      render_envoy_proxy <"$render"
    )
  }

  out="$(filter true true "")"
  assert_eq "the default leaves the render unchanged" "$(yq -N '.' "$render")" "$(yq -N '.' - <<<"$out")"

  out="$(filter true true $'92.209.233.207/32\n10.240.0.0/13')"
  assert_eq "PUBLIC_SOURCE_RANGES sets the resolved ranges, in order" "92.209.233.207/32,10.240.0.0/13" \
    "$(yq -N -r "$service | .loadBalancerSourceRanges | join(\",\")" - <<<"$out")"
  assert_eq "and keeps the LoadBalancer" "LoadBalancer" "$(yq -N -r "$service | .type" - <<<"$out")"
  assert_eq "and changes no other document" "$(yq -N "$others" "$render")" "$(yq -N "$others" - <<<"$out")"

  out="$(filter true false "")"
  assert_eq "EXTERNAL_LOADBALANCER=false makes envoy-public a ClusterIP Service" "ClusterIP" \
    "$(yq -N -r "$service | .type" - <<<"$out")"
  assert_eq "without externalTrafficPolicy, which a ClusterIP Service refuses" "false" \
    "$(yq -N -r "$service | has(\"externalTrafficPolicy\")" - <<<"$out")"
  assert_eq "and changes no other document" "$(yq -N "$others" "$render")" "$(yq -N "$others" - <<<"$out")"

  out="$(filter false false $'10.0.0.0/8')"
  assert_eq "the kind mode passes the stream through untouched" "$(cat "$render")" "$out"
}

# ---------------------------------------------------------------------------
# Test 6: configure_public_gateway
# ---------------------------------------------------------------------------
@test "configure_public_gateway issues the certificate for the Gateway's address" {
  # First run: no address on the first two polls.
  make_stub
  stub_on kubectl "$GET_ADDRESS" --out 154.41.192.90
  stub_on kubectl "$GET_ADDRESS" --out '' --times 2
  stub_on kubectl 'get certificate*-o json*' --out-raw "$(cert_json 2 2)"
  stub_on kubectl '-n dizzy get httproute*' --out httproute.gateway.networking.k8s.io/dizzy-grafana
  run run_fn configure_public_gateway
  assert_eq "a first run exits 0" "0" "$status"
  assert_contains "it sets PUBLIC_SUFFIX from the address" "$output" "PUBLIC_SUFFIX=154-41-192-90.nip.io"
  assert_eq "it applies twice" "2" "$(ls "$STUB_DIR"/state/apply-*.yaml | wc -l | tr -d ' ')"
  assert_eq "first for 127-0-0-1.nip.io, so the listener can start" "*.127-0-0-1.nip.io *.127-0-0-1.nip.io" \
    "$(yq -N -r '[.spec.commonName, .spec.dnsNames[0]] | join(" ")' "$STUB_DIR/state/apply-1.yaml")"
  assert_eq "then for the address" "*.154-41-192-90.nip.io *.154-41-192-90.nip.io" \
    "$(yq -N -r '[.spec.commonName, .spec.dnsNames[0]] | join(" ")' "$STUB_DIR/state/apply-2.yaml")"
  assert_eq "no placeholder is left" "" "$(grep -h PUBLIC_SUFFIX "$STUB_DIR"/state/apply-*.yaml || true)"
  # Without comments: the template's header names the placeholder, which the
  # substitution replaces there as well.
  assert_eq "the rest of the template is applied as it is" \
    "$(yq -N 'del(.spec.commonName) | del(.spec.dnsNames) | ... comments=""' "$LAB_INFRA/gateway-certificate.yaml")" \
    "$(yq -N 'del(.spec.commonName) | del(.spec.dnsNames) | ... comments=""' "$STUB_DIR/state/apply-2.yaml")"
  assert_contains "it reads the certificate the apply returned" "$(stub_calls_matching '^kubectl ')" \
    "kubectl get certificate openstack-gw-tls -n openstack -o json"
  assert_contains "it moves the dizzy route onto the suffix" "$(stub_calls_matching '^kubectl ')" \
    'kubectl -n dizzy patch httproute dizzy-grafana --type=merge -p {"spec":{"hostnames":["dizzy.154-41-192-90.nip.io"]}}'

  # Re-run: the Service has its address from the start; no dizzy route.
  make_stub
  stub_on kubectl "$GET_ADDRESS" --out 154.41.192.90
  stub_on kubectl 'get certificate*-o json*' --out-raw "$(cert_json 1 1)"
  run run_fn configure_public_gateway
  assert_eq "a re-run applies once" "1" "$(ls "$STUB_DIR"/state/apply-*.yaml | wc -l | tr -d ' ')"
  assert_eq "for the address it already has" "*.154-41-192-90.nip.io" \
    "$(yq -N -r '.spec.dnsNames[0]' "$STUB_DIR/state/apply-1.yaml")"
  assert_not_contains "and patches no absent dizzy route" "$(stub_calls_matching '^kubectl ')" "patch httproute"

  # A Ready condition of the previous generation does not count.
  make_stub
  stub_on kubectl "$GET_ADDRESS" --out 154.41.192.90
  stub_on kubectl 'get certificate*-o json*' --out-raw "$(cert_json 2 1)"
  run run_fn configure_public_gateway POD_TIMEOUT=0
  assert_eq "a certificate Ready at an older generation times out" "1" "$status"
  assert_contains "naming it" "$output" "Timed out waiting for Certificate/openstack-gw-tls in 'openstack'"

  # No address in time.
  make_stub
  stub_on kubectl 'get certificate*-o json*' --out-raw "$(cert_json 1 1)"
  run run_fn configure_public_gateway POD_TIMEOUT=0
  assert_eq "a Service without an address in time aborts" "1" "$status"
  assert_contains "naming the way out" "$output" "rerun with EXTERNAL_LOADBALANCER=false"

  # A hostname in place of an address.
  make_stub
  stub_on kubectl "$GET_ADDRESS" --out lb.example.net
  stub_on kubectl 'get certificate*-o json*' --out-raw "$(cert_json 1 1)"
  run run_fn configure_public_gateway
  assert_eq "a hostname in place of an address aborts" "1" "$status"
  assert_contains "because nip.io needs an IPv4 address" "$output" "got 'lb.example.net' from the load balancer"

  # EXTERNAL_LOADBALANCER=false: the port-forward suffix, no Service read.
  make_stub
  stub_on kubectl 'get certificate*-o json*' --out-raw "$(cert_json 1 1)"
  run run_fn configure_public_gateway EXTERNAL_LOADBALANCER=false
  assert_contains "EXTERNAL_LOADBALANCER=false keeps 127-0-0-1.nip.io" "$output" "PUBLIC_SUFFIX=127-0-0-1.nip.io"
  assert_eq "it applies once, for that suffix" "*.127-0-0-1.nip.io" \
    "$(yq -N -r '.spec.dnsNames[0]' "$STUB_DIR/state/apply-1.yaml")"
  assert_not_contains "and reads no Service" "$(stub_calls_matching '^kubectl ')" "get svc"
}

# ---------------------------------------------------------------------------
# Test 7: the wiring in main() and check_external_cluster
# ---------------------------------------------------------------------------
@test "main() and check_external_cluster call the Gateway functions" {
  assert_eq "both Step 5 applies of the overlay pipe through render_envoy_proxy" "2" \
    "$(grep -cE '(\| render_envoy_proxy \\$|\| render_envoy_proxy \| kubectl apply -f -$)' "$DEPLOY_INFRA_SH")"
  assert_contains "configure_public_gateway runs behind an EXTERNAL_CLUSTER gate" \
    "$(grep -B1 -E '^    configure_public_gateway$' "$DEPLOY_INFRA_SH")" \
    'if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then'
  assert_before "after the infrastructure apply of Step 5" \
    "$(line_of 'kubectl kustomize "${OVERLAY_ROOT}/infrastructure" | render_envoy_proxy | kubectl apply -f -')" \
    "$(grep -nE '^    configure_public_gateway$' "$DEPLOY_INFRA_SH" | cut -d: -f1)"
  assert_before "and before the Gateway wait" \
    "$(grep -nE '^    configure_public_gateway$' "$DEPLOY_INFRA_SH" | cut -d: -f1)" \
    "$(line_of 'wait_for_gateway_programmed openstack-gw openstack')"
  assert_contains "check_external_cluster resolves the ranges behind a PUBLIC_SOURCE_RANGES gate" \
    "$(grep -B1 -E '^    resolve_public_source_ranges$' "$DEPLOY_INFRA_SH")" \
    'if [[ -n "${PUBLIC_SOURCE_RANGES}" ]]; then'
  assert_contains "preflight_external_cluster checks the knobs" \
    "$(awk '/^preflight_external_cluster\(\) \{/,/^}/' "$DEPLOY_INFRA_SH")" "preflight_public_source_ranges"
}
