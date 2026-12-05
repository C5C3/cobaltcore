// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/uuid"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/apply"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	ovnv1alpha1 "github.com/c5c3/cobaltcore/operators/ovn/api/v1alpha1"
)

// conditionTypeNodesReady is the condition the node step reports under. It
// covers the rendering of the per-node values, not the state of the pods that
// consume them: a node whose entry is rendered is one the DaemonSets can
// configure, and whether they have is what the two DaemonSet conditions say.
const conditionTypeNodesReady = "NodesReady"

// The condition reasons of the node step.
const (
	conditionReasonNodesRendered   = "NodesRendered"
	conditionReasonNoMatchingNodes = "NoMatchingNodes"
	conditionReasonNodeListError   = "NodeListError"
	conditionReasonNodesError      = "NodesError"
)

// The component-label values of the two ConfigMaps this step applies.
const (
	componentNodes          = "nodes"
	componentChassisScripts = "scripts"
)

// The keys of the scripts ConfigMap. The containers name a script by path, and
// both the path and the ConfigMap key are derived from the same constant, so
// the file a container executes cannot drift from the key that carries it.
const (
	hostPrepareScriptKey = "host-prepare.sh"
	applyNodeScriptKey   = "apply-node.sh"
	runOVSDBScriptKey    = "run-ovsdb.sh"
	runVswitchdScriptKey = "run-vswitchd.sh"
	evacuateScriptKey    = "evacuate.sh"
	chassisDelScriptKey  = "chassis-del.sh"
	fabricNodeScriptKey  = "fabric-node.sh"
	routeProbeScriptKey  = "route-probe.sh"
)

// frrK8sNodeLabel is the per-node opt-in of the frr-k8s DaemonSet. A node that
// carries it with the value "true" runs the frr-k8s speaker and gets an
// FRRConfiguration from the Fabric step; a node with a host FRR never carries
// it, so the CR needs no switch of its own to tell the two speakers apart.
const frrK8sNodeLabel = "openstack.c5c3.io/frr-k8s"

// configHashLength is how many hex characters of the SHA-256 digest a node
// entry's hash keeps. Four bytes are plenty to tell one rendering of a node's
// values from another, and a short hash is what makes the value readable in
// status.nodes and in a Job name derived from it.
const configHashLength = 8

// hostPrepareScript runs once per pod in a privileged init container. It loads
// the two kernel modules the datapath needs, creates the runtime directories
// the unprivileged containers write to, and initialises the local Open vSwitch
// database when the node carries none yet.
//
// The run directories are group-writable, and gid 42424 owns them. ovsdb-server
// runs as that user and the two datapath daemons run as uid 0 with CAP_DAC_
// OVERRIDE dropped, so uid 0 gets no relief from the ordinary permission check:
// the group is what lets ovs-vswitchd and ovn-controller write their pid files
// and control sockets into a directory the database user owns. The default 0755
// leaves them unable to create a single file there.
//
// The database is created here rather than by ovsdb-server itself because the
// file has to end up owned by the unprivileged user the ovsdb-server container
// runs as, and only this container can chown it.
//
// Its lock file is handed over with it. ovsdb-tool takes an fcntl lock on
// .conf.db.~lock~ beside the database and leaves the file behind owned by root
// with mode 0600, and ovsdb-server locks the same file before it opens the
// database: without the second chown the open fails with EACCES, which OVS
// reports as "failed to lock lockfile", and the container never serves the
// socket. The chown is guarded because ovsdb-tool only creates the lock file
// when it creates or converts the database, so a node whose database is already
// current has none.
//
// An existing database is converted to the schema of the image that is now
// running, which is what upstream's ovs-ctl does before it starts the server.
// ovsRunDir is a host path that outlives the pod, so a node that has not
// rebooted since an image bump carries the previous schema: ovsdb-server would
// serve it happily while the new ovs-vswitchd and ovn-controller asked for
// columns it does not have, and every feature gated on one of them would
// silently not apply.
const hostPrepareScript = `#!/bin/bash
set -eu
modprobe openvswitch && modprobe geneve
install -d -m 0775 -o 42424 -g 42424 /run/openvswitch /run/ovn
schema=/usr/share/openvswitch/vswitch.ovsschema
[ -f /run/openvswitch/conf.db ] || ovsdb-tool create /run/openvswitch/conf.db "$schema"
if [ "$(ovsdb-tool needs-conversion /run/openvswitch/conf.db "$schema")" = yes ]; then
  ovsdb-tool convert /run/openvswitch/conf.db "$schema"
fi
chown 42424:42424 /run/openvswitch/conf.db
if [ -e /run/openvswitch/.conf.db.~lock~ ]; then
  chown 42424:42424 /run/openvswitch/.conf.db.~lock~
fi
`

// applyNodeScript writes this node's values into the local Open vSwitch
// database, which is where ovn-controller reads its own configuration from.
//
// It waits for its own entry rather than failing on a missing one: the kubelet
// propagates ConfigMap volume updates on its sync period, so a node whose entry
// is rendered after its pod started sees the file appear within that period,
// and a pod that had exited would only be restarted at the backoff's pace.
//
// The bridges named by the mappings are created here too. ovn-controller
// attaches patch ports to them but never creates them, so a mapping pointing at
// a bridge that does not exist silently drops every packet on that physical
// network.
//
// spec.bridgeMappings is optional, and an empty one is removed rather than set:
// ovs-vsctl rejects "external_ids:ovn-bridge-mappings=" with "argument does not
// end in \"=\" followed by a value", which under set -eu fails the whole init
// container. A chassis with no mappings is the ordinary case, so the key gets
// the same treatment ovn-cms-options already gets below, and a mapping list
// emptied in the spec is cleared from the node rather than left behind.
//
// PEER_BRIDGE_MAPPINGS holds the <bridge>:<bridge> entries of the fabric peer
// bridges, which a node gets while spec.fabric.providerPhysicalNetwork is set.
// They follow the spec's own mappings in ovn-bridge-mappings, because Neutron's
// ovn-bgp agent extension restores them whenever the key lacks one, and that
// rewrite moves the patch ports of every mapped bridge. They stay out of the
// add-br loop: a peer bridge is fabricNodeScript's to create and to mark.
const applyNodeScript = `#!/bin/bash
set -eu
f="/etc/ovn-chassis/nodes/${NODE_NAME}"
until [ -f "$f" ]; do sleep 5; done
PEER_BRIDGE_MAPPINGS=""
# shellcheck source=/dev/null
. "$f"
until ovs-vsctl --timeout=5 --no-wait show >/dev/null 2>&1; do sleep 2; done
ovs-vsctl --timeout=15 set open . \
  external_ids:system-id="${SYSTEM_ID}" external_ids:hostname="${NODE_NAME}" \
  external_ids:ovn-encap-type="${ENCAP_TYPE}" external_ids:ovn-encap-ip="${NODE_IP}" \
  external_ids:ovn-remote="${OVN_REMOTE}" external_ids:ovn-remote-probe-interval="${OVN_REMOTE_PROBE_INTERVAL_MS}"
mappings="${BRIDGE_MAPPINGS}${PEER_BRIDGE_MAPPINGS:+${BRIDGE_MAPPINGS:+,}${PEER_BRIDGE_MAPPINGS}}"
if [ -n "${mappings}" ]; then ovs-vsctl --timeout=15 set open . external_ids:ovn-bridge-mappings="${mappings}"
else ovs-vsctl --timeout=15 remove open . external_ids ovn-bridge-mappings; fi
if [ "${GATEWAY}" = "true" ]; then ovs-vsctl --timeout=15 set open . external_ids:ovn-cms-options=enable-chassis-as-gw
else ovs-vsctl --timeout=15 remove open . external_ids ovn-cms-options; fi
for m in ${BRIDGE_MAPPINGS//,/ }; do ovs-vsctl --timeout=15 --may-exist add-br "${m#*:}"; done
`

// runOVSDBScript is the entrypoint of the ovsdb-server container. The daemon is
// wrapped in a script for one line: the umask decides the mode of the socket it
// creates, and Open vSwitch offers no option for it.
//
// ovsdb-server creates /run/openvswitch/db.sock at 0770 before the umask is
// applied, and it runs as the unprivileged user, so the default 0022 would clear
// the group's write bit and leave the socket 0750. Connecting to a Unix socket
// needs write permission on it, so ovs-vswitchd and ovn-controller beside it
// would be refused: they run as uid 0 with every capability dropped but the two
// they are named for, and CAP_DAC_OVERRIDE is not among them. The symptom is
// silent, because the loop that waits for this socket discards its own output.
const runOVSDBScript = `#!/bin/bash
set -eu
umask 002
exec ovsdb-server /run/openvswitch/conf.db \
  --remote=punix:/run/openvswitch/db.sock \
  --remote=db:Open_vSwitch,Open_vSwitch,manager_options \
  --pidfile=/run/openvswitch/ovsdb-server.pid \
  --unixctl=/run/openvswitch/ovsdb-server.ctl
`

// runVswitchdScript is the entrypoint of the ovs-vswitchd container. The daemon
// talks to ovsdb-server over the shared socket, so it waits for that socket to
// answer before it execs: started earlier it exits immediately, and the restart
// backoff would then hold the datapath down far longer than the wait costs.
//
// Before the exec it pins the revalidator thread count from
// OVS_REVALIDATOR_THREADS, which the container's environment carries (see
// effectiveRevalidatorThreads). Unpinned, OVS starts one revalidator per four
// handler threads plus one, so the pod's footprint would follow the node it
// lands on. The value lives in the node's conf.db, which outlives the pod, so
// every start writes it again.
//
// A container without the variable skips the write and starts the daemon. The
// scripts ConfigMap keeps its name and is mounted without a subPath, so the
// kubelet also refreshes this script in pods created from an older template
// that carries no such variable. Failing there would take the node's datapath
// down whenever such a container restarts, and under an OnDelete update
// strategy it would stay down until someone deletes the pod. Every template
// this operator renders carries the variable (buildOVSDaemonSet).
const runVswitchdScript = `#!/bin/bash
set -eu
until ovs-vsctl --timeout=5 --no-wait show >/dev/null 2>&1; do sleep 1; done
ovs-vsctl --no-wait init
if [ -n "${OVS_REVALIDATOR_THREADS:-}" ]; then
  ovs-vsctl --no-wait set open . other_config:n-revalidator-threads="${OVS_REVALIDATOR_THREADS}"
fi
exec ovs-vswitchd unix:/run/openvswitch/db.sock --pidfile=/run/openvswitch/ovs-vswitchd.pid --unixctl=/run/openvswitch/ovs-vswitchd.ctl
`

// evacuateScript moves the gateway duties off the chassis named by CHASSIS. It
// runs against the Northbound database, because a gateway assignment is part of
// the logical model rather than of the chassis's own registration: dropping the
// chassis from every router port's gateway list and from every HA group is what
// makes the remaining gateways take the traffic over.
//
// Both halves work off the rows that name this chassis rather than off every
// router port and every HA group, which is what makes the removal both accepted
// and idempotent. ovn-nbctl carries no --if-exists for lrp-del-gateway-chassis
// or ha-chassis-group-remove-chassis and rejects the whole invocation when one
// is passed, and neither command tolerates a chassis that is no longer bound.
// Dropping the reference out of the owning set column does: the remove verb is
// a no-op for a member that is already gone, and a rerun after a partial pass
// finds no rows left to collect. ovsdb-server garbage-collects the orphaned
// Gateway_Chassis and HA_Chassis rows once nothing strongly references them.
//
// OVSDB answers no back-reference query, so the owning row is joined here from
// one listing instead of one find per row. Each half then submits every removal
// as one ovn-nbctl invocation. A process per row would be a TLS handshake and a
// full Northbound schema download per row, and a region with a few thousand
// logical router ports needs longer for that than the
// maintenanceActiveDeadlineSeconds the Job is given, which is terminal:
// backoffLimit is 0, so the drain would never finish and no other node of the
// CR would get its maintenance run either.
//
// Both queries are captured into a variable rather than read from a process
// substitution, whose exit status set -e never observes. An unanswered query
// — a leader re-election, a rotated client certificate, the timeout firing
// on a loaded database — would otherwise read exactly like a chassis that owns
// nothing, and the step would write gatewayEvacuated from an exit code that
// covered a drain the Job never performed.
//
// The exit code is the whole verdict the operator gets: the step writes
// gatewayEvacuated from it, and the prev.GatewayEvacuated guard keeps the Job
// from ever running for that node again. Reading a query is therefore not
// enough to trust the batch that was built from it. A listing the parser no
// longer matches leaves args empty and never invokes ovn-nbctl at all, and
// --if-exists turns a removal whose record does not resolve into a no-op, so
// both halves of a drain that removed nothing exit 0. The run closes by asking
// the database what is left: ovsdb-server deletes a Gateway_Chassis or
// HA_Chassis row once the set column holding it lets go, so a row that still
// names this chassis is a removal that never landed.
const evacuateScript = `#!/bin/bash
set -eu
T="--db=${NB_ADDR} -p ` + ovnTLSDir + `/tls.key -c ` + ovnTLSDir + `/tls.crt -C ` + ovnTLSDir + `/ca.crt --timeout=30"
args=()
# collect <ref table> <owner table> <column> appends one removal for every owner
# row whose <column> lists a <ref table> row naming this chassis.
collect() {
  local reftable="$1" owner="$2" column="$3" uuid row refs ids rows
  local -A mine=()
  ids="$(ovn-nbctl $T --bare --columns=_uuid find "$reftable" chassis_name="$CHASSIS")"
  # --bare separates records with a blank line, so the empties are dropped here.
  while read -r uuid; do if [ -n "$uuid" ]; then mine["$uuid"]=1; fi; done <<< "$ids"
  if [ ${#mine[@]} -eq 0 ]; then return 0; fi
  # The owner row is named by its _uuid: read does no CSV unquoting, and a name
  # holding a comma would be split across the two fields. remove takes a UUID.
  rows="$(ovn-nbctl $T --format=csv --no-headings --columns=_uuid,"$column" list "$owner")"
  while IFS=, read -r row refs; do
    for uuid in ${refs//[\"\[\],]/ }; do
      # --if-exists so a row deleted between the listing and the write costs
      # only its own removal rather than every removal in the invocation.
      if [ -n "${mine[$uuid]:-}" ]; then args+=(-- --if-exists remove "$owner" "$row" "$column" "$uuid"); fi
    done
  done <<< "$rows"
}
collect Gateway_Chassis Logical_Router_Port gateway_chassis
collect HA_Chassis HA_Chassis_Group ha_chassis
if [ ${#args[@]} -gt 0 ]; then ovn-nbctl $T "${args[@]}"; fi
# The drain is confirmed against the database rather than against the write: an
# empty batch and an --if-exists removal that resolved no record both exit 0.
for table in Gateway_Chassis HA_Chassis; do
  left="$(ovn-nbctl $T --bare --columns=_uuid find "$table" chassis_name="$CHASSIS")"
  if [ -n "${left//[[:space:]]/}" ]; then
    echo "evacuation incomplete: a $table row still names $CHASSIS" >&2
    exit 1
  fi
done
`

// chassisDelScript removes the chassis named by CHASSIS from the Southbound
// database. Until it runs, the registration of a node that has left keeps
// claiming the ports of the workloads that moved off it, and the remaining
// chassis keep building tunnels to an endpoint that no longer answers.
//
// It addresses the database rather than the relay: a relay forwards writes, but
// a deregistration has to be durable and is worth aiming at the source.
const chassisDelScript = `#!/bin/bash
set -eu
ovn-sbctl --db="${SB_ADDR}" -p ` + ovnTLSDir + `/tls.key -c ` + ovnTLSDir + `/tls.crt -C ` + ovnTLSDir + `/ca.crt --timeout=30 --if-exists chassis-del "$CHASSIS"
`

// fabricNodeScript prepares a node's side of the BGP fabric: the fabric VRF and
// its two loopbacks, one OVS peer bridge per uplink with the uplink NIC as its
// port, and the external_ids:dynamic-routing-port-mapping ovn-controller reads
// to tie a router port to a peer bridge. The port name of the mapping is the
// bridge name, which is the value the ovn-bgp agent extension writes too.
//
// The guards run before the first change: an uplink that does not exist, an
// uplink that carries a global address, a peer bridge name another device of
// the node carries, and a device under the VRF name that is not the VRF the
// script recorded. A fabric uplink carries link-local addresses only, and the
// second guard is what keeps a mistyped interface name from pulling the node
// network's port into a bridge. The last two keep a name the spec shares with
// a device of the node, such as its bond or a VRF of its own, from being
// enslaved, stripped of its addresses or deleted.
//
// The script records what it created in three places, external_ids:c5c3-fabric
// on each bridge and on each uplink port and external_ids:c5c3-fabric-vrf on
// the Open_vSwitch row, so a later run removes exactly its own bridges, ports
// and VRF. A marked port the entry no longer pairs with its bridge goes, which
// is what lets an uplink move to another NIC or two bridges swap their NICs. An
// entry without FABRIC_ keys is the teardown: the marked bridges, the recorded
// VRF and the port mapping go, and the NICs stay.
//
// FABRIC_INTERCONNECT_BRIDGE attaches Neutron's ovn-bgp agent extension: the
// script writes external_ids:neutron-bgp-peer-bridges, the uplink bridges in
// spec order, and external_ids:neutron-bgp-interconnect-bridge after the
// bridges exist. An entry without it while the row still carries the second
// key is the detach, and an entry naming another bridge than the key, after
// providerPhysicalNetwork or its bridge mapping moved, is a detach followed by
// the attach at the end of the run. The extension programs the peer bridges
// and the interconnect bridge and nothing removes its flows, so the detach
// resets the flow table of each of those bridges that still exists to the one
// priority=0,actions=NORMAL flow of a plain bridge. The extension resyncs the
// bridges the keys name every 5 seconds and reads the keys once per pass, so a
// pass that read them before they went can write its flows back over a reset.
// The detach therefore removes both keys first, which is also why a move
// removes them rather than overwriting them at the end, waits 6 seconds, and
// resets after that. Nothing bounds how long one pass runs: the extension
// retries an ovs-ofctl call that cannot reach the switch for up to 10 seconds,
// so a pass that began as ovs-vswitchd restarted can write after the reset. The
// detach waits 6 more seconds and checks that every bridge it reset carries one
// flow, and a bridge with another count fails the run. The dump is captured into
// a variable first, so a dump that fails fails the run under set -e instead of
// counting as no flow. The transaction that removes the keys records the
// bridges in external_ids:c5c3-fabric-bgp-reset on the Open_vSwitch row, and
// the record goes after the check, so a failed reset or check is retried by the
// next run. A recorded bridge the keys name again is neither reset nor checked:
// a concurrent run attached it after its own reset, and the extension programs
// it again. The reset runs before the teardown deletes the marked bridges. The
// OpenFlow versions are listed because ovs-ofctl negotiates only the versions
// it is told, and a bridge restricted to a later one would refuse the default.
//
// The init container and an apply Job can run the script on one node at the
// same moment, so every step either sets a state or tolerates that the other
// run was first: the VRF name is recorded before the device is created, so a
// run that finds the device also finds the record, the VRF creation accepts a
// VRF of the fabric table the other run created, and the script waits up to 30
// seconds for a bridge device another run's transaction is still creating,
// since ovs-vsctl add-br returns before the netdev exists.
//
// accept_ra is 0 on the NIC and on the bridge before either comes up, so no
// router advertisement of the leaf installs a default route or a global address
// on a fabric device. IPv6 is off on the NIC before it comes up: an OVS port
// hands every frame it receives to OVS, so a link-local address of its own
// could never answer, and its fe80::/64 route would sit in the node's main
// table. Turning IPv6 off also drops a link-local address the NIC carried
// before. The bridge keeps IPv6, because the unnumbered session runs over its
// link-local address. The values are written to /proc directly, because the
// OVN image ships no sysctl binary, and no modprobe runs: ip link add ... type
// vrf loads the vrf module itself.
//
// Every value the script sources is an integer, a pattern-bound name or an
// address the reconciler parsed and printed again, for the reason
// systemIDPattern gives.
const fabricNodeScript = `#!/bin/bash
set -eu
f="/etc/ovn-chassis/nodes/${NODE_NAME}"
until [ -f "$f" ]; do sleep 5; done
FABRIC_VRF="" FABRIC_TABLE="" FABRIC_MTU="" FABRIC_UPLINKS="" FABRIC_LOOPBACK_V4="" FABRIC_LOOPBACK_V6=""
FABRIC_INTERCONNECT_BRIDGE=""
# shellcheck source=/dev/null
. "$f"
until ovs-vsctl --timeout=5 --no-wait show >/dev/null 2>&1; do sleep 2; done
V="ovs-vsctl --timeout=15"
for u in ${FABRIC_UPLINKS//,/ }; do
  nic="${u%%:*}" br="${u#*:}"
  if ! ip link show dev "$nic" >/dev/null 2>&1; then
    echo "ERROR: fabric uplink $nic does not exist on ${NODE_NAME}" >&2; exit 1
  fi
  if [ -n "$(ip -o addr show dev "$nic" scope global)" ]; then
    echo "ERROR: fabric uplink $nic carries a global address on ${NODE_NAME}; a fabric uplink carries link-local addresses only" >&2; exit 1
  fi
  # The device is asked for first: the bridge row exists before its netdev.
  if ip link show dev "$br" >/dev/null 2>&1 && ! $V br-exists "$br"; then
    echo "ERROR: $br exists on ${NODE_NAME} and is not an OVS bridge; a peer bridge takes a name no other device of the node carries" >&2; exit 1
  fi
done
if [ -n "$FABRIC_VRF" ] && ip link show dev "$FABRIC_VRF" >/dev/null 2>&1; then
  if [ "$($V --if-exists get open . external_ids:c5c3-fabric-vrf | tr -d '"')" != "$FABRIC_VRF" ] ||
     ! ip -d link show dev "$FABRIC_VRF" | grep -q ' vrf table '; then
    echo "ERROR: ${FABRIC_VRF} exists on ${NODE_NAME} and is not the VRF the fabric script created" >&2; exit 1
  fi
fi
# The detach of Neutron's ovn-bgp agent extension, also when the interconnect
# bridge moves. The transaction that removes the keys records their bridges,
# and the record goes once the flows of those bridges are reset.
old_ic="$($V --if-exists get open . external_ids:neutron-bgp-interconnect-bridge | tr -d '"')"
if [ -n "$old_ic" ] && [ "$old_ic" != "$FABRIC_INTERCONNECT_BRIDGE" ]; then
  old_peers="$($V --if-exists get open . external_ids:neutron-bgp-peer-bridges | tr -d '"')"
  $V set open . external_ids:c5c3-fabric-bgp-reset="${old_peers:+${old_peers},}${old_ic}" \
    -- remove open . external_ids neutron-bgp-peer-bridges -- remove open . external_ids neutron-bgp-interconnect-bridge
fi
pending="$($V --if-exists get open . external_ids:c5c3-fabric-bgp-reset | tr -d '"')"
if [ -n "$pending" ]; then
  # A resync pass of the extension that read the keys before they went can
  # still write its flows. A pass nothing holds up is over within its 5-second
  # interval. A bridge the keys name again is live: a concurrent run attached it.
  sleep 6
  live=",$($V --if-exists get open . external_ids:neutron-bgp-peer-bridges | tr -d '"'),$($V --if-exists get open . external_ids:neutron-bgp-interconnect-bridge | tr -d '"'),"
  for br in ${pending//,/ }; do
    case "$live" in *",$br,"*) continue ;; esac
    if $V br-exists "$br"; then
      echo "priority=0,actions=NORMAL" | ovs-ofctl -O OpenFlow10,OpenFlow11,OpenFlow12,OpenFlow13,OpenFlow14,OpenFlow15 replace-flows "$br" -
    fi
  done
  # A pass held up for longer, such as one whose ovs-ofctl calls retry against
  # a restarting ovs-vswitchd, writes after the reset. Then the run fails and
  # the record stays, so the next run resets again.
  sleep 6
  live=",$($V --if-exists get open . external_ids:neutron-bgp-peer-bridges | tr -d '"'),$($V --if-exists get open . external_ids:neutron-bgp-interconnect-bridge | tr -d '"'),"
  for br in ${pending//,/ }; do
    case "$live" in *",$br,"*) continue ;; esac
    if $V br-exists "$br"; then
      flows="$(ovs-ofctl -O OpenFlow10,OpenFlow11,OpenFlow12,OpenFlow13,OpenFlow14,OpenFlow15 dump-flows --no-stats "$br")"
      if [ "$(grep -c 'actions=' <<< "$flows" || true)" -ne 1 ]; then
        echo "ERROR: bridge $br carries flows again after its reset on ${NODE_NAME}" >&2; exit 1
      fi
    fi
  done
  $V remove open . external_ids c5c3-fabric-bgp-reset
fi
want_bridges=" "
for u in ${FABRIC_UPLINKS//,/ }; do want_bridges="${want_bridges}${u#*:} "; done
# Bridges this script created earlier and the entry no longer names.
for br in $($V --bare --columns=name find bridge external_ids:c5c3-fabric=true); do
  case "$want_bridges" in *" $br "*) ;; *) $V --if-exists del-br "$br" ;; esac
done
# Uplink ports this script added earlier that the entry no longer pairs with
# the bridge they are on.
for p in $($V --bare --columns=name find port external_ids:c5c3-fabric=true); do
  case " ${FABRIC_UPLINKS//,/ } " in *" ${p}:$($V port-to-br "$p") "*) ;; *) $V --if-exists del-port "$p" ;; esac
done
# The VRF this script created earlier, when the entry names another or none.
old_vrf="$($V --if-exists get open . external_ids:c5c3-fabric-vrf | tr -d '"')"
if [ -n "$old_vrf" ] && [ "$old_vrf" != "$FABRIC_VRF" ]; then
  ip link del "$old_vrf" 2>/dev/null || true
  $V remove open . external_ids c5c3-fabric-vrf
fi
if [ -z "$FABRIC_VRF" ]; then
  $V remove open . external_ids dynamic-routing-port-mapping
  exit 0
fi
# The guard left only the recorded VRF under this name. A concurrent run may
# have re-created it on the new table already, so the delete may find nothing.
if ip link show dev "$FABRIC_VRF" >/dev/null 2>&1 &&
   ! ip -d link show dev "$FABRIC_VRF" | grep -q "vrf table ${FABRIC_TABLE} "; then
  ip link del "$FABRIC_VRF" 2>/dev/null || true
fi
if ! ip link show dev "$FABRIC_VRF" >/dev/null 2>&1; then
  $V set open . external_ids:c5c3-fabric-vrf="$FABRIC_VRF"
  if ! ip link add "$FABRIC_VRF" type vrf table "$FABRIC_TABLE" &&
     ! ip -d link show dev "$FABRIC_VRF" 2>/dev/null | grep -q "vrf table ${FABRIC_TABLE} "; then
    echo "ERROR: cannot create the VRF device ${FABRIC_VRF} on ${NODE_NAME}; the node kernel has no vrf module" >&2; exit 1
  fi
fi
ip link set "$FABRIC_VRF" up
for a in $(ip -o addr show dev "$FABRIC_VRF" scope global | awk '{print $4}'); do
  case "$a" in "${FABRIC_LOOPBACK_V4}/32"|"${FABRIC_LOOPBACK_V6}/128") ;; *) ip addr del "$a" dev "$FABRIC_VRF" 2>/dev/null || true ;; esac
done
ip addr replace "${FABRIC_LOOPBACK_V4}/32" dev "$FABRIC_VRF"
ip -6 addr replace "${FABRIC_LOOPBACK_V6}/128" dev "$FABRIC_VRF"
mapping="" peers=""
for u in ${FABRIC_UPLINKS//,/ }; do
  nic="${u%%:*}" br="${u#*:}"
  $V --may-exist add-br "$br" -- set bridge "$br" external_ids:c5c3-fabric=true \
    -- --may-exist add-port "$br" "$nic" -- set port "$nic" external_ids:c5c3-fabric=true \
    -- set interface "$br" mtu_request="$FABRIC_MTU"
  n=0
  until [ -e "/proc/sys/net/ipv6/conf/${br}/accept_ra" ]; do
    n=$((n+1))
    if [ "$n" -gt 30 ]; then
      echo "ERROR: peer bridge $br did not appear on ${NODE_NAME}" >&2; exit 1
    fi
    sleep 1
  done
  echo 0 > "/proc/sys/net/ipv6/conf/${nic}/accept_ra"
  echo 1 > "/proc/sys/net/ipv6/conf/${nic}/disable_ipv6"
  echo 0 > "/proc/sys/net/ipv6/conf/${br}/accept_ra"
  ip link set "$nic" mtu "$FABRIC_MTU"
  ip link set "$br" master "$FABRIC_VRF"
  ip link set "$nic" up
  ip link set "$br" up
  mapping="${mapping:+${mapping},}${br}=${br}"
  peers="${peers:+${peers},}${br}"
done
$V set open . external_ids:dynamic-routing-port-mapping="$mapping"
if [ -n "$FABRIC_INTERCONNECT_BRIDGE" ]; then
  $V set open . external_ids:neutron-bgp-peer-bridges="$peers" \
    external_ids:neutron-bgp-interconnect-bridge="$FABRIC_INTERCONNECT_BRIDGE"
fi
`

// routeProbeScript counts the rows of the Southbound Advertised_Route and
// Learned_Route tables and reports both counts in the pod's termination
// message, which the Fabric step reads into RoutesAdvertised. The counts are
// those of the whole database: the two tables carry no chassis column.
//
// Both queries are captured into a variable first, so a query that fails fails
// the script under set -e instead of counting as zero rows.
const routeProbeScript = `#!/bin/bash
set -eu
T="--db=${SB_ADDR} -p ` + ovnTLSDir + `/tls.key -c ` + ovnTLSDir + `/tls.crt -C ` + ovnTLSDir + `/ca.crt --timeout=30"
adv="$(ovn-sbctl $T --bare --columns=_uuid list Advertised_Route)"
lrn="$(ovn-sbctl $T --bare --columns=_uuid list Learned_Route)"
printf 'advertised=%s learned=%s\n' "$(grep -c . <<< "$adv" || true)" "$(grep -c . <<< "$lrn" || true)" > /dev/termination-log
`

// nodeEntry is everything one node needs to configure itself. The chassis pod
// has no API client of its own (the OVN image ships no HTTP client), so the
// rendered form of this struct is the whole channel between the operator and a
// node.
type nodeEntry struct {
	systemID       string
	gateway        bool
	bridgeMappings string
	encapType      string
	leaving        bool

	// fabric is the node's fabric assignment, rendered as the FABRIC_ keys
	// fabricNodeScript reads. It is nil for a node without a row in
	// spec.fabric.nodes, for a node whose loopbacks do not parse, and for a
	// leaving node.
	fabric *nodeFabric

	// The three fields below are not rendered: the node reads none of them.
	// The Fabric step builds the node's FRRConfiguration from them.
	//
	// asn is the node's ASN from its spec.fabric.nodes row, set together with
	// fabric. frrK8s reports that the Node carries frrK8sNodeLabel, and
	// hostname is the Node's kubernetes.io/hostname label, or its name when
	// the label is absent, which is what the FRRConfiguration selects it by.
	asn      int64
	frrK8s   bool
	hostname string
}

// nodeFabric is the rendered fabric assignment of one node. uplinks is the
// comma-separated list of interface:bridge pairs in spec order, and the two
// loopbacks are the addresses as netip prints them.
//
// interconnectBridge and peerBridgeMappings carry the Neutron attachment of
// spec.fabric.providerPhysicalNetwork and are empty without it.
// interconnectBridge is the bridge of the named mapping, and
// peerBridgeMappings is one <bridge>:<bridge> entry per uplink bridge in spec
// order, which applyNodeScript appends to ovn-bridge-mappings.
type nodeFabric struct {
	vrf                string
	table              int64
	mtu                int32
	uplinks            string
	loopbackV4         string
	loopbackV6         string
	interconnectBridge string
	peerBridgeMappings string
}

// renderedNodes maps a node name to the entry rendered for it. It is keyed by
// node name because that is also the ConfigMap key and the file name the pod on
// that node reads, which is what lets one ConfigMap serve every node.
type renderedNodes map[string]nodeEntry

// render produces the file the node sources. It is a shell fragment of KEY=value
// lines rather than a structured format, because the consumer is a shell script
// in a container that has no parser to spare.
//
// LEAVING is written only when it is true, so an ordinary entry carries no key
// whose absence and whose "false" value would have to mean the same thing. The
// six FABRIC_ keys are written only for a node with a fabric assignment, so the
// entry of a chassis without spec.fabric renders as it always has, and an entry
// without them is what fabricNodeScript tears the fabric devices down for.
// PEER_BRIDGE_MAPPINGS and FABRIC_INTERCONNECT_BRIDGE are written only for a
// fabric node of a chassis with spec.fabric.providerPhysicalNetwork, so the
// entry of a fabric chassis without it, and its hash, stay as they were, and
// an entry without FABRIC_INTERCONNECT_BRIDGE is what fabricNodeScript removes
// the Neutron keys for.
func (e nodeEntry) render() string {
	out := "SYSTEM_ID=" + e.systemID + "\n" +
		"GATEWAY=" + strconv.FormatBool(e.gateway) + "\n" +
		"BRIDGE_MAPPINGS=" + e.bridgeMappings + "\n" +
		"ENCAP_TYPE=" + e.encapType + "\n"
	if f := e.fabric; f != nil {
		out += "FABRIC_VRF=" + f.vrf + "\n" +
			"FABRIC_TABLE=" + strconv.FormatInt(f.table, 10) + "\n" +
			"FABRIC_MTU=" + strconv.FormatInt(int64(f.mtu), 10) + "\n" +
			"FABRIC_UPLINKS=" + f.uplinks + "\n" +
			"FABRIC_LOOPBACK_V4=" + f.loopbackV4 + "\n" +
			"FABRIC_LOOPBACK_V6=" + f.loopbackV6 + "\n"
		if f.interconnectBridge != "" {
			out += "PEER_BRIDGE_MAPPINGS=" + f.peerBridgeMappings + "\n" +
				"FABRIC_INTERCONNECT_BRIDGE=" + f.interconnectBridge + "\n"
		}
	}
	if e.leaving {
		out += "LEAVING=true\n"
	}
	return out
}

// hash digests the rendered entry. status.nodes carries the hash of what a node
// last applied, so comparing it against this one is what tells a node that is
// running the current values from one that has still to pick up a change.
func (e nodeEntry) hash() string {
	sum := sha256.Sum256([]byte(e.render()))
	return hex.EncodeToString(sum[:])[:configHashLength]
}

// systemIDPattern is the shape of a chassis identity: the UUID
// uuid.NewUUID() produces. Nothing else may reach the rendered entry, because
// applyNodeScript sources that file under bash, where a value is an assignment
// right-hand side and a "$(...)" in it runs as a command in the privileged
// init container of the node's ovn-controller pod.
var systemIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// parseNodeEntry reads a rendered entry back. It is what lets the live
// ConfigMap, rather than status alone, be the record of a node's system-id: a
// chassis identity has to survive a status the API server lost, because a new
// identity would leave the old registration behind in the Southbound database.
//
// Unknown keys and lines without a separator are ignored, so an entry a future
// operator version extended still parses here. The FABRIC_ keys are not read
// back: they come from spec.fabric on every pass.
func parseNodeEntry(value string) nodeEntry {
	var entry nodeEntry
	for _, line := range strings.Split(value, "\n") {
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "SYSTEM_ID":
			entry.systemID = val
		case "GATEWAY":
			entry.gateway = val == "true"
		case "BRIDGE_MAPPINGS":
			entry.bridgeMappings = val
		case "ENCAP_TYPE":
			entry.encapType = val
		case "LEAVING":
			entry.leaving = val == "true"
		}
	}
	return entry
}

// reconcileNodes renders one entry per selected node into the nodes ConfigMap,
// applies the scripts the chassis containers run, and rebuilds status.nodes from
// what it rendered.
//
// A node that stops being selected, or that leaves the cluster, keeps its entry
// with LEAVING set instead of losing it. Its chassis registration outlives the
// node, and the record of the system-id to deregister has to outlive it too:
// the maintenance step drops both the key and the status entry once the
// chassis-deletion Job has succeeded.
func (r *OVNChassisReconciler) reconcileNodes(ctx context.Context, children client.Client, cr *ovnv1alpha1.OVNChassis) (renderedNodes, ctrl.Result, error) {
	// The nodes and the ConfigMap are read through the target cluster's own
	// uncached reader: the nodes are the ones the children land on, and a cache
	// that has not caught up would render a fresh system-id for a node whose
	// entry already carries one.
	reader := commonmulticluster.LiveReader(children)

	// The selector is applied by the API server rather than in renderNodeEntries:
	// nothing else reads the list, the webhook requires spec.nodeSelector to
	// carry at least one label, and an unfiltered LIST would serialize the whole
	// node inventory on every pass of every OVNChassis.
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes, client.MatchingLabels(cr.Spec.NodeSelector)); err != nil {
		err = fmt.Errorf("listing nodes: %w", err)
		chassisSkeleton.MarkFailed(cr, conditionTypeNodesReady, conditionReasonNodeListError, err)
		return nil, ctrl.Result{}, err
	}

	live, err := readNodeEntries(ctx, reader, cr)
	if err != nil {
		chassisSkeleton.MarkFailed(cr, conditionTypeNodesReady, conditionReasonNodesError, err)
		return nil, ctrl.Result{}, err
	}

	entries := renderNodeEntries(cr, nodes.Items, live)

	// Both ConfigMaps are applied even when nothing is selected. The empty nodes
	// ConfigMap is what the DaemonSet pods mount, and a volume whose ConfigMap
	// does not exist keeps a pod from starting at all.
	if err := r.ensureNodeConfigMaps(ctx, children, cr, entries); err != nil {
		chassisSkeleton.MarkFailed(cr, conditionTypeNodesReady, conditionReasonNodesError, err)
		return nil, ctrl.Result{}, err
	}

	cr.Status.Nodes = nodeStatuses(cr, entries)

	if len(entries) == 0 {
		conditions.SetCondition(&cr.Status.Conditions, metav1.Condition{
			Type:               conditionTypeNodesReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cr.Generation,
			Reason:             conditionReasonNoMatchingNodes,
			Message: fmt.Sprintf("No node matches spec.nodeSelector %s",
				labels.Set(cr.Spec.NodeSelector).String()),
		})
		return entries, ctrl.Result{}, nil
	}

	leaving := 0
	for _, entry := range entries {
		if entry.leaving {
			leaving++
		}
	}
	conditions.SetCondition(&cr.Status.Conditions, metav1.Condition{
		Type:               conditionTypeNodesReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cr.Generation,
		Reason:             conditionReasonNodesRendered,
		Message:            fmt.Sprintf("Rendered %d node entries (%d leaving)", len(entries), leaving),
	})
	return entries, ctrl.Result{}, nil
}

// readNodeEntries parses the entries the live nodes ConfigMap carries. A missing
// ConfigMap is the first pass of a chassis and yields no entries, which is not
// an error.
func readNodeEntries(ctx context.Context, reader client.Reader, cr *ovnv1alpha1.OVNChassis) (map[string]nodeEntry, error) {
	key := client.ObjectKey{Namespace: cr.Namespace, Name: chassisNodesName(cr)}

	var cm corev1.ConfigMap
	switch err := reader.Get(ctx, key, &cm); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading the %s ConfigMap: %w", key.Name, err)
	}

	entries := make(map[string]nodeEntry, len(cm.Data))
	for name, value := range cm.Data {
		entries[name] = parseNodeEntry(value)
	}
	return entries, nil
}

// renderNodeEntries builds the entry of every node this CR is responsible for:
// the ones its selector matches, plus the ones it is still deregistering.
//
// live carries the entries the nodes ConfigMap holds now, which is where a
// node's system-id is kept.
func renderNodeEntries(cr *ovnv1alpha1.OVNChassis, nodes []corev1.Node, live map[string]nodeEntry) renderedNodes {
	selector := labels.SelectorFromSet(cr.Spec.NodeSelector)
	// A nil gateway selector matches nothing, which is what an OVNChassis
	// without spec.gateway describes. labels.Selector's own zero value matches
	// everything, so the nil check cannot be folded into the Matches call.
	var gateways labels.Selector
	if cr.Spec.Gateway != nil {
		gateways = labels.SelectorFromSet(cr.Spec.Gateway.NodeSelector)
	}
	mappings := renderBridgeMappings(cr.Spec.BridgeMappings)
	recorded := recordedNodes(cr)
	fabricRows := fabricNodeRows(cr.Spec.Fabric)

	entries := make(renderedNodes, len(nodes))
	for i := range nodes {
		node := &nodes[i]
		nodeLabels := labels.Set(node.Labels)
		if !selector.Matches(nodeLabels) {
			continue
		}
		entry := nodeEntry{
			systemID:       systemIDFor(node.Name, live, recorded),
			gateway:        gateways != nil && gateways.Matches(nodeLabels),
			bridgeMappings: mappings,
			encapType:      cr.Spec.EncapType,
			frrK8s:         node.Labels[frrK8sNodeLabel] == "true",
			hostname:       cmp.Or(node.Labels[corev1.LabelHostname], node.Name),
		}
		if row, ok := fabricRows[node.Name]; ok {
			if entry.fabric = renderNodeFabric(cr.Spec.Fabric, cr.Spec.BridgeMappings, row); entry.fabric != nil {
				entry.asn = row.ASN
			}
		}
		entries[node.Name] = entry
	}

	// A node that is no longer selected keeps its identity and its gateway role
	// on the way out, plus the LEAVING marker the maintenance step reads. The
	// mappings and the encapsulation are re-rendered from the spec rather than
	// carried over from the live entry, the way the status-recorded arm below
	// already does it: everything that ends up in the file the node sources has
	// to come from a source admission validated, and the live ConfigMap is not
	// one.
	for name, entry := range live {
		if _, selected := entries[name]; selected {
			continue
		}
		entries[name] = nodeEntry{
			systemID:       systemIDFor(name, live, recorded),
			gateway:        entry.gateway,
			bridgeMappings: mappings,
			encapType:      cr.Spec.EncapType,
			leaving:        true,
		}
	}

	// A node recorded in status but absent from the ConfigMap has either never
	// been rendered or has already been deregistered. The second case is what
	// status.nodes[].leaving distinguishes: the maintenance step clears the
	// status entry and the ConfigMap key together, so a leaving node missing
	// from the ConfigMap is one whose chassis-deletion Job succeeded.
	for _, node := range cr.Status.Nodes {
		if _, known := entries[node.Name]; known || node.Leaving {
			continue
		}
		entries[node.Name] = nodeEntry{
			systemID:       node.SystemID,
			gateway:        node.Gateway,
			bridgeMappings: mappings,
			encapType:      cr.Spec.EncapType,
			leaving:        true,
		}
	}
	return entries
}

// systemIDFor resolves the chassis identity of one node. The live ConfigMap wins
// over status, and status over a fresh identity: an identity that changes leaves
// the previous registration behind in the Southbound database, where it keeps
// claiming the ports of the workloads running on this very node.
//
// Both records are read back from objects a principal with update access to the
// namespace can edit, so a value that is not the UUID this function once wrote
// is discarded rather than rendered back out. Discarding it costs the node a
// new identity and one stale Southbound registration; keeping it would run
// whatever was substituted for it on the node.
func systemIDFor(name string, live map[string]nodeEntry, recorded map[string]ovnv1alpha1.OVNChassisNodeStatus) string {
	if id := live[name].systemID; systemIDPattern.MatchString(id) {
		return id
	}
	if id := recorded[name].SystemID; systemIDPattern.MatchString(id) {
		return id
	}
	return string(uuid.NewUUID())
}

// recordedNodes indexes status.nodes by node name.
func recordedNodes(cr *ovnv1alpha1.OVNChassis) map[string]ovnv1alpha1.OVNChassisNodeStatus {
	recorded := make(map[string]ovnv1alpha1.OVNChassisNodeStatus, len(cr.Status.Nodes))
	for _, node := range cr.Status.Nodes {
		recorded[node.Name] = node
	}
	return recorded
}

// nodeStatuses rebuilds status.nodes from what was rendered, sorted by name so
// a pass that changed nothing produces a byte-identical status and therefore no
// write.
//
// configHash is carried from the previous entry when it has one, because it
// records what a node has applied rather than what was rendered for it. A node
// seen for the first time is the exception: its first entry is applied by the
// init container before ovn-controller starts, so the hash counts as applied
// straight away. fabric records whether the node may carry fabric devices. It
// is carried too, and goes up from the pass that renders an assignment for the
// node: from then on the entry is in the ConfigMap, and the fabric-node init
// container, or an apply Job that later fails or is superseded, may create the
// devices before any Job succeeds. Only the maintenance step takes it down,
// once the Job that ran the teardown has succeeded. gatewayEvacuated is carried
// because it is the evacuation Job's finding rather than this step's.
func nodeStatuses(cr *ovnv1alpha1.OVNChassis, entries renderedNodes) []ovnv1alpha1.OVNChassisNodeStatus {
	recorded := recordedNodes(cr)

	statuses := make([]ovnv1alpha1.OVNChassisNodeStatus, 0, len(entries))
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		previous := recorded[name]
		configHash, fabric := previous.ConfigHash, previous.Fabric || entry.fabric != nil
		if configHash == "" {
			configHash, fabric = entry.hash(), entry.fabric != nil
		}
		statuses = append(statuses, ovnv1alpha1.OVNChassisNodeStatus{
			Name:             name,
			SystemID:         entry.systemID,
			Gateway:          entry.gateway,
			ConfigHash:       configHash,
			GatewayEvacuated: previous.GatewayEvacuated,
			Fabric:           fabric,
			Leaving:          entry.leaving,
		})
	}
	return statuses
}

// fabricNodeRows indexes spec.fabric.nodes by node name. A nil block has no
// rows.
func fabricNodeRows(fabric *ovnv1alpha1.OVNFabricSpec) map[string]ovnv1alpha1.OVNFabricNode {
	if fabric == nil {
		return nil
	}
	rows := make(map[string]ovnv1alpha1.OVNFabricNode, len(fabric.Nodes))
	for _, row := range fabric.Nodes {
		rows[row.Name] = row
	}
	return rows
}

// renderNodeFabric renders the fabric assignment of the node row describes. It
// returns nil when a loopback does not parse as an address of its family, or
// carries a zone: the loopbacks are printed into the file the node sources, so
// only an address netip parsed and printed again may reach it. The schema
// formats reject such a value at admission, so a nil here leaves a node
// unattached rather than failing the pass.
//
// The Neutron attachment is rendered when spec.fabric.providerPhysicalNetwork
// names an entry of mappings, which the webhook requires; a name no entry
// carries renders no attachment.
func renderNodeFabric(fabric *ovnv1alpha1.OVNFabricSpec, mappings []ovnv1alpha1.OVNBridgeMapping,
	row ovnv1alpha1.OVNFabricNode,
) *nodeFabric {
	v4, err := netip.ParseAddr(row.LoopbackIPv4)
	if err != nil || !v4.Is4() {
		return nil
	}
	v6, err := netip.ParseAddr(row.LoopbackIPv6)
	if err != nil || !v6.Is6() || v6.Is4In6() || v6.Zone() != "" {
		return nil
	}
	uplinks := make([]string, 0, len(fabric.Uplinks))
	peers := make([]string, 0, len(fabric.Uplinks))
	for _, uplink := range fabric.Uplinks {
		uplinks = append(uplinks, uplink.Interface+":"+uplink.Bridge)
		peers = append(peers, uplink.Bridge+":"+uplink.Bridge)
	}
	rendered := &nodeFabric{
		vrf:        fabric.VRF.Name,
		table:      fabric.VRF.Table,
		mtu:        fabric.MTU,
		uplinks:    strings.Join(uplinks, ","),
		loopbackV4: v4.String(),
		loopbackV6: v6.String(),
	}
	if fabric.ProviderPhysicalNetwork != "" {
		for _, m := range mappings {
			if m.PhysicalNetwork == fabric.ProviderPhysicalNetwork {
				rendered.interconnectBridge = m.Bridge
				rendered.peerBridgeMappings = strings.Join(peers, ",")
				break
			}
		}
	}
	return rendered
}

// renderBridgeMappings renders spec.bridgeMappings into the comma-separated
// physnet:bridge list ovn-controller reads from ovn-bridge-mappings. Spec order
// is kept, because that is the order an operator reading the node's external_ids
// back expects to find.
func renderBridgeMappings(mappings []ovnv1alpha1.OVNBridgeMapping) string {
	rendered := make([]string, 0, len(mappings))
	for _, mapping := range mappings {
		rendered = append(rendered, mapping.PhysicalNetwork+":"+mapping.Bridge)
	}
	return strings.Join(rendered, ",")
}

// ensureNodeConfigMaps applies the two ConfigMaps the chassis pods mount.
func (r *OVNChassisReconciler) ensureNodeConfigMaps(ctx context.Context, children client.Client,
	cr *ovnv1alpha1.OVNChassis, entries renderedNodes,
) error {
	for _, cm := range []*corev1.ConfigMap{nodesConfigMap(cr, entries), chassisScriptsConfigMap(cr)} {
		if err := apply.EnsureObject(ctx, children, r.Scheme, cr, cm, apply.FieldManager); err != nil {
			return fmt.Errorf("ensuring %s ConfigMap: %w", cm.Name, err)
		}
	}
	return nil
}

// nodesConfigMap builds the ConfigMap the chassis pods mount, one key per node.
// One object serves every node of this CR: the pod on a node reads the file
// named after it and ignores the rest, and a ConfigMap per node would multiply
// the objects the operator applies by the size of the cluster.
func nodesConfigMap(cr *ovnv1alpha1.OVNChassis, entries renderedNodes) *corev1.ConfigMap {
	data := make(map[string]string, len(entries))
	for name, entry := range entries {
		data[name] = entry.render()
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      chassisNodesName(cr),
			Namespace: cr.Namespace,
			Labels:    naming.ComponentLabels(chassisAppName, cr.Name, componentNodes),
		},
		Data: data,
	}
}

// chassisScriptsConfigMap builds the ConfigMap holding the scripts the chassis
// containers and the maintenance Jobs run. The Jobs share it with the pods
// rather than carrying their own copy, so the script that deregisters a chassis
// cannot drift from the one that registered it.
func chassisScriptsConfigMap(cr *ovnv1alpha1.OVNChassis) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      chassisScriptsName(cr),
			Namespace: cr.Namespace,
			Labels:    naming.ComponentLabels(chassisAppName, cr.Name, componentChassisScripts),
		},
		Data: map[string]string{
			hostPrepareScriptKey: hostPrepareScript,
			applyNodeScriptKey:   applyNodeScript,
			runOVSDBScriptKey:    runOVSDBScript,
			runVswitchdScriptKey: runVswitchdScript,
			evacuateScriptKey:    evacuateScript,
			chassisDelScriptKey:  chassisDelScript,
			fabricNodeScriptKey:  fabricNodeScript,
			routeProbeScriptKey:  routeProbeScript,
		},
	}
}

// chassisNodesName names the ConfigMap carrying the per-node values.
func chassisNodesName(cr *ovnv1alpha1.OVNChassis) string {
	return cr.Name + "-" + componentNodes
}

// chassisScriptsName names the ConfigMap carrying the scripts. The suffix names
// the CR kind rather than only the component, so a chassis and a central of the
// same name keep separate scripts ConfigMaps in one namespace.
func chassisScriptsName(cr *ovnv1alpha1.OVNChassis) string {
	return cr.Name + "-chassis-" + componentChassisScripts
}
