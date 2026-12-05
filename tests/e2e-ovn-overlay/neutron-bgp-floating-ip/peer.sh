#!/bin/sh
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Starts one fabric peer of the neutron-bgp-floating-ip suite, a stand-in for
# one leaf of the node's leaf pair. It is the peer of
# ../fabric-advertised-route/peer.sh, which runs on the same node before it,
# so it first removes an uplink that suite's peer left behind. It has two
# additions, both inside the Pod:
#
#   - ROUTER_ID/32 on lo, the source of the peer's pings. eth1 carries no IPv4
#     address, since the session runs unnumbered over it.
#   - the peer link, a veth pair plink between the two peer Pods with a /31
#     and a host route to the other peer's loopback. It stands in for the
#     deployment VRF a real leaf pair shares: the node spreads its replies
#     over both uplinks, so a reply to fabric-peer-1 may arrive at
#     fabric-peer-2, which forwards it over the link.
#
# The Pods run under hostPID: true, so PID 1 is the node's init and the other
# peer's processes are visible under /proc. The peer with PEER_LINK_TO set
# creates the pair: it waits for a process carrying PEER_NAME=$PEER_LINK_TO,
# and moves the far end into that process's network namespace. The other
# peer waits until plink shows up in its own namespace. The node's network
# namespace gets the uplink and nothing else.

set -eu

: "${UPLINK:?}" "${PEER_NAME:?}" "${ROUTER_ID:?}"
: "${PEER_LINK_ADDRESS:?}" "${PEER_LINK_GATEWAY:?}" "${PEER_ROUTER_ID:?}"

# An earlier suite's peer can leave its uplink on the node. Once the node's
# fabric is gone, the BGP connection that peer closes cannot deliver its FIN,
# and the orphaned socket keeps the Pod's network namespace, and the veth pair
# in it, until the retransmissions give up about 100 s later. The name is
# this peer's, so a link that still carries it goes first.
if nsenter -t 1 -n -- ip link show "$UPLINK" >/dev/null 2>&1; then
  nsenter -t 1 -n -- ip link del "$UPLINK"
fi
nsenter -t 1 -n -- ip link add "$UPLINK" mtu 9000 type veth peer name eth1 mtu 9000 netns $$
ip link set eth1 up
ip addr add "$ROUTER_ID/32" dev lo

# The peer forwards the other peer's replies, and a reply arrives on the link
# while the route to its source points at eth1, which strict reverse-path
# filtering would drop.
sysctl -qw net.ipv4.ip_forward=1
sysctl -qw net.ipv4.conf.all.rp_filter=0
sysctl -qw net.ipv4.conf.default.rp_filter=0

# peer_pid: print the PID of a process of the other peer, nothing while there
# is none.
peer_pid() {
  for environ in /proc/[0-9]*/environ; do
    if tr '\0' '\n' <"$environ" 2>/dev/null | grep -qx "PEER_NAME=$PEER_LINK_TO"; then
      pid="${environ#/proc/}"
      echo "${pid%/environ}"
      return 0
    fi
  done
}

tries=0
if [ -n "${PEER_LINK_TO:-}" ]; then
  until pid="$(peer_pid)" && [ -n "$pid" ]; do
    tries=$((tries + 1))
    if [ "$tries" -ge 90 ]; then
      echo "ERROR: no process of $PEER_LINK_TO after 180 s" >&2
      exit 1
    fi
    sleep 2
  done
  ip link add plink type veth peer name plink netns "$pid"
else
  until ip link show plink >/dev/null 2>&1; do
    tries=$((tries + 1))
    if [ "$tries" -ge 90 ]; then
      echo "ERROR: the peer link did not appear within 180 s" >&2
      exit 1
    fi
    sleep 2
  done
fi
sysctl -qw net.ipv4.conf.plink.rp_filter=0
ip addr add "$PEER_LINK_ADDRESS" dev plink
ip link set plink up
ip route add "$PEER_ROUTER_ID/32" via "$PEER_LINK_GATEWAY" dev plink

sed -e "s/@HOSTNAME@/$PEER_NAME/" -e "s/@ROUTER_ID@/$ROUTER_ID/" \
  /config/peer-frr.conf >/etc/frr/frr.conf
cp /config/daemons /etc/frr/daemons

exec /sbin/tini -- /usr/lib/frr/docker-start
