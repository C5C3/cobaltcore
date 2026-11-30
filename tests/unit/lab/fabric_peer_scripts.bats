#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the two peer.sh scripts that start a fabric peer, the stand-in for a
# leaf switch, in a Pod:
#   - the fabric peer, tests/e2e-bgp-fabric/frr-k8s-fabric-peering/peer.sh
#   - the overlay peer, tests/e2e-ovn-overlay/fabric-advertised-route/peer.sh,
#     which leaves the node end of the uplink to the OVNChassis
#
# Each test runs a copy of the script with sh, as its Pod does. The copy has
# /config/, /etc/frr/ and /sbin/tini moved below the directory of the test.
# /config/ holds the peer-frr.conf and the daemons file that both suites
# mount. nsenter, ip, sysctl and tini are fakes, so the call log shows what
# the script does on the node (nsenter), in its Pod (ip, sysctl) and in the
# end (tini). tini also saves its process ID, which is the one of the script
# that execs it. The kernel side, the veth pair and the VRF, is not covered.
#
# Usage: bin/bats tests/unit/lab/fabric_peer_scripts.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

FABRIC="tests/e2e-bgp-fabric/frr-k8s-fabric-peering"
OVERLAY="tests/e2e-ovn-overlay/fabric-advertised-route"
# The call that creates the veth pair, without the process ID at its end. The
# end eth1 of the pair goes into the network namespace of that process.
VETH="nsenter -t 1 -n -- ip link add fab1 mtu 9000 type veth peer name eth1 mtu 9000 netns"

setup() {
  CONFIG="$BATS_TEST_TMPDIR/config"
  FRR="$BATS_TEST_TMPDIR/etc/frr"
  mkdir -p "$CONFIG" "$FRR"
  cp "$PROJECT_ROOT/$FABRIC/peer-frr.conf" "$PROJECT_ROOT/$FABRIC/daemons" "$CONFIG/"
  export UPLINK=fab1 PEER_NAME=fabric-peer-1 ROUTER_ID=192.0.2.129
  stub_on nsenter '*'
  stub_on ip '*'
  # A sysctl call in the Pod, outside nsenter, reaches the call log only
  # through a fake.
  stub_on sysctl '*'
  stub_on tini '*' --exec 'echo "$$" >"$STUB_DIR/state/tini-pid"'
}

# run_peer <suite directory>: run the copy of its peer.sh.
run_peer() {
  sed -e "s#/config/#$CONFIG/#g" -e "s#/etc/frr/#$FRR/#g" -e "s#/sbin/tini#$STUB_DIR/bin/tini#g" \
    "$PROJECT_ROOT/$1/peer.sh" >"$BATS_TEST_TMPDIR/peer.sh"
  run --separate-stderr with_stubs sh "$BATS_TEST_TMPDIR/peer.sh"
  mark_executed "$1/peer.sh"
}

# calls_without_pid: print the call log without the process ID, which a test
# knows only when the script got as far as tini.
calls_without_pid() {
  stub_calls | sed 's/ netns [0-9][0-9]*$/ netns/'
}

# call_number <call>: print the position of the call in the call log, nothing
# when it is not there.
call_number() {
  stub_calls | grep -nxF -- "$1" | cut -d: -f1
}

@test "the fabric peer makes its four nsenter calls in order, brings eth1 up and starts FRR" {
  run_peer "$FABRIC"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the calls are in the order of the script" \
    "$VETH $(cat "$STUB_DIR/state/tini-pid")
nsenter -t 1 -n -- sysctl -qw net.ipv6.conf.fab1.accept_ra=0
nsenter -t 1 -n -- ip link set fab1 master fabric
nsenter -t 1 -n -- ip link set fab1 up
ip link set eth1 up
tini -- /usr/lib/frr/docker-start" "$(stub_calls)"
}

@test "the overlay peer makes one nsenter call, brings eth1 up and starts FRR" {
  run_peer "$OVERLAY"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the calls are in the order of the script" \
    "$VETH $(cat "$STUB_DIR/state/tini-pid")
ip link set eth1 up
tini -- /usr/lib/frr/docker-start" "$(stub_calls)"
}

@test "the fabric peer sets accept_ra=0 before the uplink comes up" {
  run_peer "$FABRIC"
  assert_eq "the script exits 0" 0 "$status"
  assert_before "accept_ra=0 precedes the uplink coming up" \
    "$(call_number 'nsenter -t 1 -n -- sysctl -qw net.ipv6.conf.fab1.accept_ra=0')" \
    "$(call_number 'nsenter -t 1 -n -- ip link set fab1 up')"
}

@test "the overlay peer neither sets accept_ra nor enslaves the uplink nor brings it up" {
  local calls
  run_peer "$OVERLAY"
  assert_eq "the script exits 0" 0 "$status"
  calls="$(stub_calls)"
  assert_contains "it creates the uplink" "$calls" "ip link add fab1 "
  assert_not_contains "it calls no sysctl" "$calls" "sysctl"
  assert_not_contains "it enslaves nothing" "$calls" "master"
  assert_not_contains "it leaves the uplink down" "$calls" "ip link set fab1"
}

# check_config <suite directory>
check_config() {
  run_peer "$1"
  assert_eq "the script exits 0" 0 "$status"
  assert_file_matches "frr.conf names the peer" "$FRR/frr.conf" '^hostname fabric-peer-1$'
  assert_file_matches "frr.conf has the router ID of the peer" "$FRR/frr.conf" \
    '^ bgp router-id 192\.0\.2\.129$'
  assert_file_not_matches "frr.conf holds no placeholder" "$FRR/frr.conf" '@'
  assert_eq "daemons equals its source" "$(cat "$CONFIG/daemons")" "$(cat "$FRR/daemons")"
}

# check_refused <suite directory> <variable> <state of the variable>
check_refused() {
  run_peer "$1"
  assert_nonzero_exit "with $2 $3 the script fails" "$status"
  assert_contains "with $2 $3 stderr names the variable" "$stderr" "$2:"
  assert_eq "with $2 $3 it makes no nsenter call and no other" "" "$(stub_calls)"
}

# check_unset_variable <suite directory> <variable>: run the peer with the
# variable unset, then empty. set -u alone would stop it before the first call
# when UPLINK is unset, but not when UPLINK is empty.
check_unset_variable() {
  unset "$2"
  check_refused "$1" "$2" unset
  export "$2="
  check_refused "$1" "$2" empty
}

# check_failed_veth <suite directory>
check_failed_veth() {
  stub_on nsenter '-t 1 -n -- ip link add *' --rc 2 --err 'RTNETLINK answers: File exists'
  run_peer "$1"
  assert_eq "the script exits with the status of nsenter" 2 "$status"
  assert_eq "the error of nsenter reaches stderr" 'RTNETLINK answers: File exists' "$stderr"
  assert_eq "the failed call is the only one" "$VETH" "$(calls_without_pid)"
  assert_eq "it writes no file" "" "$(ls "$FRR")"
}

for peer in "fabric $FABRIC" "overlay $OVERLAY"; do
  bats_test_function --description "the ${peer% *} peer writes its name and its router ID to frr.conf and copies daemons" -- \
    check_config "${peer#* }"
done

for peer in "fabric $FABRIC" "overlay $OVERLAY"; do
  for variable in UPLINK PEER_NAME ROUTER_ID; do
    bats_test_function --description "the ${peer% *} peer fails without $variable before any nsenter call" -- \
      check_unset_variable "${peer#* }" "$variable"
  done
done

for peer in "fabric $FABRIC" "overlay $OVERLAY"; do
  bats_test_function --description "a failed veth creation stops the ${peer% *} peer" -- \
    check_failed_veth "${peer#* }"
done

@test "a failed sysctl leaves the uplink of the fabric peer down" {
  stub_on nsenter '-t 1 -n -- sysctl *' --rc 1 --err 'sysctl: permission denied'
  run_peer "$FABRIC"
  assert_eq "the script exits with the status of sysctl" 1 "$status"
  assert_eq "the error of sysctl reaches stderr" 'sysctl: permission denied' "$stderr"
  assert_eq "no call follows the failed one, so the uplink stays down" "$VETH
nsenter -t 1 -n -- sysctl -qw net.ipv6.conf.fab1.accept_ra=0" "$(calls_without_pid)"
}
