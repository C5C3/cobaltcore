#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the three scripts of the suite
# tests/e2e-ovn-overlay/neutron-bgp-floating-ip/ (#1364):
#   1. peer.sh starts a fabric peer: the uplink in the node's namespace,
#      after it removed one an earlier peer left there, the loopback,
#      forwarding without reverse-path filtering, and the peer link.
#      The peer with PEER_LINK_TO finds the other peer's process in a proc
#      tree and creates the pair into its namespace; the other waits for the
#      link. Both give up after 90 tries, and a missing variable stops the
#      script before any call.
#   2. netns.sh binds a port into a namespace in order, tolerates what an
#      earlier bind left, unbinds without failing on a missing namespace,
#      reads the InEchos counter, and refuses a wrong call with its usage.
#   3. client.sh, against a stub kubectl: wait_announced wants one path with
#      the node's ASN on both peers, peer_ping and netns_ping want every ping
#      answered in either summary wording, answered_in wants the namespace
#      to count the pings, bgp_rows and peer_host_routes read what they name,
#      node_key strips the quotes, and tempest_verdict wants every test
#      passed and none skipped.
#
# peer.sh runs as a copy with sh, as its Pod runs it, with /config/,
# /etc/frr/, /proc/ and /sbin/tini moved below the directory of the test.
# nsenter, ip, sysctl, sleep and tini are fakes. netns.sh runs with bash and
# fakes for ip and ovs-vsctl. The kernel side is not covered.
#
# Usage: bin/bats tests/unit/lab/neutron_bgp_suite_scripts.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="tests/e2e-ovn-overlay/neutron-bgp-floating-ip"
FABRIC="tests/e2e-bgp-fabric/frr-k8s-fabric-peering"

setup() {
  CONFIG="$BATS_TEST_TMPDIR/config"
  FRR="$BATS_TEST_TMPDIR/etc/frr"
  PROC="$BATS_TEST_TMPDIR/proc"
  mkdir -p "$CONFIG" "$FRR" "$PROC/45" "$PROC/123"
  cp "$PROJECT_ROOT/$FABRIC/peer-frr.conf" "$PROJECT_ROOT/$FABRIC/daemons" "$CONFIG/"
  # The peer's own process, then a process of the other peer.
  printf 'HOME=/root\0PEER_NAME=fabric-peer-1\0' >"$PROC/45/environ"
  printf 'HOME=/root\0PEER_NAME=fabric-peer-2\0' >"$PROC/123/environ"
  export UPLINK=fab1 PEER_NAME=fabric-peer-1 ROUTER_ID=192.0.2.129 PEER_LINK_TO=fabric-peer-2
  export PEER_LINK_ADDRESS=192.0.2.250/31 PEER_LINK_GATEWAY=192.0.2.251 PEER_ROUTER_ID=192.0.2.130
  stub_on nsenter '*'
  # The node carries no uplink of an earlier peer.
  stub_on nsenter '-t 1 -n -- ip link show fab1' --rc 1
  stub_on ip '*'
  stub_on sysctl '*'
  stub_on sleep '*'
  stub_on tini '*'
}

# run_peer: run the copy of peer.sh.
run_peer() {
  sed -e "s#/config/#$CONFIG/#g" -e "s#/etc/frr/#$FRR/#g" -e "s#/proc/#$PROC/#g" \
    -e "s#/sbin/tini#$STUB_DIR/bin/tini#g" \
    "$PROJECT_ROOT/$SUITE/peer.sh" >"$BATS_TEST_TMPDIR/peer.sh"
  run --separate-stderr with_stubs sh "$BATS_TEST_TMPDIR/peer.sh"
  mark_executed "$SUITE/peer.sh"
}

# calls_without_pid: the call log without the process ID that ends the
# uplink call, which only the script knows.
calls_without_pid() {
  stub_calls | sed 's/^\(nsenter .* netns\) [0-9][0-9]*$/\1/'
}

PEER_START="nsenter -t 1 -n -- ip link show fab1
nsenter -t 1 -n -- ip link add fab1 mtu 9000 type veth peer name eth1 mtu 9000 netns
ip link set eth1 up
ip addr add 192.0.2.129/32 dev lo
sysctl -qw net.ipv4.ip_forward=1
sysctl -qw net.ipv4.conf.all.rp_filter=0
sysctl -qw net.ipv4.conf.default.rp_filter=0"

@test "the creating peer moves the far end of the link into the other peer's namespace" {
  run_peer
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the calls are in the order of the script" "$PEER_START
ip link add plink type veth peer name plink netns 123
sysctl -qw net.ipv4.conf.plink.rp_filter=0
ip addr add 192.0.2.250/31 dev plink
ip link set plink up
ip route add 192.0.2.130/32 via 192.0.2.251 dev plink
tini -- /usr/lib/frr/docker-start" "$(calls_without_pid)"
  assert_file_matches "frr.conf names the peer" "$FRR/frr.conf" '^hostname fabric-peer-1$'
  assert_file_matches "frr.conf has the router ID of the peer" "$FRR/frr.conf" '^ bgp router-id 192\.0\.2\.129$'
  assert_eq "daemons equals its source" "$(cat "$CONFIG/daemons")" "$(cat "$FRR/daemons")"
}

@test "a peer removes the uplink an earlier peer left before it creates its own" {
  stub_on nsenter '-t 1 -n -- ip link show fab1'
  run_peer
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the uplink is looked up, removed and created, in that order" \
    "nsenter -t 1 -n -- ip link show fab1
nsenter -t 1 -n -- ip link del fab1
nsenter -t 1 -n -- ip link add fab1 mtu 9000 type veth peer name eth1 mtu 9000 netns" \
    "$(calls_without_pid | grep '^nsenter ')"
}

@test "a peer stops when the uplink an earlier peer left cannot be removed" {
  stub_on nsenter '-t 1 -n -- ip link show fab1'
  stub_on nsenter '-t 1 -n -- ip link del fab1' --rc 2 --err 'RTNETLINK answers: Operation not supported'
  run_peer
  assert_eq "the script exits with the status of ip" 2 "$status"
  assert_eq "stderr carries the answer of ip" "RTNETLINK answers: Operation not supported" "$stderr"
  assert_not_contains "it creates no uplink" "$(stub_calls)" "link add fab1"
  assert_not_contains "it starts no FRR" "$(stub_calls)" "tini"
}

@test "the creating peer waits for a process of the other peer" {
  rm -r "$PROC/123"
  # The newest rule answers first, so the second sleep brings the other
  # peer's process.
  stub_on sleep '*' --times 1 --exec \
    "mkdir -p $(printf %q "$PROC/77") && printf 'PEER_NAME=fabric-peer-2\0' >$(printf %q "$PROC/77/environ")"
  stub_on sleep '*' --times 1
  run_peer
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "it creates the link into the process found last" "$(stub_calls ip)" \
    "link add plink type veth peer name plink netns 77"
}

@test "the creating peer gives up after 90 tries without the other peer" {
  rm -r "$PROC/123"
  run_peer
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "stderr says why" "ERROR: no process of fabric-peer-2 after 180 s" "$stderr"
  assert_eq "it slept 89 times" 89 "$(stub_calls sleep | grep -c '^2$')"
  assert_not_contains "it creates no link" "$(stub_calls)" "plink"
  assert_not_contains "it starts no FRR" "$(stub_calls)" "tini"
}

@test "the other peer waits for the link in its own namespace and configures its end" {
  unset PEER_LINK_TO
  export ROUTER_ID=192.0.2.130 PEER_NAME=fabric-peer-2 PEER_LINK_ADDRESS=192.0.2.251/31
  export PEER_LINK_GATEWAY=192.0.2.250 PEER_ROUTER_ID=192.0.2.129
  stub_on ip 'link show plink' --rc 1 --times 2
  run_peer
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it slept twice" "2
2" "$(stub_calls sleep)"
  assert_not_contains "it creates no pair" "$(stub_calls ip)" "link add plink"
  assert_contains "it configures its end" "$(stub_calls ip)" "addr add 192.0.2.251/31 dev plink
link set plink up
route add 192.0.2.129/32 via 192.0.2.250 dev plink"
}

@test "the other peer gives up when the link does not appear" {
  unset PEER_LINK_TO
  stub_on ip 'link show plink' --rc 1
  run_peer
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "stderr says why" "ERROR: the peer link did not appear within 180 s" "$stderr"
  assert_not_contains "it starts no FRR" "$(stub_calls)" "tini"
}

# check_unset_variable <variable>
check_unset_variable() {
  unset "$1"
  run_peer
  assert_nonzero_exit "with $1 unset the script fails" "$status"
  assert_contains "stderr names the variable" "$stderr" "$1:"
  assert_eq "it makes no call" "" "$(stub_calls)"
}

for variable in UPLINK PEER_NAME ROUTER_ID PEER_LINK_ADDRESS PEER_LINK_GATEWAY PEER_ROUTER_ID; do
  bats_test_function --description "peer.sh fails without $variable before any call" -- \
    check_unset_variable "$variable"
done

# ── netns.sh ──────────────────────────────────────────────────────────────

# run_netns <argument...>
run_netns() {
  run --separate-stderr with_stubs bash "$PROJECT_ROOT/$SUITE/netns.sh" "$@"
}

@test "netns.sh bind plugs the port into the namespace in order" {
  stub_on ovs-vsctl '*'
  stub_on ip 'netns exec bgp-e2e-ns ip link show bgp-vm0' --rc 1
  run_netns bind bgp-e2e-ns bgp-vm0 4f0c0000-0000-4000-8000-000000000001 fa:16:3e:00:00:01 10.120.0.5/24 10.120.0.1 1442
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the calls are in the order of the script" \
    "ovs-vsctl --may-exist add-port br-int bgp-vm0 -- set Interface bgp-vm0 type=internal external_ids:iface-id=4f0c0000-0000-4000-8000-000000000001
ip netns add bgp-e2e-ns
ip netns exec bgp-e2e-ns ip link show bgp-vm0
ip link set bgp-vm0 netns bgp-e2e-ns
ip netns exec bgp-e2e-ns ip link set lo up
ip netns exec bgp-e2e-ns ip link set bgp-vm0 address fa:16:3e:00:00:01 mtu 1442
ip netns exec bgp-e2e-ns ip addr replace 10.120.0.5/24 dev bgp-vm0
ip netns exec bgp-e2e-ns ip link set bgp-vm0 up
ip netns exec bgp-e2e-ns ip route replace default via 10.120.0.1 dev bgp-vm0
ip netns exec bgp-e2e-ns ip addr show dev bgp-vm0" "$(stub_calls)"
}

@test "netns.sh bind leaves a port already in the namespace where it is" {
  stub_on ovs-vsctl '*'
  run_netns bind bgp-e2e-ns bgp-vm0 id fa:16:3e:00:00:01 10.120.0.5/24 10.120.0.1 1442
  assert_eq "the script exits 0" 0 "$status"
  assert_not_contains "it moves no port" "$(stub_calls ip)" "link set bgp-vm0 netns"
}

@test "netns.sh bind stops at the first failed call" {
  stub_on ovs-vsctl '*' --rc 1 --err 'ovs-vsctl: unix:/run/openvswitch/db.sock: database connection failed'
  run_netns bind bgp-e2e-ns bgp-vm0 id fa:16:3e:00:00:01 10.120.0.5/24 10.120.0.1 1442
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it makes no ip call" "" "$(stub_calls ip)"
}

@test "netns.sh unbind removes the namespace and the port and tolerates a missing namespace" {
  stub_on ovs-vsctl '*'
  stub_on ip 'netns del *' --rc 1 --err 'Cannot remove namespace file'
  run_netns unbind bgp-e2e-ns bgp-vm0
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it calls both" "ip netns del bgp-e2e-ns
ovs-vsctl --if-exists del-port br-int bgp-vm0" "$(stub_calls)"
}

@test "netns.sh echos prints the InEchos counter of the namespace" {
  stub_on ip 'netns exec bgp-e2e-ns cat /proc/net/snmp' --out 'Ip: Forwarding DefaultTTL
Ip: 2 64
Icmp: InMsgs InErrors InCsumErrors InDestUnreachs InTimeExcds InParmProbs InSrcQuenchs InRedirects InEchos InEchoReps
Icmp: 17 0 0 2 0 0 0 0 12 3
IcmpMsg: InType0 OutType0'
  run_netns echos bgp-e2e-ns
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it prints the counter" 12 "$output"
}

@test "netns.sh echos fails without an Icmp line" {
  stub_on ip 'netns exec bgp-e2e-ns cat /proc/net/snmp' --out 'Ip: Forwarding
Ip: 2'
  run_netns echos bgp-e2e-ns
  assert_nonzero_exit "the script fails" "$status"
  assert_eq "it prints nothing" "" "$output"
}

@test "netns.sh refuses a wrong call with its usage" {
  local call
  for call in "" "attach x" "bind only-three args here" "unbind one" "echos"; do
    # shellcheck disable=SC2086 # one argument per word
    run_netns $call
    assert_eq "'${call}' exits 2" 2 "$status"
    assert_contains "'${call}' prints the usage" "$stderr" "usage: netns.sh bind"
  done
  assert_eq "no call reaches a command" "" "$(stub_calls)"
}

# ── client.sh ─────────────────────────────────────────────────────────────

# run_client <shell code>: source client.sh and run the code.
run_client() {
  run --separate-stderr with_stubs bash -c "NAMESPACE=openstack; . $(printf %q "$PROJECT_ROOT/$SUITE/client.sh"); $1"
  mark_executed "$SUITE/client.sh"
}

ANNOUNCED='{"prefix":"198.51.100.20/32","paths":[{"aspath":{"string":"4200000001"}}]}'

@test "wait_announced passes once both peers hold the /32 on one path with the node's ASN" {
  require_tool jq
  stub_on kubectl 'exec -n openstack fabric-peer-* -c frr -- vtysh -c show bgp ipv4 unicast 198.51.100.20/32 json' \
    --out "$ANNOUNCED"
  stub_on kubectl 'exec -n openstack fabric-peer-2 -c frr -- vtysh -c show bgp ipv4 unicast 198.51.100.20/32 json' \
    --out '{}' --times 2
  run_client 'wait_announced 60 198.51.100.20'
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it says so per peer" "OK: fabric-peer-1 holds 198.51.100.20/32 with AS path 4200000001
OK: fabric-peer-2 holds 198.51.100.20/32 with AS path 4200000001" "$output"
  assert_eq "it polled fabric-peer-2 until the route came" 2 "$(stub_calls sleep | grep -c '^2$')"
}

@test "wait_announced fails on a second path and on a foreign AS path" {
  require_tool jq
  stub_on kubectl 'exec -n openstack fabric-peer-1 *' \
    --out '{"paths":[{"aspath":{"string":"4200000001"}},{"aspath":{"string":"4200000001"}}]}'
  run_client 'wait_announced 0 198.51.100.20'
  assert_eq "two paths fail" 1 "$status"
  assert_eq "it names the paths" \
    'ERROR: fabric-peer-1 does not hold 198.51.100.20/32 on one path with AS path 4200000001 (paths, AS path: [2,"4200000001"])' "$output"

  stub_on kubectl 'exec -n openstack fabric-peer-1 *' --out '{"paths":[{"aspath":{"string":"65000 4200000001"}}]}'
  run_client 'wait_announced 0 198.51.100.20'
  assert_eq "a foreign AS path fails" 1 "$status"
  assert_contains "it names the AS path" "$output" '[1,"65000 4200000001"]'
}

@test "peer_ping wants five of five answered in either summary wording" {
  stub_on kubectl 'exec -n openstack fabric-peer-1 -c frr -- sh -c * ping 198.51.100.20' \
    --out '5 packets transmitted, 5 packets received, 0% packet loss'
  stub_on kubectl 'exec -n openstack fabric-peer-2 -c frr -- sh -c * ping 198.51.100.20' \
    --out '5 packets transmitted, 5 received, 0% packet loss, time 4005ms'
  run_client 'peer_ping fabric-peer-1 198.51.100.20 && peer_ping fabric-peer-2 198.51.100.20'
  assert_eq "both pass" 0 "$status"

  stub_on kubectl 'exec -n openstack fabric-peer-1 -c frr -- sh -c * ping 198.51.100.20' --rc 1 \
    --out '5 packets transmitted, 4 packets received, 20% packet loss'
  run_client 'peer_ping fabric-peer-1 198.51.100.20'
  assert_eq "four of five fail" 1 "$status"
  assert_contains "it says so" "$output" "ERROR: fabric-peer-1 to 198.51.100.20: not 5 of 5 pings answered"
}

@test "answered_in wants the namespace to count each peer's five pings" {
  stub_on kubectl 'exec -n openstack fabric-peer-* -c frr -- sh -c *' \
    --out '5 packets transmitted, 5 packets received, 0% packet loss'
  # The newest rule answers first: 2 and 7 around the pings of fabric-peer-1,
  # 7 and 12 around those of fabric-peer-2.
  stub_on kubectl 'exec -n openstack fabric-probe -- bash /config/netns.sh echos bgp-vm' --out 12
  stub_on kubectl 'exec -n openstack fabric-probe -- bash /config/netns.sh echos bgp-vm' --out 7 --times 2
  stub_on kubectl 'exec -n openstack fabric-probe -- bash /config/netns.sh echos bgp-vm' --out 2 --times 1
  run_client 'answered_in bgp-vm 198.51.100.20'
  assert_eq "five echoes per peer pass" 0 "$status"
  assert_contains "it says so for fabric-peer-2" "$output" "OK: bgp-vm answered the pings of fabric-peer-2 to 198.51.100.20"

  stub_on kubectl 'exec -n openstack fabric-probe -- bash /config/netns.sh echos bgp-vm' --out 3
  run_client 'answered_in bgp-vm 198.51.100.20'
  assert_eq "no echo in the namespace fails" 1 "$status"
  assert_contains "it names the count" "$output" "ERROR: bgp-vm counted 0 echo requests for the 5 pings of fabric-peer-1 to 198.51.100.20"
}

@test "netns_ping wants three of three answered" {
  stub_on kubectl 'exec -n openstack fabric-probe -- ip netns exec bgp-vm ping -c 3 -W 2 192.0.2.129' \
    --out '3 packets transmitted, 3 received, 0% packet loss, time 2003ms'
  stub_on kubectl 'exec -n openstack fabric-probe -- ip netns exec bgp-vm ping -c 3 -W 2 192.0.2.130' --rc 1 \
    --out '3 packets transmitted, 0 received, 100% packet loss, time 2003ms'
  run_client 'netns_ping bgp-vm 192.0.2.129'
  assert_eq "three of three pass" 0 "$status"
  run_client 'netns_ping bgp-vm 192.0.2.130'
  assert_eq "none of three fail" 1 "$status"
  assert_contains "it says so" "$output" "ERROR: bgp-vm to 192.0.2.130: not 3 of 3 pings answered"
}

@test "bgp_rows names the bgp-* rows with their table and fails on a failed read" {
  stub_on kubectl 'exec -n openstack neutron-bgp-ovn-client -- bash -c * nbctl --bare --columns=name list *' --out ''
  stub_on kubectl 'exec -n openstack neutron-bgp-ovn-client -- bash -c * nbctl --bare --columns=name list Logical_Router' \
    --out 'bgp-lr-main

neutron-4f0c0000-0000-4000-8000-000000000002

bgp-lr-0a1b'
  stub_on kubectl 'exec -n openstack neutron-bgp-ovn-client -- bash -c * nbctl --bare --columns=name list HA_Chassis_Group' \
    --out 'bgp-hcg-0a1b'
  run_client 'bgp_rows'
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it prints the bgp-* rows only" "Logical_Router bgp-lr-main
Logical_Router bgp-lr-0a1b
HA_Chassis_Group bgp-hcg-0a1b" "$output"

  stub_on kubectl 'exec -n openstack neutron-bgp-ovn-client -- bash -c * nbctl --bare --columns=name list Logical_Switch' \
    --rc 1 --err 'ovn-nbctl: ssl:10.96.0.10:6641: database connection failed'
  run_client 'bgp_rows'
  assert_eq "a failed read fails" 1 "$status"
}

@test "peer_host_routes prints the sorted /32 prefixes of the peer" {
  require_tool jq
  stub_on kubectl 'exec -n openstack fabric-peer-1 -c frr -- vtysh -c show bgp ipv4 unicast json' \
    --out '{"routes":{"198.51.100.20/32":[],"0.0.0.0/0":[],"192.0.2.1/32":[],"198.18.0.0/15":[]}}'
  run_client 'peer_host_routes fabric-peer-1'
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it prints the /32 prefixes" '["192.0.2.1/32","198.51.100.20/32"]' "$output"
}

@test "node_key strips the quotes and prints nothing for an absent key" {
  stub_on kubectl 'exec -n openstack fabric-probe -- ovs-vsctl --if-exists get open . external_ids:neutron-bgp-peer-bridges' \
    --out '"br-fab1,br-fab2"'
  stub_on kubectl 'exec -n openstack fabric-probe -- ovs-vsctl --if-exists get open . external_ids:neutron-bgp-interconnect-bridge' \
    --out ''
  run_client 'echo "[$(node_key neutron-bgp-peer-bridges)] [$(node_key neutron-bgp-interconnect-bridge)]"'
  assert_eq "it prints both" "[br-fab1,br-fab2] []" "$output"
}

# junit <path> <testcase...>
junit() {
  local path="$1"
  shift
  {
    echo '<testsuite errors="0" failures="0" name="" tests="2" time="1.0">'
    printf '%s\n' "$@"
    echo '</testsuite>'
  } >"$path"
}

@test "tempest_verdict wants every test passed and none skipped" {
  require_tool python3
  local ids default negative
  ids="neutron_tempest_plugin.api.test_ovn_bgp.SubnetOVNBGPTest.test_leak_routes_default_false neutron_tempest_plugin.api.test_ovn_bgp_negative.SubnetOVNBGPNegativeTest.test_non_admin_update_leak_routes"
  default='<testcase classname="neutron_tempest_plugin.api.test_ovn_bgp.SubnetOVNBGPTest" name="test_leak_routes_default_false[id-1]" time="1.0" />'
  negative='<testcase classname="neutron_tempest_plugin.api.test_ovn_bgp_negative.SubnetOVNBGPNegativeTest" name="test_non_admin_update_leak_routes[id-2,negative]" time="1.0" />'

  junit "$BATS_TEST_TMPDIR/pass.xml" "$default" "$negative"
  run_client "tempest_verdict '$BATS_TEST_TMPDIR/pass.xml' $ids"
  assert_eq "two passed tests pass" 0 "$status"
  assert_eq "it says so" "OK: Tempest passed all 2 tests, none skipped" "$output"

  junit "$BATS_TEST_TMPDIR/skip.xml" "$default" \
    '<testcase classname="neutron_tempest_plugin.api.test_ovn_bgp_negative.SubnetOVNBGPNegativeTest" name="test_non_admin_update_leak_routes[id-2]" time="0.0"><skipped>ovn-bgp extension not enabled.</skipped></testcase>'
  run_client "tempest_verdict '$BATS_TEST_TMPDIR/skip.xml' $ids"
  assert_eq "a skipped test fails" 1 "$status"
  assert_eq "it names the test and the reason" \
    "FAIL: Tempest skipped neutron_tempest_plugin.api.test_ovn_bgp_negative.SubnetOVNBGPNegativeTest.test_non_admin_update_leak_routes: ovn-bgp extension not enabled." "$output"

  junit "$BATS_TEST_TMPDIR/class.xml" "$negative" \
    '<testcase classname="" name="setUpClass (neutron_tempest_plugin.api.test_ovn_bgp.SubnetOVNBGPTest)" time="0.0"><skipped>The public_network_id option must be specified.</skipped></testcase>'
  run_client "tempest_verdict '$BATS_TEST_TMPDIR/class.xml' $ids"
  assert_eq "a class skipped in its fixture fails" 1 "$status"
  assert_contains "it names the test" "$output" "FAIL: Tempest skipped neutron_tempest_plugin.api.test_ovn_bgp.SubnetOVNBGPTest.test_leak_routes_default_false"

  junit "$BATS_TEST_TMPDIR/fail.xml" "$default" \
    '<testcase classname="neutron_tempest_plugin.api.test_ovn_bgp_negative.SubnetOVNBGPNegativeTest" name="test_non_admin_update_leak_routes[id-2]" time="1.0"><failure message="400 Bad Request">tb</failure></testcase>'
  run_client "tempest_verdict '$BATS_TEST_TMPDIR/fail.xml' $ids"
  assert_eq "a failed test fails" 1 "$status"
  assert_contains "it names the failure" "$output" "FAIL: Tempest failed neutron_tempest_plugin.api.test_ovn_bgp_negative.SubnetOVNBGPNegativeTest.test_non_admin_update_leak_routes: 400 Bad Request"

  junit "$BATS_TEST_TMPDIR/missing.xml" "$default"
  run_client "tempest_verdict '$BATS_TEST_TMPDIR/missing.xml' $ids"
  assert_eq "a missing test fails" 1 "$status"
  assert_contains "it names the test" "$output" "has no testcase neutron_tempest_plugin.api.test_ovn_bgp_negative.SubnetOVNBGPNegativeTest.test_non_admin_update_leak_routes"
}

@test "sourcing client.sh calls nothing" {
  stub_on kubectl '*'
  run_client 'true'
  assert_eq "it exits 0" 0 "$status"
  assert_eq "no command ran" "" "$(stub_calls)"
}
