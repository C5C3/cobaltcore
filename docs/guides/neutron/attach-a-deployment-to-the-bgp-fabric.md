---
title: Attach a Deployment to the BGP Fabric
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Attach a Deployment to the BGP Fabric

A chassis on the BGP fabric announces what OVN installs in its `ovnvrf<id>`
routing tables, and OVN installs nothing there until Neutron builds routers that
carry the floating IPs. Neutron's `ovn-bgp` service plugin builds those routers.
The `ovn-bgp` extension of `neutron-ovn-agent` steers the packets the leaves send
for those addresses from the peer bridges into OVN. Three settings switch both
on: a field on the `OVNChassis`, a block on the `NeutronMetadataAgent`, and a
block on the Neutron service of the `ControlPlane`.

This guide sets the three in that order, gives a port a floating IP, finds the
address at the node's BGP speaker, and removes the settings again in the reverse
order.

## Prerequisites

::: info Devstack
This guide is written against the **[Quick Start (ControlPlane)](../../quick-start-controlplane.md)** devstack. Stand it up first:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true WITH_OVN_KERNEL_MODULES=true WITH_FRR_K8S=true make deploy-infra
```

Follow that tutorial through to the **Create a first network** check in its
Step 7, with `openStackRelease: "2026.2"` in its Step 4 manifest, so the
`ControlPlane` `controlplane` runs its projected `controlplane-neutron` Neutron
child at 2026.2 in the `openstack` namespace. The plugin and the agent extension
exist from 2026.2 on.
:::

On a ControlPlane deployment, the `controlplane-neutron` Neutron CR is
**projected** by the c5c3-operator, so a setting made directly on the child is
reverted on the next reconcile. This guide sets the Neutron half on the
`ControlPlane` CR and lets the operator project it down. The
[Standalone Neutron](#standalone-neutron-without-a-controlplane) section changes
a Neutron CR you own instead. The chassis half needs the `OVNChassis`
`controlplane-chassis` of the [label guide](../ovn/label-a-chassis-node.md) on a
node its Step 3 promoted to a gateway, because the router's gateway port binds
only to a chassis that announces `enable-chassis-as-gw`. The chassis also maps
`physnet1` to `br-ex`, as Step 1 of
[Create a Provider Network](./create-a-provider-network.md) does, and carries a
[`spec.fabric`](../../reference/ovn/ovn-chassis-crd.md#ovnfabricspec) block whose
node peers with the leaves through the
[BGP node substrate](../../reference/networking/bgp-node-substrate.md) the flag
above installs. A kind node has no uplinks and no leaves: the suite under
[Tested by](#tested-by) creates two FRR Pods in place of the leaf pair, and its
chassis is a complete example of the block.

## Steps

### 1. Check the chassis

```bash
NODE="$(kubectl get nodes -l openstack.c5c3.io/gateway=true \
  -o jsonpath='{.items[0].metadata.name}')"
echo "$NODE"
kubectl get ovnchassis controlplane-chassis -n openstack -o jsonpath='{.spec.bridgeMappings}{"\n"}{.spec.fabric.advertiseVRFIDs} {.spec.fabric.learnVRFIDs}{"\n"}{.spec.fabric.announceableRanges}{"\n"}'
kubectl wait ovnchassis/controlplane-chassis -n openstack \
  --for=condition=Ready --timeout=5m
```

Confirm the node name, a mapping of `physnet1` onto `br-ex`, the VRF ids
`[42] [10]`, and announceable ranges that contain `198.51.100.0/24`, the provider
subnet of Step 5.

The plugin puts its main router into VRF 42 and the per-chassis routers into
VRF 10, unless the Neutron block of Step 4 names other ids. `ovn-controller`
installs a router's routes into `ovnvrf<id>`. The main router's id therefore
belongs in `spec.fabric.advertiseVRFIDs`, the VRFs whose routes the node
announces, and the per-chassis id in `spec.fabric.learnVRFIDs`, the VRFs that
learn the leaf defaults. Each id goes into one list only: the chassis webhook
refuses an id in both with "a VRF id is either advertised from or learned into,
not both". The node's outbound prefix lists permit its loopbacks and
`spec.fabric.announceableRanges` and nothing else, so a floating IP outside
those ranges never leaves the node.

### 2. Name the provider network on the chassis

```bash
kubectl patch ovnchassis controlplane-chassis -n openstack --type merge \
  -p '{"spec":{"fabric":{"providerPhysicalNetwork":"physnet1"}}}'
```

Nothing projects an `OVNChassis`, so the field stands until you change it. It
names the `spec.bridgeMappings` entry of the one flat provider network the
plugin supports. The webhook refuses a name that no mapping carries, a mapping
whose bridge is an uplink bridge, and a physical network that carries the name
of an uplink bridge.

On every node with a row in `spec.fabric.nodes`, the operator then maps each
peer bridge under its own name and writes the two keys the agent extension
reads. The per-node apply can take a short time:

```bash
DS=ds/controlplane-chassis-ovs
kubectl exec "$DS" -n openstack -c ovsdb-server -- \
  ovs-vsctl --timeout=15 get open . external_ids:ovn-bridge-mappings \
  external_ids:neutron-bgp-interconnect-bridge external_ids:neutron-bgp-peer-bridges
```

Repeat the check until the three values read
`physnet1:br-ex,br-fab1:br-fab1,br-fab2:br-fab2`, `br-ex` and `br-fab1,br-fab2`
for uplink bridges named `br-fab1` and `br-fab2`. `ovs-vsctl` may print them in
quotes. The [node contract](../../reference/ovn/ovn-chassis-crd.md#node-contract)
lists every key the operator writes.

### 3. Run the agent with the ovn-bgp extension

The devstack runs no agent on the chassis yet, so create one with the block.
Where the chassis already has an agent, add `bgp: {}` to its spec instead. The
change rolls its DaemonSet, and every pod restarts as `neutron-ovn-agent`.

```bash
kubectl apply -f - <<'EOF'
apiVersion: neutron.openstack.c5c3.io/v1alpha1
kind: NeutronMetadataAgent
metadata:
  name: controlplane-agent
  namespace: openstack
spec:
  openStackRelease: "2026.2"
  image:
    repository: ghcr.io/c5c3/neutron
    tag: "2026.2"
  chassisRef:
    name: controlplane-chassis
  bgp: {}
EOF
kubectl wait neutronmetadataagent/controlplane-agent -n openstack \
  --for=condition=Ready --timeout=10m
kubectl get ds controlplane-agent-metadata-agent -n openstack \
  -o jsonpath='{.spec.template.spec.containers[?(@.name=="metadata-agent")].command[0]}{"\n"}'
```

The last command prints `neutron-ovn-agent`. With `spec.bgp` the container runs
`neutron-ovn-agent` with the `metadata` and `ovn-bgp` extensions in place of
`neutron-ovn-metadata-agent`. An agent with the block waits at
`ChassisReady=False` with reason `ChassisNotAttachedToFabric` while its chassis
sets no `providerPhysicalNetwork`, which is why Step 2 comes first. The manifest
leaves `spec.novaMetadata` out: it wires the metadata proxy to Nova and plays no
part in the fabric (see the
[NeutronMetadataAgent CRD](../../reference/neutron/neutron-metadata-agent-crd.md#bgp)).

With `spec.bgp` the agent pods also open the Northbound database, with the
client certificate of the chassis that their Southbound connection already
uses. The Northbound database enforces no OVN RBAC, so the certificate grants
write access to the whole logical network of the deployment from every node
the agent runs on. The upstream extension needs that access to read the
plugin's routers. Give the nodes of such an agent the trust you give a
Northbound client of the control plane. An agent on a compute cluster reaches
the Northbound database only when the `OVNCentral` sets
`spec.northbound.externallyReachable`.

The agent process opens the metadata proxy socket only once it reaches the
Northbound database. An agent pod that starts while that database is
unreachable, after a node reboot or during a DaemonSet roll, stays unready and
serves no metadata on its node until the database answers: instances booted
there get no SSH keys and no user data. Without `spec.bgp` metadata needs the
Southbound database alone. The DaemonSet replaces one pod at a time, so an
outage during a roll stops the roll at the first node instead of taking
metadata off every node.

### 4. Enable the plugin on the ControlPlane

```bash
kubectl patch controlplane controlplane -n openstack --type merge \
  -p '{"spec":{"services":{"neutron":{"bgp":{},"mtu":{"physicalNetwork":9000,"nodeNetwork":1500}}}}}'
kubectl wait neutron/controlplane-neutron -n openstack \
  --for=jsonpath='{.status.conditions[?(@.type=="BGPReady")].reason}'=BGPPluginEnabled \
  --timeout=10m
```

The empty `bgp` block takes the VRF ids 42 and 10 that Step 1 checked. The
webhook admits it from `openStackRelease` 2026.2 on, only together with both
`mtu` fields, and only with two different ids. The
[ControlPlane CRD](../../reference/c5c3/controlplane-crd.md#serviceneutronspec)
lists the fields and the messages.

`mtu.physicalNetwork` is the MTU of the flat provider network, 9000 under the
[fabric contract](../../reference/networking/bgp-fabric-contract.md#mtu) and the
default of the chassis's `spec.fabric.mtu`. `mtu.nodeNetwork` is the MTU of the
node network the Geneve tunnels run over: 1500 on a kind node, and elsewhere
the MTU of the interface that carries the node's `ovn-encap-ip`. Over an IPv4
node network Neutron gives a Geneve network that MTU less 58 bytes, 1442 here.

The API and worker pods roll to a configuration that loads
`service_plugins = ovn-router,ovn-bgp` and carries a `[bgp]` section, and the
plugin creates its routers in the Northbound database: `bgp-lr-main` and one
per chassis. From then on the node announces their routes. Neutron goes last for
that reason: the node keys and the agent are already in place to deliver the
packets the leaves send for them.

### 5. Create the networks and a router

```bash
openstack --insecure network create --external \
  --provider-network-type flat --provider-physical-network physnet1 provider
openstack --insecure subnet create --network provider \
  --subnet-range 198.51.100.0/24 --gateway 198.51.100.1 \
  --allocation-pool start=198.51.100.10,end=198.51.100.200 \
  --dhcp provider-subnet
openstack --insecure network create tenant
openstack --insecure subnet create --network tenant \
  --subnet-range 10.120.0.0/24 tenant-subnet
openstack --insecure router create tenant-router
openstack --insecure router set --external-gateway provider tenant-router
openstack --insecure router add subnet tenant-router tenant-subnet
openstack --insecure network show provider -c mtu -f value
openstack --insecure network show tenant -c mtu -f value
```

The two MTUs read `9000` and `1442`. The provider subnet keeps DHCP enabled,
unlike the subnet of [Create a Provider Network](./create-a-provider-network.md):
the plugin reads the gateway address for its interconnect port from the
subnet's DHCP options, and with DHCP disabled nothing answers on the announced
addresses.
The range is the RFC 5737 documentation block, so it collides with nothing on
your host.

While the plugin is loaded, Neutron refuses a second flat network and any VLAN
network with HTTP 400, as the provider network clause of the
[fabric contract](../../reference/networking/bgp-fabric-contract.md#provider-networks)
describes.

### 6. Give a port a floating IP

Create a port on the tenant network, bound to the node, and claim it on
`br-int` the way [Create a Provider Network](./create-a-provider-network.md)
claims its port:

```bash
openstack --insecure port create --network tenant --host "$NODE" vm0
PORT_ID=$(openstack --insecure port show vm0 -f value -c id)
kubectl exec "$DS" -n openstack -c ovsdb-server -- \
  ovs-vsctl --may-exist add-port br-int vm0 \
  -- set Interface vm0 type=internal external_ids:iface-id="$PORT_ID"
openstack --insecure port show vm0 -c status -f value
```

Repeat the last command until the status is `ACTIVE`, then give the port a
floating IP from the provider network:

```bash
FIP=$(openstack --insecure floating ip create --port vm0 provider \
  -f value -c floating_ip_address)
echo "$FIP"
```

## Verification

Neutron lists the agent on the node as alive:

```bash
openstack --insecure network agent list --host "$NODE" \
  -c "Agent Type" -c Alive -c Binary
```

Expect `OVN Neutron agent` with the binary `neutron-ovn-agent`.

The main router's VRF on the node holds a host route for the floating IP and
one for the router's gateway address:

```bash
kubectl exec "$DS" -n openstack -c ovsdb-server -- ip route show table 42
```

The node's BGP speaker carries the floating IP in the fabric VRF and advertises
it to its peers:

```bash
FRR_POD="$(kubectl get pods -n frr-k8s-system -l app.kubernetes.io/component=frr-k8s \
  --field-selector spec.nodeName="$NODE" -o name)"
kubectl exec -n frr-k8s-system "$FRR_POD" -c frr -- \
  vtysh -c "show bgp vrf fabric ipv4 unicast ${FIP}/32"
```

`fabric` is the default of `spec.fabric.vrf.name`. On each leaf the address is
a `/32` with the node's ASN as its AS path. A ping from a leaf needs an instance
behind the port; the suite under [Tested by](#tested-by) binds the port in a
network namespace and gets every ping from both peers answered.

## Detach from the fabric

Remove the three settings in the reverse order: Neutron, then the agent, then
the chassis. While the plugin's routers exist, the node announces their routes,
and the chassis keys and the agent's flows are what deliver the packets the
leaves send for them. Removing the chassis field first resets the flows on
`br-ex` and the peer bridges and drops every floating IP, while the routes stay
announced.

Take the block off the ControlPlane, and wait until the operator has removed the
plugin's rows:

```bash
kubectl patch controlplane controlplane -n openstack --type json \
  -p '[{"op":"remove","path":"/spec/services/neutron/bgp"}]'
kubectl wait neutron/controlplane-neutron -n openstack \
  --for=jsonpath='{.status.conditions[?(@.type=="BGPReady")].reason}'=BGPNotRequired \
  --timeout=15m
kubectl get events -n openstack --field-selector reason=BGPTopologyRemoved
```

The API and worker pods roll to a configuration without the plugin, and
`BGPReady` reports `BGPCleanupPending` while a pod of the old configuration
runs. Then the Job `controlplane-neutron-bgp-cleanup` removes the routers,
switches, ports and HA chassis groups the plugin created from the Northbound
database, under `BGPCleanupRunning`. `status.bgpTopologyPresent` turns `false`,
and the event records the removal. `ovn-controller` then withdraws the routes,
and of the node's host routes the leaves keep only its loopbacks. Under `BGPCleanupFailed` the
rows stay and the routes stay announced: the Job's pod log names the cause, and
deleting the Job runs it again. The networks, the router and the floating IP
stay in Neutron, and `mtu` stays, because it does not depend on the plugin.

Switch the agent back to `neutron-ovn-metadata-agent`:

```bash
kubectl patch neutronmetadataagent controlplane-agent -n openstack --type json \
  -p '[{"op":"remove","path":"/spec/bgp"}]'
kubectl rollout status ds/controlplane-agent-metadata-agent -n openstack --timeout=10m
```

Then remove the field from the chassis, and read the mapping and the flows of
`br-ex` back:

```bash
kubectl patch ovnchassis controlplane-chassis -n openstack --type json \
  -p '[{"op":"remove","path":"/spec/fabric/providerPhysicalNetwork"}]'
kubectl exec "$DS" -n openstack -c ovsdb-server -- \
  ovs-vsctl --timeout=15 get open . external_ids:ovn-bridge-mappings
kubectl exec "$DS" -n openstack -c ovsdb-server -- \
  ovs-ofctl --no-stats dump-flows br-ex
```

Repeat the checks until the mapping reads `physnet1:br-ex` again and `br-ex`
holds the one flow `priority=0 actions=NORMAL`. The operator removes both
`neutron-bgp-*` keys and, 6 seconds later, resets the flow table of `br-ex`
and of every peer bridge to that flow.

The reset runs once, when the field goes, and an agent that still runs the
`ovn-bgp` extension at that moment can write its flows back. If the chassis
field went before the agent's block, add `providerPhysicalNetwork: physnet1`
back and remove it again once the agent runs `neutron-ovn-metadata-agent`.

## Standalone Neutron, without a ControlPlane

Without a ControlPlane, set the two blocks on the Neutron CR you own. The
example uses the name `neutron`; replace it with the name of your CR. The CR
needs `spec.openStackRelease` 2026.2 or later, and the webhook applies the same
three rules to `spec.bgp` as the ControlPlane's:

```bash
kubectl patch neutron neutron -n openstack --type merge \
  -p '{"spec":{"bgp":{},"mtu":{"physicalNetwork":9000,"nodeNetwork":1500}}}'
kubectl wait neutron/neutron -n openstack \
  --for=jsonpath='{.status.conditions[?(@.type=="BGPReady")].reason}'=BGPPluginEnabled \
  --timeout=10m
```

The chassis and agent steps stay as above, and so does the order. The detach
removes `spec.bgp` from the CR first, and the cleanup Job is then named
`neutron-bgp-cleanup`:

```bash
kubectl patch neutron neutron -n openstack --type json \
  -p '[{"op":"remove","path":"/spec/bgp"}]'
kubectl wait neutron/neutron -n openstack \
  --for=jsonpath='{.status.conditions[?(@.type=="BGPReady")].reason}'=BGPNotRequired \
  --timeout=15m
```

The [Neutron CRD](../../reference/neutron/neutron-crd.md#neutronbgpspec)
describes both blocks.

## See also

- [BGP Fabric Contract](../../reference/networking/bgp-fabric-contract.md): what
  the leaves accept from the nodes, the MTUs, and the one flat provider network.
- [OVN Dynamic Routing](../../reference/networking/ovn-dynamic-routing.md): the
  router options the plugin sets and what `ovn-controller` does with them.
- [OVNChassis CRD](../../reference/ovn/ovn-chassis-crd.md#ovnfabricspec):
  `spec.fabric`, `providerPhysicalNetwork` and the flow reset.
- [NeutronMetadataAgent CRD](../../reference/neutron/neutron-metadata-agent-crd.md#bgp):
  what `spec.bgp` changes in the agent's DaemonSet.
- [Neutron Reconciler](../../reference/neutron/neutron-reconciler.md#reconcilebgpcleanup):
  the cleanup step of the detach.

## Tested by

The flow above mirrors the following end-to-end suite. It peers a chassis with
two FRR Pods in place of a leaf pair, applies the agent before the chassis field
and sees it held at `ChassisNotAttachedToFabric`, enables the plugin on a
standalone Neutron, creates the networks of Step 5, binds a port in a network
namespace and gets its floating IP answered from both peers, checks the refused
networks, kills `ovs-vswitchd` and gets the floating IP answered again, runs the
OVN BGP API tests of neutron-tempest-plugin, and detaches in the order above. It
needs a two-worker kind cluster with frr-k8s, and `make e2e-ovn-overlay` runs it
with its preflights:

```bash
chainsaw test --test-dir tests/e2e-ovn-overlay/neutron-bgp-floating-ip
```

The suite does not go through a ControlPlane. The c5c3-operator's unit tests
cover the projection of `bgp` and `mtu` onto the child, and its rejection suite
covers the three admission rules of the block:

```bash
chainsaw test --test-dir tests/e2e/c5c3/invalid-cr
```

::: details The chassis, agent and Neutron CRs the suite applies
The suite runs beside the other OVN overlay suites, so its CRs are
isolation-named: the chassis `ovn-bgp` against the central `ovn-bgp-central`,
the agent `neutron-bgp-agent` and the Neutron `neutron-bgp`, where the
walkthrough uses `controlplane-chassis`, `controlplane-agent` and the
ControlPlane's `controlplane-neutron`. The suite replaces `NODE_NAME` with the
worker it labels, and applies the chassis without `providerPhysicalNetwork`
first, then adds the field with a second patch, as Step 2 does.

<<< ../../../tests/e2e-ovn-overlay/neutron-bgp-floating-ip/04-ovnchassis-cr.yaml#ovnchassis-cr
<<< ../../../tests/e2e-ovn-overlay/neutron-bgp-floating-ip/05-patch-provider-physical-network.yaml#provider-physical-network
<<< ../../../tests/e2e-ovn-overlay/neutron-bgp-floating-ip/06-neutronmetadataagent-cr.yaml#agent-cr
<<< ../../../tests/e2e-ovn-overlay/neutron-bgp-floating-ip/07-neutron-cr.yaml#neutron-cr
:::
