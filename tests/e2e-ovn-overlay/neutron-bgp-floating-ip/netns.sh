#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Binds a Neutron port into a network namespace on the node, the way a
# hypervisor plugs a guest, for the neutron-bgp-floating-ip suite. It runs in
# the Pod fabric-probe, which shares the node's network namespace and mounts
# its /run/openvswitch and /run/netns.
#
#   netns.sh bind <netns> <ovs port> <neutron port id> <mac> <address/prefix> <gateway> <mtu>
#     adds an OVS internal port to br-int with external_ids:iface-id set to the
#     Neutron port, which is what ovn-controller claims, moves it into the
#     namespace and configures the port's MAC, address, MTU and default route.
#     Every command tolerates what an earlier attempt left behind.
#   netns.sh unbind <netns> <ovs port>
#     removes the namespace and the OVS port; both may be gone already.
#   netns.sh echos <netns>
#     prints the namespace's Icmp InEchos counter: the echo requests the port
#     in the namespace received, so a step can tell that the namespace, and
#     not some other address on the path, answered its pings.

set -euo pipefail

usage() {
  echo "usage: netns.sh bind <netns> <ovs port> <port id> <mac> <address/prefix> <gateway> <mtu>" >&2
  echo "       netns.sh unbind <netns> <ovs port>" >&2
  echo "       netns.sh echos <netns>" >&2
  exit 2
}

bind() {
  [ "$#" -eq 7 ] || usage
  local ns="$1" port="$2" id="$3" mac="$4" addr="$5" gw="$6" mtu="$7"
  ovs-vsctl --may-exist add-port br-int "$port" \
    -- set Interface "$port" type=internal "external_ids:iface-id=$id"
  [ -e "/run/netns/$ns" ] || ip netns add "$ns"
  ip netns exec "$ns" ip link show "$port" >/dev/null 2>&1 \
    || ip link set "$port" netns "$ns"
  ip netns exec "$ns" ip link set lo up
  ip netns exec "$ns" ip link set "$port" address "$mac" mtu "$mtu"
  ip netns exec "$ns" ip addr replace "$addr" dev "$port"
  ip netns exec "$ns" ip link set "$port" up
  ip netns exec "$ns" ip route replace default via "$gw" dev "$port"
  ip netns exec "$ns" ip addr show dev "$port"
}

unbind() {
  [ "$#" -eq 2 ] || usage
  ip netns del "$1" >/dev/null 2>&1 || true
  ovs-vsctl --if-exists del-port br-int "$2"
}

echos() {
  [ "$#" -eq 1 ] || usage
  # /proc/net/snmp holds a header line and a value line per protocol. awk
  # reads to the end, so cat never writes into a closed pipe under pipefail.
  ip netns exec "$1" cat /proc/net/snmp | awk '
    $1 == "Icmp:" && !col { for (i = 2; i <= NF; i++) if ($i == "InEchos") col = i; next }
    $1 == "Icmp:" && col && !found { print $col; found = 1 }
    END { if (!found) exit 1 }'
}

[ "$#" -ge 1 ] || usage
cmd="$1"
shift
case "$cmd" in
  bind) bind "$@" ;;
  unbind) unbind "$@" ;;
  echos) echos "$@" ;;
  *) usage ;;
esac
