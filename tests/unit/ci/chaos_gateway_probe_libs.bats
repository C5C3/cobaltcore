#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the Gateway lookup of the chaos suites and the two probe libraries
# that source it, against a stub kubectl:
#   - tests/e2e-chaos/lib/gateway.sh: gateway_ip and its two failures
#   - tests/e2e-chaos/cert-manager-outage/probe-lib.sh: the fields of the
#     Certificate and of the state ConfigMap, and the leaf certificate of the
#     Secret and of the listener
#   - tests/e2e-chaos/envoy-gateway-outage/probe-lib.sh: the Accepted status
#     of the late route and the HTTP status behind it
#
# The kubectl rule of an exec keeps the last two arguments of the Python
# probe, its address and its hostname. The probe itself does not run: no test
# opens a TLS connection. The certificate of the Secret comes from openssl.
# Needs openssl and sha256sum.
#
# Usage: bin/bats tests/unit/ci/chaos_gateway_probe_libs.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

GATEWAY_LIB="$PROJECT_ROOT/tests/e2e-chaos/lib/gateway.sh"
CERT_LIB="$PROJECT_ROOT/tests/e2e-chaos/cert-manager-outage/probe-lib.sh"
ROUTE_LIB="$PROJECT_ROOT/tests/e2e-chaos/envoy-gateway-outage/probe-lib.sh"

# The one call gateway_ip makes.
GATEWAY_LOOKUP='get svc -n envoy-gateway-system -l gateway.envoyproxy.io/owning-gateway-name=openstack-gw -o jsonpath={.items[*].spec.clusterIP}'

setup() {
  require_tool openssl sha256sum
  PEM="$BATS_TEST_TMPDIR/leaf.pem"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
    -subj /CN=keystone.127-0-0-1.nip.io -keyout "$BATS_TEST_TMPDIR/leaf.key" -out "$PEM" 2>/dev/null
  stub_on kubectl 'get svc *' --out-raw '10.96.0.7 10.96.0.8'
}

# run_lib <library> <shell code>
# Runs the code with the library sourced under set -euo pipefail, the way the
# scripts of the suites source it. GW_IP is unset unless the code sets it.
run_lib() {
  run --separate-stderr with_stubs env -u GW_IP NAMESPACE=openstack \
    bash -c "set -euo pipefail; . '$1'; $2"
}

# answer_exec <pod> <answer>
# Lets an exec into the pod print the answer and keep the address and the
# hostname it passes to the probe in $STUB_DIR/state/target.
answer_exec() {
  stub_on kubectl "exec $1 -n openstack -- python3 -c *" --exec "
printf '%s %s' \"\${@: -2}\" >\"\$STUB_DIR/state/target\"
printf '%s\n' '$2'"
}

# --- (a) gateway_ip ---
@test "gateway_ip prints the first ClusterIP of the proxy Service" {
  run_lib "$GATEWAY_LIB" gateway_ip
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the first address alone" 10.96.0.7 "$output"
  assert_eq "it selects the proxy Service of openstack-gw" "$GATEWAY_LOOKUP" "$(stub_calls kubectl)"
}

@test "gateway_ip returns 1 and names the Service on an empty answer" {
  stub_on kubectl 'get svc *'
  run_lib "$GATEWAY_LIB" gateway_ip
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the missing Service on stderr" \
    "FAIL: no proxy Service of openstack-gw in envoy-gateway-system" "$stderr"
  assert_eq "it prints no address" "" "$output"
}

# In a command substitution, as the suites call it, errexit is off: without a
# return of its own the function would go on to the FAIL line.
@test "gateway_ip returns 1 without a FAIL line when kubectl exits 1" {
  stub_on kubectl 'get svc *' --rc 1 --err 'the stub refuses the read'
  run_lib "$GATEWAY_LIB" 'ip="$(gateway_ip)"; echo "went on with [$ip]"'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "stderr holds the error of kubectl alone" "the stub refuses the read" "$stderr"
  assert_eq "the caller does not go on" "" "$output"
}

# --- (b) the jsonpath arguments ---
@test "cert_field passes its jsonpath on" {
  stub_on kubectl 'get certificate *' --out-raw '7|True'
  run_lib "$CERT_LIB" \
    "cert_field '{.status.revision}|{.status.conditions[?(@.type==\"Issuing\")].status}'"
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the fields" "7|True" "$output"
  assert_eq "it reads them from the listener's Certificate" \
    'get certificate keystone-nip-io-tls -n openstack -o jsonpath={.status.revision}|{.status.conditions[?(@.type=="Issuing")].status}' \
    "$(stub_calls kubectl)"
}

@test "baseline passes its key on as a jsonpath" {
  stub_on kubectl 'get configmap *' --out-raw 6
  run_lib "$CERT_LIB" 'baseline revision'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the stored value" 6 "$output"
  assert_eq "it reads the key from the state ConfigMap" \
    'get configmap cert-manager-outage-state -n openstack -o jsonpath={.data.revision}' \
    "$(stub_calls kubectl)"
}

# --- (c) secret_leaf ---
@test "secret_leaf prints the SHA-256 of the DER leaf in the Secret" {
  # The body of a PEM certificate is its DER encoding in base64.
  local der_hash
  der_hash="$(sed '/^-----/d' "$PEM" | base64 -d | sha256sum | cut -d' ' -f1)"
  stub_on kubectl 'get secret *' --out-raw "$(base64 <"$PEM" | tr -d '\n')"
  run_lib "$CERT_LIB" secret_leaf
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the hash alone" "$der_hash" "$output"
  assert_eq "it reads the certificate from the Secret of the Certificate" \
    'get secret keystone-nip-io-tls -n openstack -o jsonpath={.data.tls\.crt}' \
    "$(stub_calls kubectl)"
}

@test "secret_leaf fails on an empty answer" {
  stub_on kubectl 'get secret *'
  run_lib "$CERT_LIB" 'leaf="$(secret_leaf)"; echo "went on with [$leaf]"'
  assert_nonzero_exit "it fails" "$status"
  assert_eq "the caller does not go on with the hash of nothing" "" "$output"
  assert_contains "it read the Secret" "$(stub_calls kubectl)" "get secret keystone-nip-io-tls -n openstack"
}

# --- (d) the Service lookup ---
@test "served_leaf skips the Service lookup when GW_IP is set" {
  answer_exec chaos-wl-cert-manager-outage 'SERVED 0a1b'
  run_lib "$CERT_LIB" 'GW_IP=10.96.0.9; served_leaf'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the hash of the served leaf" 0a1b "$output"
  assert_eq "it probes the address of GW_IP with the Keystone hostname" \
    "10.96.0.9 keystone.127-0-0-1.nip.io" "$(cat "$STUB_DIR/state/target")"
  assert_eq "it looks up no Service" "" "$(stub_calls_matching '^kubectl get ')"
}

@test "served_leaf asks gateway_ip without GW_IP" {
  answer_exec chaos-wl-cert-manager-outage 'SERVED 0a1b'
  run_lib "$CERT_LIB" served_leaf
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the hash of the served leaf" 0a1b "$output"
  assert_eq "it probes the first ClusterIP with the Keystone hostname" \
    "10.96.0.7 keystone.127-0-0-1.nip.io" "$(cat "$STUB_DIR/state/target")"
  assert_eq "it looks the Service up once" "kubectl $GATEWAY_LOOKUP" "$(stub_calls_matching '^kubectl get ')"
}

@test "late_status skips the Service lookup when GW_IP is set" {
  answer_exec chaos-wl-envoy-gateway-outage 404
  run_lib "$ROUTE_LIB" 'GW_IP=10.96.0.9; late_status'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the HTTP status" 404 "$output"
  assert_eq "it probes the address of GW_IP with the hostname of the late route" \
    "10.96.0.9 placement.127-0-0-1.nip.io" "$(cat "$STUB_DIR/state/target")"
  assert_eq "it looks up no Service" "" "$(stub_calls_matching '^kubectl get ')"
}

@test "late_status asks gateway_ip without GW_IP" {
  answer_exec chaos-wl-envoy-gateway-outage 404
  run_lib "$ROUTE_LIB" late_status
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the HTTP status" 404 "$output"
  assert_eq "it probes the first ClusterIP with the hostname of the late route" \
    "10.96.0.7 placement.127-0-0-1.nip.io" "$(cat "$STUB_DIR/state/target")"
  assert_eq "it looks the Service up once" "kubectl $GATEWAY_LOOKUP" "$(stub_calls_matching '^kubectl get ')"
}

# --- (e) route_accepted ---
@test "route_accepted prints the status of the Accepted condition" {
  stub_on kubectl 'get httproute *' --out-raw True
  run_lib "$ROUTE_LIB" route_accepted
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the status" True "$output"
  assert_eq "it reads the condition of the late route" \
    'get httproute chaos-eg-late -n openstack -o jsonpath={.status.parents[*].conditions[?(@.type=="Accepted")].status}' \
    "$(stub_calls kubectl)"
}

@test "route_accepted prints nothing while no controller has written the condition" {
  stub_on kubectl 'get httproute *'
  run_lib "$ROUTE_LIB" route_accepted
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints nothing" "" "$output"
  assert_contains "it read the late route" "$(stub_calls kubectl)" "get httproute chaos-eg-late -n openstack"
}

@test "route_accepted returns 1 when kubectl does" {
  stub_on kubectl 'get httproute *' --rc 1 --err 'the stub refuses the read'
  run_lib "$ROUTE_LIB" route_accepted
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it passes the error of kubectl on" "the stub refuses the read" "$stderr"
  assert_eq "it prints no status" "" "$output"
}

# --- (f) a failed exec ---
@test "a failed exec leaves served_leaf empty with exit 0 inside a command substitution" {
  stub_on kubectl 'exec *' --rc 1 --err 'the stub refuses the exec'
  run_lib "$CERT_LIB" 'GW_IP=10.96.0.9; served="$(served_leaf)"; echo "exit $?, served [$served]"'
  assert_eq "the caller goes on" 0 "$status"
  assert_eq "it reads an empty leaf and exit 0" "exit 0, served []" "$output"
  assert_eq "the exec failed" "the stub refuses the exec" "$stderr"
}

@test "a failed exec fails late_status" {
  stub_on kubectl 'exec *' --rc 1 --err 'the stub refuses the exec'
  run_lib "$ROUTE_LIB" 'GW_IP=10.96.0.9; code="$(late_status)"; echo "went on with [$code]"'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it passes the error of the exec on" "the stub refuses the exec" "$stderr"
  assert_eq "the caller does not go on" "" "$output"
}
