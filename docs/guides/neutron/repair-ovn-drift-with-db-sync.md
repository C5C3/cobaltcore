---
title: Repair OVN Drift with db-sync
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# How-to: Repair OVN Drift with db-sync

Neutron holds the networks, subnets and ports it was asked for; the OVN
Northbound database holds the logical model the ML2/OVN mechanism driver wrote
for them. A restore, a manual edit or a partial outage can leave the two
disagreeing. `neutron-ovn-db-sync-util` walks both and reports the difference,
or rewrites the Northbound side to match.

`spec.ovnDBSync` on a `Neutron` is what schedules that utility as a CronJob.
This guide turns it on in its reporting mode, runs it once by hand, reads the
report, and switches to `repair` for a single run.

The figure shows the Northbound database with everything that writes to it: the
ML2/OVN driver in the API, the maintenance worker, and the CronJob this guide
schedules.

![What one OVNCentral runs and who talks to it. The Northbound database {central}-nb and the Southbound database {central}-sb are Raft clusters of three members each by default. northd reads the Northbound database and writes the flows into the Southbound database. A relay in front of the Southbound database exists only with spec.relay. A CronJob backs both databases up, and cert-manager issues a server certificate per database, one for the relay and one client certificate from the ClusterIssuer that spec.tls.issuerRef names. On the Neutron side the API with its ML2/OVN driver, the maintenance worker and the periodic workers hold both connections, and the optional CronJob {neutron}-ovn-db-sync compares the Northbound database with the Neutron database or rewrites it. After spec.bgp is removed, the Job {neutron}-bgp-cleanup deletes the rows of the ovn-bgp plugin from the Northbound database. On every chassis node ovn-controller registers the chassis in the Southbound database and reads its flows there, and the metadata agent watches the Southbound database and writes its Chassis_Private row; with spec.bgp it also reads the routers of the ovn-bgp plugin from the Northbound database. Two Jobs of an OVNChassis write as well: the evacuation removes gateway bindings from the Northbound database, and the chassis deletion removes the chassis row from the Southbound database. Only ovn-controller is pointed at the relay; every other client dials the database members.](../../diagrams/compute-ovn-control-plane.svg)

## Prerequisites

::: info Devstack
This guide is written against the **[Quick Start (ControlPlane)](../../quick-start-controlplane.md)** devstack. Stand it up first:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true make deploy-infra
```

Follow that tutorial through to the **Create a first network** check in its
Step 7, so the projected `Neutron` `controlplane-neutron` is Ready in the
`openstack` namespace and its logical model holds something worth comparing.
:::

The `OVNCentral` `controlplane-ovn` must be reachable from the Neutron pods.
The sync utility reads the same two config files as the API pods, so it also
needs access to the configured Northbound address.

## Steps

### 1. Turn the comparison on

::: warning `spec.ovnDBSync` is yours to set and yours to revert
The c5c3-operator projects `controlplane-neutron` through a server-side apply of
the fields it sets, and `spec.ovnDBSync` is not among them: the `ControlPlane`
CRD carries no field for the schedule, and the projection leaves the child's own
value alone (see
[ServiceNeutronSpec](../../reference/c5c3/controlplane-crd.md#serviceneutronspec)).
The controller does not overwrite this field, so the patch remains until you
remove it.

```bash
kubectl patch neutron controlplane-neutron -n openstack --type merge \
  -p '{"spec":{"ovnDBSync":{"syncMode":"log","suspend":true}}}'
```

Undo it with the matching removal when you are done:

```bash
kubectl patch neutron controlplane-neutron -n openstack --type json \
  -p '[{"op":"remove","path":"/spec/ovnDBSync"}]'
```
:::

`syncMode: log` reports and changes nothing. `suspend: true` keeps the schedule
from starting new runs while you drive the comparisons yourself. Suspending the
CronJob does not stop a Job that already started, so wait for any active sync Job
to finish before proceeding. An unset `schedule` resolves to the hourly default
at reconcile time.

The operator projects the CronJob under the CR's name plus the sync suffix:

```bash
kubectl get cronjob controlplane-neutron-ovn-db-sync -n openstack
kubectl wait --for=jsonpath='{.spec.suspend}'=true \
  cronjob/controlplane-neutron-ovn-db-sync -n openstack --timeout=2m
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="OVNDBSyncReady")].reason}'=OVNDBSyncSuspended \
  neutron/controlplane-neutron -n openstack --timeout=2m
kubectl get jobs -n openstack \
  -l app.kubernetes.io/instance=controlplane-neutron,app.kubernetes.io/component=ovn-db-sync
```

Check the `ACTIVE` column and wait for any sync Job that is still running to
finish.

### 2. Run it once by hand

Creating a Job from the CronJob runs the pod template the schedule would have
run:

```bash
kubectl create job controlplane-neutron-ovn-db-sync-manual \
  --from=cronjob/controlplane-neutron-ovn-db-sync -n openstack
kubectl wait --for=condition=complete -n openstack \
  job/controlplane-neutron-ovn-db-sync-manual --timeout=10m
```

A Job created this way carries the sync labels but no controller reference back
to the CronJob. The operator reports only on Jobs the CronJob controls, so this
manual run does not change `OVNDBSyncReady`.

### 3. Read the report

Check the log for the comparison result. In `log` mode, the utility exits 0
whether or not the databases agree:

```bash
kubectl logs job/controlplane-neutron-ovn-db-sync-manual -n openstack
```

Look for the lines that name an object and the side it is missing from:

```text
Network found in OVN NB DB but not in Neutron, network_id=<uuid>
```

A run that finds nothing prints no such line.

### 4. Repair, for a run you intend

`repair` mode deletes every Northbound object the Neutron database cannot
account for and creates the ones Neutron has that OVN lacks. Nothing replays
those deletions for you, so take a Northbound snapshot before the run. The
report you read in Step 3 came from an earlier run, and the database keeps
moving between the two:

```bash
kubectl create job controlplane-ovn-backup-prerepair \
  --from=cronjob/controlplane-ovn-backup -n openstack
kubectl wait --for=condition=complete -n openstack \
  job/controlplane-ovn-backup-prerepair --timeout=5m
```

[Restore an OVN Database Snapshot](../ovn/restore-an-ovn-database-snapshot.md)
is the way back if the run deletes more than the report led you to expect.

Switch to `repair` only once you have read a report you agree with. The mode is
baked into the CronJob's pod template, and the patch reaches that template only
on the operator's next reconcile, so wait for the projection before you create a
Job from it. `kubectl create job --from=cronjob/...` copies whatever template is
on the CronJob at that instant:

```bash
kubectl patch neutron controlplane-neutron -n openstack --type merge \
  -p '{"spec":{"ovnDBSync":{"syncMode":"repair"}}}'

kubectl wait --for=jsonpath='{.spec.jobTemplate.spec.template.spec.containers[0].command[-1]}'=repair \
  cronjob/controlplane-neutron-ovn-db-sync -n openstack --timeout=2m
```

Then repeat Steps 2 and 3 with a fresh Job name, using it in the create, wait,
and log commands. Set `syncMode` back to `log` and wait until the CronJob
template reflects it. For a one-time repair, leave `suspend: true` or remove
`spec.ovnDBSync` with the Step 1 command. To resume hourly comparisons, set
`suspend: false` only after the `log` template is in place; otherwise hourly
runs in `repair` mode can rewrite the logical model unattended.

### 5. Read the condition

`OVNDBSyncReady` reports Job outcomes, never drift:

| Reason | What it says |
| --- | --- |
| `OVNDBSyncNotRequired` | `spec.ovnDBSync` is unset, so no CronJob exists |
| `OVNDBSyncScheduled` | The CronJob is projected and not suspended; its latest CronJob-controlled terminal run (if any) did not fail |
| `OVNDBSyncSuspended` | The schedule is paused; the message names the mode it resumes in |
| `OVNDBSyncJobFailed` | The newest run the CronJob controls failed |

```bash
kubectl get neutron controlplane-neutron -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="OVNDBSyncReady")].reason}'
```

On a failure the condition message and the Warning event both name one line to
look for in the pod log:

```text
Could not retrieve schema from <address>
```

It means the Northbound at that address was unreachable. The two databases were
never compared, so nothing about their agreement follows from that run.

## When to run it

The obvious moment is after a Northbound restore. The replay brings back the
model as of the snapshot, while Neutron's own database kept moving, so the two
disagree wherever anything changed since. Take the report first:
[Restore an OVN Database Snapshot](../ovn/restore-an-ovn-database-snapshot.md)
ends by pointing here for that pass.

The other moments are the same shape: after someone has edited the Northbound
database directly, and after an outage that interrupted the mechanism driver
mid-write.

## See also

- [ovnDBSync](../../reference/neutron/neutron-crd.md#ovndbsync): the field, the
  two modes, and the CronJob's concurrency and deadline settings.
- [reconcileOVNDBSync](../../reference/neutron/neutron-reconciler.md#reconcileovndbsync):
  how the operator picks the run it reports on.
- [Controller events](../../reference/neutron/neutron-events.md): the
  `OVNDBSyncJobFailed` event and the field selector to watch it with.

## Tested by

The flow above mirrors the following end-to-end suite, which brings a Neutron up
with a suspended `repair` schedule, puts a logical switch in the Northbound
database that Neutron knows nothing about, runs the CronJob's pod template once,
and reads the switch back:

```bash
chainsaw test --test-dir tests/e2e/neutron/ovn-db-sync-repair
```

The suite proves the deletion direction of `repair` mode without deploying
Keystone. It drives the Northbound database directly, so it does not assert
drift on the Neutron `openstack` side.

::: details The Neutron the suite applies
The suite shares the `openstack` namespace with every other neutron suite, so
its CR is isolation-named (`neutron-dbsync` on the schema `neutron_dbsync`)
where the walkthrough above uses the `controlplane-neutron` name the devstack
produces. Its `spec.ovnDBSync` is the block Step 1 patches in, already switched
to the mode Step 4 reaches.

<<< ../../../tests/e2e/neutron/ovn-db-sync-repair/02-neutron-cr.yaml#neutron-cr
:::
