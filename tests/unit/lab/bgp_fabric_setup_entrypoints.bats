#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/lab/bgp-fabric/<node>/setup.sh, the entrypoint of each of the
# five nodes of the BGP fabric lab. It waits for the links of the node,
# configures the node with ip, and starts FRR. node_links and node_ip_calls
# below are the table of what each node waits for and calls, and every case
# runs once per node:
#   - the ip calls and their order, and the start of FRR
#   - the wait for a link that appears late
#   - the error for a link that never appears
#   - an ip call that fails
#
# Each test runs a copy of setup.sh with sh, the shell its first line names.
# The copy has /sys/class/net/ moved to a directory of the test, where a file
# stands for a link, and /sbin/tini replaced by a fake. ip is a fake too. The
# fake of sleep is a function at the start of the copy that writes to the same
# call log: a link that never appears takes 599 sleeps, and that many
# processes need about 1 s. The kernel side of the ip calls is not covered.
#
# Usage: bin/bats tests/unit/lab/bgp_fabric_setup_entrypoints.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LAB="tests/lab/bgp-fabric"
NODES="node1 leaf1 leaf2 leaf3 spine1"

# node_links <node>: print the links setup.sh waits for, in its order.
node_links() {
  case "$1" in
    node1 | leaf1 | leaf2) echo eth1 eth2 ;;
    leaf3) echo eth1 ;;
    spine1) echo eth1 eth2 eth3 ;;
  esac
}

# node_ip_calls <node>: print the ip calls of setup.sh, in its order.
node_ip_calls() {
  case "$1" in
    node1)
      cat <<'EOF'
ip link add fabric type vrf table 100
ip link set fabric up
ip link set eth1 master fabric
ip link set eth2 master fabric
ip addr add 192.0.2.1/32 dev fabric
ip addr add 2001:db8::1/128 dev fabric
ip addr add 203.0.113.1/24 dev fabric
EOF
      ;;
    leaf1)
      leaf_ip_calls 192.0.2.129 02:cc:00:00:01:01
      echo "ip link set eth1 master cobaltcore"
      echo "ip addr add 192.0.2.224/31 dev eth2"
      ;;
    leaf2)
      leaf_ip_calls 192.0.2.130 02:cc:00:00:02:01
      echo "ip link set eth1 master cobaltcore"
      echo "ip addr add 192.0.2.226/31 dev eth2"
      ;;
    leaf3)
      leaf_ip_calls 192.0.2.131 02:cc:00:00:03:01
      echo "ip addr add 192.0.2.228/31 dev eth1"
      echo "ip addr add 2001:db8:0:ff::3/128 dev cobaltcore"
      ;;
    spine1)
      cat <<'EOF'
ip addr add 192.0.2.193/32 dev lo
ip addr add 192.0.2.225/31 dev eth1
ip addr add 192.0.2.227/31 dev eth2
ip addr add 192.0.2.229/31 dev eth3
EOF
      ;;
  esac
}

# leaf_ip_calls <loopback> <router MAC>: print the 13 ip calls that every leaf
# starts with.
leaf_ip_calls() {
  cat <<EOF
ip addr add $1/32 dev lo
ip link add cobaltcore type vrf table 20001
ip link set cobaltcore up
ip link add br20001 type bridge
ip link set br20001 master cobaltcore addrgenmode none
ip link set br20001 address $2
ip link add vni20001 type vxlan local $1 dstport 4789 id 20001 nolearning
ip link set vni20001 master br20001 addrgenmode none
ip link set vni20001 type bridge_slave neigh_suppress on learning off
ip link set br20001 mtu 9166
ip link set vni20001 mtu 9166
ip link set vni20001 up
ip link set br20001 up
EOF
}

setup() {
  NET="$BATS_TEST_TMPDIR/net"
  COPY="$BATS_TEST_TMPDIR/setup.sh"
  export NET
  mkdir "$NET"
  stub_on ip '*'
  stub_on tini '*'
}

# make_copy <node>: write the copy of its setup.sh, with sleep in front. The
# third call to sleep creates the link LATE_LINK, and the thousandth ends a
# wait that has lost its limit.
make_copy() {
  cat >"$COPY" <<'EOF'
sleeps=0
sleep() {
  echo "sleep $*" >>"$STUB_DIR/calls.log"
  sleeps=$((sleeps + 1))
  [ "$sleeps" -lt 1000 ] || exit 99
  if [ "$sleeps" -eq 3 ] && [ -n "$LATE_LINK" ]; then : >"$NET/$LATE_LINK"; fi
}
EOF
  sed -e "s#/sys/class/net/#$NET/#g" -e 's#^exec /sbin/tini #exec tini #' \
    "$PROJECT_ROOT/$LAB/$1/setup.sh" >>"$COPY"
}

# run_setup <node> [<missing link> [<late link>]]: run the copy with the links
# of the node in place, without the missing one. The third sleep creates the
# late one.
run_setup() {
  local link
  rm -f "$NET"/*
  for link in $(node_links "$1"); do
    [ "$link" = "${2:-}" ] || : >"$NET/$link"
  done
  stub_calls_clear
  run --separate-stderr with_stubs env LATE_LINK="${3:-}" sh "$COPY"
  mark_executed "$LAB/$1/setup.sh"
}

check_calls() {
  make_copy "$1"
  run_setup "$1"
  assert_eq "setup.sh exits 0" 0 "$status"
  assert_eq "its calls are the $2 ip calls in their order and the start of FRR" \
    "$(node_ip_calls "$1")
tini -- /usr/lib/frr/docker-start" "$(stub_calls)"
  assert_eq "the number of ip calls is $2" "$2" "$(stub_calls ip | wc -l | tr -d ' ')"
}

check_late_link() {
  local link
  make_copy "$1"
  for link in $(node_links "$1"); do
    run_setup "$1" "$link" "$link"
    soft assert_eq "with a late $link setup.sh exits 0" 0 "$status"
    soft assert_eq "it sleeps until $link is there, then makes its ip calls and starts FRR" \
      "sleep 0.1
sleep 0.1
sleep 0.1
$(node_ip_calls "$1")
tini -- /usr/lib/frr/docker-start" "$(stub_calls)"
  done
}

check_missing_link() {
  local link
  make_copy "$1"
  for link in $(node_links "$1"); do
    run_setup "$1" "$link"
    soft assert_eq "without $link setup.sh exits 1" 1 "$status"
    soft assert_eq "stderr names $link" "setup.sh: $link did not appear within 60 s" "$stderr"
    soft assert_eq "its 599 sleep calls are its only calls" "599 sleep 0.1" \
      "$(stub_calls | uniq -c | awk '{ print $1, $2, $3 }')"
  done
}

check_failed_ip() {
  make_copy "$1"
  stub_on ip '*' --rc 2 --err 'RTNETLINK answers: Operation not permitted'
  run_setup "$1"
  assert_eq "setup.sh exits with the status of ip" 2 "$status"
  assert_eq "the error of ip reaches stderr" 'RTNETLINK answers: Operation not permitted' "$stderr"
  assert_eq "the first ip call is its only call" \
    "$(node_ip_calls "$1" | sed -n 1p)" "$(stub_calls)"
}

for entry in 'node1 7' 'leaf1 15' 'leaf2 15' 'leaf3 15' 'spine1 4'; do
  bats_test_function --description "${entry% *} makes its ${entry#* } ip calls in order and starts FRR under tini" -- \
    check_calls "${entry% *}" "${entry#* }"
done
for node in $NODES; do
  bats_test_function --description "$node waits for a link that appears late" -- \
    check_late_link "$node"
done
for node in $NODES; do
  bats_test_function --description "$node gives up on a link that never appears" -- \
    check_missing_link "$node"
done
for node in $NODES; do
  bats_test_function --description "$node stops at an ip call that fails" -- \
    check_failed_ip "$node"
done
