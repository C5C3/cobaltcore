# shellcheck shell=bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Runner-side client of the neutron-bgp-floating-ip suite. The steps of
# chainsaw-test.yaml source it and reach the cluster through kubectl exec:
#   - the openstack CLI in the Pod neutron-bgp-client (09-client-pod.yaml)
#   - ovn-nbctl in the Pod neutron-bgp-ovn-client, which mounts the client
#     certificate of the OVNCentral
#   - the node's network namespace through the Pod fabric-probe, which also
#     runs netns.sh
#   - vtysh and ping in the two FRR peers
# NAMESPACE comes from Chainsaw. Every JSON answer is parsed with jq on the
# runner, and tempest_verdict runs python3 there.

BGP_PEERS="fabric-peer-1 fabric-peer-2"
# The ASN of the fabric node row in 04-ovnchassis-cr.yaml.
NODE_ASN=4200000001

# os_cli <argument...>: the openstack CLI as admin of keystone-neutron-bgp.
os_cli() {
  kubectl exec -n "$NAMESPACE" neutron-bgp-client -- openstack "$@"
}

# fip_of <port name>: the floating IP address associated with the port.
fip_of() {
  local id
  id="$(os_cli port show "$1" -f value -c id)"
  os_cli floating ip list --port "$id" -f value -c "Floating IP Address"
}

# in_node <command...>: a command in the node's network namespace.
in_node() {
  kubectl exec -n "$NAMESPACE" fabric-probe -- "$@"
}

# node_key <key>: external_ids:<key> of the node's Open_vSwitch row without
# its quotes, nothing when the key is absent.
node_key() {
  in_node ovs-vsctl --if-exists get open . "external_ids:$1" | tr -d '"'
}

# nbctl <argument...>: ovn-nbctl against the suite's Northbound database.
nbctl() {
  # shellcheck disable=SC2016 # expanded by the shell in the Pod
  kubectl exec -n "$NAMESPACE" neutron-bgp-ovn-client -- bash -c \
    'ovn-nbctl --db="$NB_ADDRESS" -p /certs/tls.key -c /certs/tls.crt -C /certs/ca.crt --timeout=30 "$@"' \
    nbctl "$@"
}

# bgp_rows: one "<table> <name>" line per Northbound row whose name starts
# with bgp-, in the five tables the ovn-bgp service plugin writes. A failed
# read fails the function rather than reading as "no row".
bgp_rows() {
  local table names
  for table in Logical_Router Logical_Router_Port Logical_Switch Logical_Switch_Port HA_Chassis_Group; do
    names="$(nbctl --bare --columns=name list "$table")" || return 1
    grep '^bgp-' <<<"$names" | sed "s/^/${table} /" || true
  done
}

# peer_paths <pod> <prefix>: [number of paths, first AS path] of an IPv4
# prefix in the peer's BGP table.
peer_paths() {
  kubectl exec -n "$NAMESPACE" "$1" -c frr -- \
    vtysh -c "show bgp ipv4 unicast $2 json" 2>/dev/null \
    | jq -c '[((.paths // []) | length), (.paths[0].aspath.string // "")]'
}

# peer_host_routes <pod>: the IPv4 /32 prefixes in the peer's BGP table as a
# sorted JSON array.
peer_host_routes() {
  kubectl exec -n "$NAMESPACE" "$1" -c frr -- \
    vtysh -c "show bgp ipv4 unicast json" 2>/dev/null \
    | jq -c '[(.routes // {}) | keys[] | select(endswith("/32"))] | sort'
}

# wait_announced <seconds> <address...>: both peers hold every address as a
# /32 on one path with the node's ASN as the AS path, within the seconds
# given for all of them.
wait_announced() {
  local deadline=$((SECONDS + $1)) pod addr got
  shift
  for pod in $BGP_PEERS; do
    for addr in "$@"; do
      until got="$(peer_paths "$pod" "$addr/32" || true)" && [ "$got" = "[1,\"${NODE_ASN}\"]" ]; do
        if [ "$SECONDS" -ge "$deadline" ]; then
          echo "ERROR: ${pod} does not hold ${addr}/32 on one path with AS path ${NODE_ASN} (paths, AS path: ${got})"
          return 1
        fi
        sleep 2
      done
      echo "OK: ${pod} holds ${addr}/32 with AS path ${NODE_ASN}"
    done
  done
}

# ping_count <output> <count>: whether ping's summary says every one of count
# echo requests was answered. iputils and busybox word the line differently.
ping_count() {
  grep -Eq "^$2 packets transmitted, $2 (packets )?received" <<<"$1"
}

# peer_ping <pod> <address>: five pings from the peer's loopback, every one
# answered.
peer_ping() {
  local out
  # shellcheck disable=SC2016 # expanded by the shell in the Pod
  out="$(kubectl exec -n "$NAMESPACE" "$1" -c frr -- \
    sh -c 'ping -c 5 -W 2 -I "$ROUTER_ID" "$1"' ping "$2" 2>&1)" || true
  if ! ping_count "$out" 5; then
    echo "ERROR: ${1} to ${2}: not 5 of 5 pings answered"
    echo "$out"
    return 1
  fi
  echo "OK: ${1} to ${2}: 5 of 5 pings answered"
}

# netns_echos <netns>: the echo requests the namespace has received.
netns_echos() {
  in_node bash /config/netns.sh echos "$1"
}

# answered_in <netns> <address>: five pings from each peer to the address are
# all answered, and the namespace counted each peer's five echo requests, so
# the port bound there answered them.
answered_in() {
  local pod before after
  for pod in $BGP_PEERS; do
    before="$(netns_echos "$1")"
    peer_ping "$pod" "$2" || return 1
    after="$(netns_echos "$1")"
    if [ $((after - before)) -lt 5 ]; then
      echo "ERROR: ${1} counted $((after - before)) echo requests for the 5 pings of ${pod} to ${2}"
      return 1
    fi
    echo "OK: ${1} answered the pings of ${pod} to ${2}"
  done
}

# answered_in_within <seconds> <netns> <address>: answered_in, retried until
# it holds or the seconds are up. Prints the output of the last attempt.
answered_in_within() {
  local deadline=$((SECONDS + $1)) out
  until out="$(answered_in "$2" "$3")"; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "$out"
      echo "ERROR: ${3} was not answered in ${2} from both peers within ${1} s"
      return 1
    fi
    sleep 3
  done
  echo "$out"
}

# netns_ping <netns> <address>: three pings from the namespace, every one
# answered.
netns_ping() {
  local out
  out="$(in_node ip netns exec "$1" ping -c 3 -W 2 "$2" 2>&1)" || true
  if ! ping_count "$out" 3; then
    echo "ERROR: ${1} to ${2}: not 3 of 3 pings answered"
    echo "$out"
    return 1
  fi
  echo "OK: ${1} to ${2}: 3 of 3 pings answered"
}

# tempest_verdict <junit xml> <test id...>: every test id passed in the report
# and none was skipped. A class skipped in skip_checks, or one whose fixture
# failed, leaves a setUpClass row in place of its tests, and that row's
# outcome stands for each of them.
tempest_verdict() {
  python3 -I - "$@" <<'PY'
import re
import sys
import xml.etree.ElementTree as ET

path, ids = sys.argv[1], sys.argv[2:]
try:
    cases = list(ET.parse(path).getroot().iter("testcase"))
except (OSError, ET.ParseError) as exc:
    print(f"FAIL: cannot read {path}: {exc}")
    sys.exit(1)


def outcome(case):
    for child in case:
        if child.tag in ("skipped", "skip"):
            return "skipped", (child.text or child.get("message") or "").strip()
        if child.tag in ("failure", "error"):
            return "failed", (child.get("message") or "").strip()
    return "passed", ""


byid, fixtures = {}, {}
for case in cases:
    name, classname = case.get("name", ""), case.get("classname", "")
    if classname:
        byid[classname + "." + re.sub(r"\[[^\]]*\]$", "", name)] = case
    else:
        fixture = re.match(r"^setUpClass \((.+)\)$", name)
        if fixture:
            fixtures[fixture.group(1)] = case

rc = 0
for test in ids:
    case = byid.get(test)
    if case is None:
        case = fixtures.get(test.rsplit(".", 1)[0])
    if case is None:
        print(f"FAIL: {path} has no testcase {test}")
        rc = 1
        continue
    state, message = outcome(case)
    if state != "passed":
        print(f"FAIL: Tempest {state} {test}: {message}")
        rc = 1
if rc == 0:
    print(f"OK: Tempest passed all {len(ids)} tests, none skipped")
sys.exit(rc)
PY
}
