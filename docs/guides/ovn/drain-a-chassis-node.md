---
title: Drain a Chassis Node
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Drain a Chassis Node

Taking a node out of an `OVNChassis` is two label removals in a fixed order, and
the operator answers each with a per-node Job. Removing
`openstack.c5c3.io/gateway` moves the gateway bindings off the node; removing
`openstack.c5c3.io/chassis` afterwards deletes its registration from the
Southbound database and drops it out of `status.nodes`.

The order is what keeps the model consistent. An entry marked as leaving is only
ever handed to the chassis-deletion Job, so a node that loses the chassis label
first never runs an evacuation, and the gateway bindings stay pointed at a
chassis that is on its way out.

The figure shows the two databases the Jobs of this guide write to: the
evacuation removes gateway bindings from the Northbound database, and the
chassis deletion removes the registration from the Southbound database.

![What one OVNCentral runs and who talks to it. The Northbound database {central}-nb and the Southbound database {central}-sb are Raft clusters of three members each by default. northd reads the Northbound database and writes the flows into the Southbound database. A relay in front of the Southbound database exists only with spec.relay. A CronJob backs both databases up, and cert-manager issues a server certificate per database, one for the relay and one client certificate from the ClusterIssuer that spec.tls.issuerRef names. On the Neutron side the API with its ML2/OVN driver, the maintenance worker and the periodic workers hold both connections, and the optional CronJob {neutron}-ovn-db-sync compares the Northbound database with the Neutron database or rewrites it. On every chassis node ovn-controller registers the chassis in the Southbound database and reads its flows there, and the metadata agent watches the Southbound database and writes its Chassis_Private row. Two Jobs of an OVNChassis write as well: the evacuation removes gateway bindings from the Northbound database, and the chassis deletion removes the chassis row from the Southbound database. Only ovn-controller is pointed at the relay; every other client dials the database members.](../../diagrams/compute-ovn-control-plane.svg)

## Prerequisites

::: info Devstack
This guide is written against the **[Quick Start (ControlPlane)](../../quick-start-controlplane.md)** devstack. Stand it up first:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true WITH_OVN_KERNEL_MODULES=true make deploy-infra
```

Follow that tutorial through to the **Create a first network** check in its
Step 7, so the `OVNCentral` `controlplane-ovn` is Ready in the `openstack`
namespace and the `ControlPlane` `controlplane` serves the network API.
:::

1. A node labelled and registered as in
   [Label a Node as a Compute or Network Node](./label-a-chassis-node.md): the
   `OVNChassis` `controlplane-chassis` is `Ready`, the node carries both
   `openstack.c5c3.io/chassis=true` and `openstack.c5c3.io/gateway=true`, and
   `status.nodes[].gateway` reports `true` for it.
2. The same Linux host requirement that guide names: the chassis pods have to be
   running for the `apply` Job to reach the node.

The default devstack selects one node. On a cluster with several selected
nodes, set `NODE` to the specific node you want to drain; the status checks
below match that node by name.

## Steps

The maintenance Jobs are named after the node, hashed:
`{chassis}-<kind>-<8 hex>`, where the eight characters are the first four bytes
of the SHA-256 of the node name. A node name is a DNS subdomain of up to 253 characters and a Job name has
63, which is why the name is hashed. Compute the suffix once so the `kubectl
wait` calls below can address a Job by name:

```bash
kubectl get nodes -l openstack.c5c3.io/chassis=true
NODE="cobaltcore-control-plane" # replace with the node to drain
if command -v sha256sum >/dev/null 2>&1; then
  HASH="$(printf '%s' "$NODE" | sha256sum | cut -c1-8)"
else
  HASH="$(printf '%s' "$NODE" | shasum -a 256 | cut -c1-8)"
fi
echo "$NODE -> $HASH"

wait_for_chassis_job() {
  local job="$1"
  local found=
  for _ in $(seq 1 24); do
    found="$(kubectl get -n openstack --ignore-not-found -o name "job/$job")"
    if [ -n "$found" ]; then
      kubectl wait --for=condition=complete -n openstack \
        "job/$job" --timeout=5m
      return
    fi
    sleep 5
  done
  echo "Job $job was not created within 2 minutes" >&2
  return 1
}
```

Keep this shell open for the steps below; they reuse `NODE` and `HASH`.

### 1. Take the gateway role away

```bash
kubectl label node "$NODE" openstack.c5c3.io/gateway-
```

The operator creates two Jobs in this order. Wait for each Job to appear before
running its command below. If `kubectl wait` reports that a Job was not found,
run that command again after the next reconcile.

```bash
wait_for_chassis_job "controlplane-chassis-apply-${HASH}"
wait_for_chassis_job "controlplane-chassis-evacuate-${HASH}"
```

The `apply` Job re-applies the node's values, which now carry `GATEWAY=false`,
so the chassis stops announcing `enable-chassis-as-gw`. Only then does the
`evacuate` Job collect the `Gateway_Chassis` and `HA_Chassis` rows that name
this chassis and drop them out of the logical router ports and HA groups holding
them, in one `ovn-nbctl` call against the Northbound database. Running it the
other way round would have the model hand the bindings straight back to a node
that still claims the role. The Job then asks the Northbound what still names
the chassis and fails if any matching row remains, so `gatewayEvacuated` only
records a drain the database confirmed.

The drain is complete when the evacuation result reaches status:

```bash
kubectl get ovnchassis controlplane-chassis -n openstack \
  -o jsonpath="{.status.nodes[?(@.name=='$NODE')].gatewayEvacuated} {.status.nodes[?(@.name=='$NODE')].gateway}"
```

Expect `true` followed by an empty string. `status.nodes[].gateway` reports what
the node last applied, and it is held at `true` until the evacuation succeeds,
so the pair changing together confirms the drain completed. Removing the label
alone does not confirm it. Re-adding the label resets `gatewayEvacuated`, so a
re-promoted node is not treated as still drained.

### 2. Take the chassis role away

```bash
kubectl label node "$NODE" openstack.c5c3.io/chassis-
```

Wait for the chassis-deletion Job to appear, then wait for it to complete. If
`kubectl wait` reports that the Job was not found, run the command again after
the next reconcile.

```bash
kubectl wait --for=condition=complete -n openstack \
  "job/controlplane-chassis-chassis-del-${HASH}" --timeout=5m
```

The node stops matching `spec.nodeSelector`. Its entry remains in the ConfigMap
with the updated state:

```bash
kubectl get configmap controlplane-chassis-nodes -n openstack \
  -o jsonpath="{.data['$NODE']}"
```

The entry now ends in `LEAVING=true`. The Southbound registration outlives the
selection, so the `SYSTEM_ID` that has to be deregistered has to outlive it too.
Once it succeeds the operator forgets the node in both places at once, the
ConfigMap key and the status entry:

```bash
kubectl get ovnchassis controlplane-chassis -n openstack \
  -o jsonpath="{.status.nodes[?(@.name=='$NODE')].leaving} {.status.desiredNumberScheduled}"
kubectl get ovnchassis controlplane-chassis -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="MaintenanceReady")].reason}'
```

The target node's `status.nodes` entry is gone, and
`desiredNumberScheduled` has decreased by one (to `0` on the single-node
devstack). `MaintenanceReady` settles on `MaintenanceIdle`. A Job still in
flight reports `MaintenanceRunning`, which is also `True`: a rolling drain is
not an outage, so the aggregate `Ready` is not held down for it.

### What keeps forwarding meanwhile

Dropping the chassis label takes the node out of both DaemonSets, so its pods
are terminated while the workloads on it are still sending packets. The preStop
hooks are written for that moment. `ovsdb-server` and `ovs-vswitchd` run
`ovs-appctl -t /run/openvswitch/ovsdb-server.ctl exit` and
`ovs-appctl -t /run/openvswitch/ovs-vswitchd.ctl exit`, neither with
`--cleanup`: that flag tears the kernel datapath down, and the node would stop
forwarding until a replacement pod started. `ovn-controller` runs
`ovn-appctl -t /run/ovn/ovn-controller.ctl exit --restart`, which leaves the
datapath flows in place and keeps the Southbound `Chassis` row for a successor
pod to adopt, with no re-registration. The traffic on the node therefore keeps
flowing on the kernel datapath the departed pods left behind. The
`chassis-del` Job removes the Southbound registration; it does not clean up
those local datapath flows or stop forwarding from the host.

### When a maintenance Job fails

A Job that exhausts its budget (each runs with `backoffLimit: 0`, a 300-second
active deadline) is reported on the CR and raised as an event:

```bash
kubectl get events -n openstack --field-selector reason=ChassisMaintenanceJobFailed
kubectl logs -n openstack "job/controlplane-chassis-evacuate-${HASH}"
```

`MaintenanceReady` goes `False` with reason `MaintenanceJobFailed` and a message
naming the kind, the Job and the node. No error is returned to the workqueue: a
rerun under an unchanged key produces the same failure, so the operator stops
and waits for you. Fix the cause the pod logs name, usually an unreachable
database address or a Northbound row the evacuation could not remove, then
delete the failed Job:

```bash
kubectl delete job -n openstack "controlplane-chassis-evacuate-${HASH}"
```

The controller watches the Jobs it owns, so the delete wakes it, the maintenance
step finds no Job under that name, and it creates a fresh one.

## Deleting the CR is not a drain

`kubectl delete ovnchassis controlplane-chassis` removes the OVN configuration
for a node. The node remains, but its DaemonSet pods and `ovn-controller` stop
while the Southbound `Chassis` rows they registered remain, just as
deleting a Deployment leaves the rows its pods wrote. A stale row keeps claiming
the ports of workloads that have moved elsewhere. Drop the nodes out of
`spec.nodeSelector` and let the `chassis-del` Jobs run, as above, before
deleting the CR.

## See also

- [OVNChassis CRD](../../reference/ovn/ovn-chassis-crd.md): `status.nodes`, the
  Job naming convention, and the per-node `external_ids`.
- [OVN Controller Events](../../reference/ovn/ovn-events.md): the events both
  controllers emit and the field selectors to watch them with.
- [OVN Reconciler Architecture](../../reference/ovn/ovn-reconciler.md): the
  three triggers the maintenance step compares, and its condition contract.

## Tested by

The flow above mirrors the following end-to-end suite, which brings a gateway
chassis up on the one kind node, removes each label in turn, and waits on the
Jobs by their computed names. It seeds a logical router port bound to the
chassis before the drain and reads both databases back afterwards, because
`gatewayEvacuated` and the emptied `status.nodes` follow the Jobs' exit codes
and both Jobs exit 0 on a database that holds nothing for the chassis:

```bash
chainsaw test --test-dir tests/e2e/ovn/chassis-drain
```

::: details The OVNChassis the suite applies
The suite shares the `openstack` namespace with every other OVN suite, so its
CRs are isolation-named (`ovn-drain` against the central `ovn-drain-central`)
where the walkthrough above uses the `controlplane-chassis` and
`controlplane-ovn` names the devstack produces. Both selectors are the ones this
guide removes labels for.

<<< ../../../tests/e2e/ovn/chassis-drain/01-ovnchassis-cr.yaml#ovnchassis-cr
:::
