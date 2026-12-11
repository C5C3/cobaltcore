---
title: Day 2 Operations
quadrant: operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Day 2 Operations

Four operational patterns you will use most often on a running control plane:
scaling, upgrading the OpenStack release, rotating Fernet keys, and suspending
reconciliation of one service.

## Prerequisites

::: info Devstack
This guide is written against the
**[Quick Start (ControlPlane)](../quick-start-controlplane.md)** devstack. Stand
it up first:

```bash
KIND_HOST_PORT=8443 WITH_CONTROLPLANE=true make deploy-infra
```

Follow that tutorial through to its final **Verify** step, so a `ControlPlane`
CR named `controlplane` is `Ready` in the `openstack` namespace and its projected
`controlplane-keystone` Keystone child is running. Every resource name in the
examples below is one that devstack produces.
:::

::: warning The Keystone child is operator-owned
On a ControlPlane deployment the `controlplane-keystone` Keystone CR is
**projected** by the c5c3-operator. It re-asserts the projected fields
(image, database, cache, replicas, federation, policy overrides, gateway) on
every reconcile, so a setting you set directly on the child is reverted. Set
operational settings on the `ControlPlane` CR and let the operator project them
down. Where the `ControlPlane` CRD does not expose a setting, this guide points to
the [Standalone Keystone](#standalone-keystone-without-a-controlplane) section,
which drives a Keystone CR you own. See the
[ControlPlane Reconciler](../reference/c5c3/controlplane-reconciler.md) for the
full projection contract. `spec.suspend` is the exception: the ControlPlane
never projects it, so a suspend set on the child holds while the c5c3-operator
chart comes from the same release as the service operator charts.
:::

---

## Scale replicas

Set the Keystone API replica count under `spec.sizing` on the `ControlPlane` CR;
the operator projects it onto the `controlplane-keystone` child and Kubernetes
handles the rollout.

```bash
kubectl patch controlplane controlplane -n openstack \
  --type merge \
  -p '{"spec":{"sizing":{"keystone":{"api":{"replicas":5}}}}}'
```

Watch the rollout on the projected child:

```bash
kubectl rollout status deploy/controlplane-keystone -n openstack
```

Scale down the same way. The keystone-operator maintains a `PodDisruptionBudget`
named `controlplane-keystone`. Unless `spec.sizing.keystone.api.podDisruptionBudget`
sets the budget, it is sized from the child's replica count. At
`replicas > 1` it sets `minAvailable=1` so a voluntary disruption never drains
the last healthy pod; at `replicas == 1` it sets `maxUnavailable=1` instead,
allowing eviction so a node drain cannot deadlock on a
single-replica child. A set budget, such as `maxUnavailable: 1` to keep two of
three pods serving through a drain, must allow one voluntary eviction at the
new replica count, so admission rejects a scale-down below what it tolerates
until the budget changes in the same patch. See
[PodDisruptionBudgetSpec](../reference/keystone/keystone-crd.md#poddisruptionbudgetspec).

::: tip Load-driven autoscaling
`spec.sizing.keystone.api.autoscaling` projects a `HorizontalPodAutoscaler` onto
the Keystone child, which then scales between its bounds on load. The HPA needs
metrics-server, so no sizing profile sets it. See
[Advanced Configuration: Autoscaling (HPA)](./advanced-configuration.md#autoscaling-hpa).
:::

---

## Upgrade the OpenStack release

::: warning Back up the database first
**Back up the database before starting an upgrade.** Recovery from a bad upgrade
requires restoring the database because the schema migrations are not
reversible.
:::

Before you patch, make the target-release images node-local. The devstack
preloads only the `2026.1` Keystone image, while all six enabled service children
follow `spec.openStackRelease`. Pull and load the target release images into kind,
or their rollouts stall on image pulls:

```bash
RELEASE=2026.2
for operator in barbican glance horizon keystone neutron placement; do
  image="ghcr.io/c5c3/${operator}:${RELEASE}"
  docker pull "$image"
  kind load docker-image "$image" --name cobaltcore
done
```

Change `spec.openStackRelease` on the `ControlPlane` CR to the target release.
The operator projects the new image tags onto the service children and triggers
their release-specific upgrade flows. Keystone uses its
expand-migrate-contract pipeline. Its API stays available throughout because
old and new schemas coexist while data is migrated.

```bash
kubectl patch controlplane controlplane -n openstack \
  --type merge \
  -p '{"spec":{"openStackRelease":"2026.2"}}'
```

The child image tag is derived from `spec.openStackRelease` **unless**
`spec.services.keystone.image` overrides the whole image reference. An image
override pins the tag, so it must be dropped before a release upgrade takes
effect; likewise a patch-suffix build such as `2026.1-p1` is not a valid
`openStackRelease` value (the field only accepts the `YYYY.N` cadence) and is
delivered through the image override instead.

Watch the ControlPlane's driven release and the child's upgrade phases:

```bash
kubectl get controlplane controlplane -n openstack -w
```

```bash
kubectl get keystone controlplane-keystone -n openstack -w \
  -o custom-columns='NAME:.metadata.name,PHASE:.status.upgradePhase,FROM:.status.installedRelease,TO:.status.targetRelease,READY:.status.conditions[?(@.type=="Ready")].status'
```

Expected timeline on the child:

| Phase | What the operator does |
|-------|------------------------|
| `Expanding` | Runs `db_sync --expand` with the new image, adding columns/tables without dropping anything |
| `Migrating` | Runs `db_sync --migrate`, copying or transforming data into new schema elements |
| `RollingUpdate` | Updates the Deployment to the new image and waits for rollout |
| `Contracting` | Runs `db_sync --contract`, dropping old columns/tables that are no longer read |

When all four complete successfully:

- The child's `.status.installedRelease` is set to the new tag
- `.status.targetRelease` and `.status.upgradePhase` are cleared
- The ControlPlane's `.status.services[?(@.name=='keystone')].release` reports the new release. The entry reads the child's `installedRelease`, so it moves only once the child has finished the upgrade
- A `UpgradeComplete` event is emitted on the child

The figure shows the same four phases with their failure states. Its abort
arrows start at the child's own spec, which the ControlPlane owns here: lowering
`spec.openStackRelease` is rejected at admission, so
[Recovering from a bad upgrade](#recovering-from-a-bad-upgrade) describes the
way back on this path.

![The release upgrade as a state machine, in two panels. Phased upgrade, which Keystone, Glance, Cinder, Nova and Neutron share: a spec release one release ahead of installedRelease starts Expanding, and a release that does not parse, is older or skips a release is rejected with VersionParseError, DowngradeNotSupported or UpgradePathInvalid while the old image keeps running. The Database step moves the upgrade from Expanding to Migrating and on to RollingUpdate as each phase Job completes, the Deployment step moves it to Contracting once every replica runs the new image, and the Database step ends it when the contract Job completes and installedRelease becomes the target. A phase Job that used up its retries holds its phase as ExpandFailed, MigrateFailed or ContractFailed. A spec that changes to a third release holds the upgrade as UpgradeTargetChanged until it names the target again. Setting the spec back to installedRelease aborts from every phase: that is safe during Expanding, Migrating and RollingUpdate and unsafe during Contracting, where the old release would meet a contracted schema. Single pass, which Barbican and Placement run: one db-sync Job on the new image, the same rejections plus ImageReleaseMismatch, the failure state DBSyncFailed, no phases and no abort.](../diagrams/service-upgrade-phases.svg)

### Upgrade constraints

Only **sequential** upgrades are supported. `2026.1 → 2026.2` is the one step
the release floor leaves today, and a `YYYY.2 → YYYY+1.1` step such as
`2026.2 → 2027.1` is sequential too. A **downgrade** is rejected at ControlPlane
admission with `openStackRelease downgrade from "…" to "…" is not permitted;
Keystone DB migrations are not reversible`. A **skip-level** jump (e.g.
`2026.1 → 2027.1`) is admitted at the ControlPlane but surfaces as an
`UpgradePathInvalid` Warning event on the `controlplane-keystone` child, which
the keystone-operator refuses to run.

Full contract in [Keystone Upgrade Flow](../reference/keystone/keystone-upgrade-flow.md).

### Minimum supported release

This operator version supports OpenStack `2026.1` and later. Before you install
it, bring every `ControlPlane`, every service resource with
`spec.openStackRelease` (`Barbican`, `Cinder`, `Glance`, `Neutron`,
`NeutronMetadataAgent`, `Nova` and `Placement`), and every `Keystone` or
`Horizon` whose `spec.image.tag` names a release to `2026.1` or later. Run that
upgrade with the operator version you already have.

The validating webhooks reject a create, or a change of the release, below the
floor:

```text
spec.openStackRelease: Invalid value: "2025.2": must be 2026.1 or later: this operator version no longer supports OpenStack releases below 2026.1
```

An update that keeps a stored release below the floor is admitted with a
warning, so the resource stays editable:

```text
Warning: spec.openStackRelease "2025.2" is below 2026.1, the oldest OpenStack release this operator version supports; the unchanged value is admitted, but the operator renders the 2026.1 configuration for it. Set spec.openStackRelease to 2026.1 or later.
```

For `Keystone` and `Horizon` the field in both messages is `spec.image.tag`. An
image without a tag, or a tag that names no release, is not checked.

From this operator version on, the controllers render the `2026.1` launch and
paste layout for any release: Glance runs under uWSGI, and Barbican's paste file
carries the `request_id` filter. The Glance connection cap no longer accounts
for a `status.installedRelease` of `2025.2`. A `ControlPlane` left at `2025.2`
stays editable, but a service child it creates at that release is refused by
the child's webhook.

### Recovering from a bad upgrade

The upgrade pipeline is forward-only at both levels: the keystone-operator has no
`db_sync --downgrade`, and the ControlPlane webhook rejects lowering
`spec.openStackRelease`. There is therefore no in-place rollback. If a new release
is broken, recovery is to restore the database from backup and redeploy at the
restored release. Plan cut-overs around a maintenance window and a tested backup.

---

## Operator upgrade: uWSGI thread default

The service operators render four uWSGI threads per process for every API front
end whose resource sets no thread count, and a `Standard` ControlPlane sets
`max_connections=1000` on every MariaDB it owns. The operator upgrade that
brings these defaults changes running workloads in the ways below.

### Which resources move

- Every ControlPlane child moves to four threads unless
  `spec.sizing.<service>.api.threads` sets a count. The ControlPlane writes the
  count onto every child, so a direct edit of `uwsgi.threads` on a projected
  child is overwritten on its next pass.
- A standalone resource moves when it stores no `threads`. A stored count
  stays. That includes the `1` the earlier CRDs wrote into every present
  `uwsgi` block, and the `1` the earlier Nova and Cinder webhooks wrote into
  every Nova and Cinder resource. Set four threads on a standalone Nova with:

  ```bash
  kubectl patch nova <name> -n openstack --type merge \
    -p '{"spec":{"api":{"uwsgi":{"threads":4}},"metadata":{"uwsgi":{"threads":4}}}}'
  ```

  A standalone Cinder takes `{"spec":{"api":{"uwsgi":{"threads":4}}}}`.
- Every API Deployment rolls once, also where `threads` stays 1. The API
  containers get `connect_timeout=5` in their database connection parameters
  (see [Database socket timeouts](./advanced-configuration.md#database-socket-timeouts)),
  which changes their environment.

The command of a Deployment shows the count it runs:

```bash
kubectl get deployment <name> -n openstack \
  -o jsonpath='{.spec.template.spec.containers[0].command}'
```

### Cost

Each thread beyond the first adds 32Mi to the memory default of a process (see
[Resource defaults](../reference/keystone/keystone-crd.md#resource-defaults)).
A pod of two processes that sets no memory goes from 720Mi to 912Mi as request
and limit, 192Mi more, and a Glance pod from 2064Mi to 2256Mi. A `Standard`
ControlPlane runs 25 such pods: three each of the seven service APIs and of
Horizon, and one Nova metadata API. That is 4800Mi more in all.

The connection cap each service operator sizes for its database user grows with
the threads. At the default topology:

| Database user | One thread | Four threads |
| --- | --- | --- |
| Keystone | 22 | 52 |
| Barbican | 12 | 42 |
| Glance | 62 | 92 |
| Placement | 22 | 82 |
| Neutron | 102 | 132 |
| Cinder, one backend | 77 | 107 |
| Nova API database / cell database | 60 / 66 | 156 / 162 |

The four-thread caps add up to 825, far past the MariaDB default of 151 for
the whole server, which is why `Standard` sets `max_connections` to 1000.

### Pods that do not fit

The API Deployments roll with `maxSurge=1` and `maxUnavailable=0`. A new pod
that does not fit its node stays `Pending`, and the old pods keep serving until
it schedules. Free memory on the node, set a memory value in the component's
`resources`, or return the front end to one thread as shown below.

### MariaDB roll

- An owned MariaDB of a ControlPlane on `Standard` rolls once for
  `max_connections`: a Galera cluster one member at a time, a single replica
  with one restart.
- The shared `openstack-db` that `deploy/bases/infrastructure/mariadb.yaml`
  defines, and the devstack, kind and metal-stack overlays built on it, is
  adopted: the ControlPlane never writes it. The manifest carries the same
  `myCnf`, so the instance rolls once on the next Flux apply. The one-replica
  overlays restart it once, which interrupts the database of every service for
  the restart.

`SELECT @@max_connections` on each instance shows the limit it runs.

### Databases the operators do not size

No operator sets `max_connections` on these servers, so each keeps the limit
it runs, often the server default of 151:

- an external server that a ControlPlane or a standalone resource reaches
  through `database.host` (brownfield mode);
- a MariaDB that a ControlPlane adopts without owning it;
- a MariaDB that standalone resources reach through `database.clusterRef`.

The shared `openstack-db` is not among them: its manifest carries the limit
(see [MariaDB roll](#mariadb-roll)). Before the upgrade, run `SELECT @@max_connections` on each of them and raise
the limit above the sum of the four-thread caps of the users it serves (825 for
all of them at the default topology, see the table above). Past the limit,
every client of the server gets MySQL error 1040, the conductors, schedulers
and the mariadb-operator included.

In brownfield mode the operators do not size the database users either.
Before the service-operator upgrade, raise `max_user_connections` of each
brownfield user to at least the four-thread figure of its service in the table
above, more for a larger topology. A process past the cap gets MySQL error
1226: a pod fails at start-up, or its requests answer 500 under load. A
resource that stays at one thread needs neither step: set `threads: 1` before
the upgrade as shown under [Return to one thread](#return-to-one-thread).

### Return to one thread

On a ControlPlane, set `spec.sizing.<service>.api.threads: 1`, and
`spec.sizing.nova.metadata.threads: 1` for the Nova metadata API. On a
standalone resource, set `threads: 1` in the `uwsgi` block of its kind:
`spec.apiServer.uwsgi` for Glance, Placement, Barbican and Neutron, `spec.uwsgi`
for Keystone and Horizon, `spec.api.uwsgi` for Cinder and Nova, and
`spec.metadata.uwsgi` for the Nova metadata API.

### Order

- Before the chart upgrades, raise the limit of every MariaDB the ControlPlane
  owns. The upgraded service operators move every child that stores no
  `threads` to four threads, and raise the cap of its database user, as soon
  as they run. Under `Standard` these are the Keystone, Glance, Placement,
  Barbican and Neutron children, which the earlier c5c3-operator gave no
  `uwsgi` block. The owned MariaDBs keep the server default of 151 until the
  c5c3-operator upgrade writes the limit. Patch each one with the `myCnf` the
  c5c3-operator writes, with the limit of the sizing (1000 under `Standard`):

  ```bash
  kubectl patch mariadb <name> -n <namespace> --type merge \
    -p '{"spec":{"myCnf":"[mariadb]\nmax_connections=1000\n"}}'
  ```

  Wait for the MariaDB to turn `Ready`, then check `SELECT @@max_connections`.
  The earlier c5c3-operator does not compare `myCnf`, so the value stays. The
  upgraded one finds the same string and does not roll the instance again. An
  owned MariaDB carries an owner reference to the ControlPlane, or the
  `c5c3.io/controlplane-name` label in a dedicated service namespace.
- Before the chart upgrades, prepare the servers and users under
  [Databases the operators do not size](#databases-the-operators-do-not-size).
- Upgrade the service-operator charts with their CRDs first, and the
  c5c3-operator last.
- Against a Horizon CRD without `spec.uwsgi`, the API server prunes the field
  from the c5c3-operator's update with a warning. Horizon keeps its operator's
  defaults until its CRD has the field.
- While the new CRDs run beside an operator that is not upgraded yet, that
  operator's webhook still writes `threads: 1` into a resource created in the
  window.

### Downgrade

- The previous CRDs restore `default: 1`, which the API server applies to every
  present `uwsgi` block when it reads the resource.
- The previous Nova and Cinder webhooks write `threads: 1` on the next
  admission.
- The previous c5c3-operator stops applying `threads`, so Server-Side Apply
  removes the field it owned, and the child falls back to one thread. The
  previous horizon-operator ignores `spec.uwsgi` and renders two processes of
  one thread.
- An owned MariaDB keeps `max_connections=1000`, because the previous drift
  check ignores `myCnf`. The shared `openstack-db` returns to the server default
  of 151 only when the deploy manifests are reverted, and it rolls once more
  then.

---

## Rotate Fernet keys manually

The keystone-operator ships a `CronJob` on the projected child that rotates the
Fernet keys on a schedule. You can trigger a rotation immediately without waiting
for the cron job to fire. This is useful after a suspected key compromise.

On the ControlPlane path the schedule is set through
`spec.services.keystone.rotationInterval`, a duration (e.g. `168h`) the operator
converts to a cron expression and projects onto the child's
`spec.fernet.rotationSchedule` and `spec.credentialKeys.rotationSchedule`. The
`ControlPlane` CRD does not expose the Fernet `suspend` or `maxActiveKeys`
fields; pausing scheduled rotation or tuning the overlap window is
standalone-only (see the
[Standalone Keystone](#standalone-keystone-without-a-controlplane) section).

Rotation uses a split staging-to-production path: the CronJob writes the new key set
to a *staging* Secret, and the operator validates it and applies it to the
production `controlplane-keystone-fernet-keys` Secret on its next reconcile.
The operator's event on the child confirms a manual rotation. The production
Secret may still contain the old key immediately after the Job finishes.
Creating a Job from the CronJob is not a CR edit, so it is valid against the
operator-owned child.

Creating a Job from the CronJob enters the six-step flow at step 1; see the
[reconciler reference](../reference/keystone/keystone-reconciler.md#key-rotation-rbac-split)
for the sequence.

![Staged rotation of Fernet keys in six numbered steps. The CronJob mounts the production Secret read-only, runs keystone-manage fernet_rotate on a copy and patches the result onto a staging Secret, the only Secret its Role may write. The keystone-operator validates the staged keys, replaces the data of the production Secret and deletes the staging Secret. A rejected payload raises the event RotationRejected, the staging data is cleared and the production Secret stays as it was. The kubelet projects the new keys into the running Keystone pods without a rollout, and a PushSecret copies them to OpenBao as a backup. Credential keys follow the same path with credential_rotate and credential_migrate.](../diagrams/secrets-rotation-keys.svg)

```bash
# Trigger an on-demand rotation by creating a Job from the CronJob
kubectl -n openstack create job \
  --from=cronjob/controlplane-keystone-fernet-rotate \
  controlplane-keystone-fernet-rotate-manual-$(date +%s)
```

Confirm the operator applied the staged rotation:

```bash
kubectl -n openstack describe keystone controlplane-keystone | grep FernetKeysRotated
```

### What to expect

- The production Secret now holds a new primary key. Older keys stay until the
  child's `maxActiveKeys` is exceeded, so tokens issued before rotation remain
  valid through the overlap window.
- **No Deployment rollout happens.** Running pods pick up the new keys via the
  in-place Secret projection (about 60 seconds), so their UIDs stay unchanged.
- Credential keys rotate the same way and are **always managed**. Swap `fernet` for
  `credential` in the CronJob name:

  ```bash
  kubectl -n openstack create job \
    --from=cronjob/controlplane-keystone-credential-rotate \
    controlplane-keystone-credential-rotate-manual-$(date +%s)
  ```

For the full staging-aware verification flow, the operator's validation contract, and
recovery from a rejected rotation (`RotationRejected`), see
[Rotate Keystone Fernet and Credential Keys](./keystone/keystone-key-rotation.md).

Manual rotation Jobs are not garbage-collected automatically. Delete them after
verification to keep them from accumulating:

```bash
kubectl -n openstack get jobs -o name \
  | grep -E '/controlplane-keystone-(fernet|credential)-rotate-manual-' \
  | while IFS= read -r job; do
      kubectl -n openstack delete "$job"
    done
```

---

## Suspend reconciliation of one service

During maintenance or an incident you may need to change an object the operator
owns, such as a Deployment, without the operator setting it back on its next
pass. `spec.suspend` pauses the reconciliation of one service CR, while every
other service keeps reconciling. On the devstack, suspend the projected Keystone
child:

```bash
kubectl patch keystone controlplane-keystone -n openstack \
  --type merge \
  -p '{"spec":{"suspend":true}}'
```

The `SUSPENDED` column shows the state. It is empty on a CR that never set the
field:

```bash
kubectl get keystone -n openstack
```

```text
NAME                    READY   ENDPOINT                               RELEASE   SUSPENDED   AGE
controlplane-keystone   True    https://keystone.127-0-0-1.nip.io/v3   2026.1    true        3h
```

The child carries the condition `Suspended=True` with reason
`ReconciliationSuspended`, and the keystone-operator records an event of the
same reason:

```bash
kubectl get keystone controlplane-keystone -n openstack \
  -o jsonpath='{.status.conditions[?(@.type=="Suspended")].reason}{"\n"}'
kubectl get events -n openstack \
  --field-selector reason=ReconciliationSuspended,involvedObject.name=controlplane-keystone
```

While the child is suspended, the keystone-operator creates, updates and deletes
nothing for it, and the workloads that already run keep running. `Ready` keeps
the value of the last full pass, and so does `status.observedGeneration`. A spec
change made in the meantime, by you or by the ControlPlane's projection, shows
as `status.observedGeneration` below `metadata.generation` and takes effect on
resume. Setting `spec.suspend` is such a change itself, and the ControlPlane
counts a child's `Ready` only at the child's current generation. On its next
pass the ControlPlane therefore reports `KeystoneReady=False` with reason
`WaitingForKeystone`, and the projections that wait for Keystone hold their
changes until the child resumes. The service CRs already projected keep
reconciling under their own operators.

Rotations the operator drives wait for the resume too. The Fernet and
credential-key CronJobs keep firing, but the operator commits the staged keys
only after the resume. Other controllers keep their own schedules: the c5c3
operator continues KeystoneUser password rotations, and ESO can refresh the
database credential. While Keystone is suspended, its operator does not update
the derived DB-connection Secret or roll the Deployment to use a refreshed
credential; the running pods keep the credential they already have until the
Keystone CR resumes reconciliation.
Deleting a suspended CR still runs its finalizer cleanup.

The delayed database credential limits how long a ControlPlane child with
Dynamic database credentials, the default on a managed database, may stay
suspended. ESO issues a fresh database credential every 24 hours, and the
lease of the credential the pods hold ends 48 hours after it was issued (the
`default_ttl` of
[setup-database-tenant.sh](../reference/infrastructure/openbao-bootstrap.md#setup-database-tenant-sh)).
Resume such a child within 24 hours, with time left for the rollout onto the
fresh credential. A longer suspension can outlive the lease: the database then
rejects the pods' logins while `Ready` stays `True`.

Resume by clearing the field:

```bash
kubectl patch keystone controlplane-keystone -n openstack \
  --type merge \
  -p '{"spec":{"suspend":false}}'
```

The operator removes the `Suspended` condition, records a
`ReconciliationResumed` event and runs a full pass. That pass sets the owned
objects back to what the spec declares and rolls out the spec changes made
meanwhile. Carry a manual fix you want to keep into the spec first, which for a
projected field is the `ControlPlane` spec.

To stop the ControlPlane from projecting anything, for example while you edit
several children by hand, suspend the `controlplane` CR instead. Its children
are not suspended and keep reconciling under their own operators:

```bash
kubectl patch controlplane controlplane -n openstack \
  --type merge \
  -p '{"spec":{"suspend":true}}'
```

Clear `spec.suspend` before you roll an operator back to a release without the
field. An older operator does not know it and reconciles the CR as if it were
not set. The
[Keystone reconciler](../reference/keystone/keystone-reconciler.md#reconciliation-flow)
and the
[ControlPlane reconciler](../reference/c5c3/controlplane-reconciler.md#reconciliation-flow)
describe where the pass stops.

---

## Standalone Keystone, without a ControlPlane

On the [Quick Start](../quick-start.md) and [Quick Start (Extended)](../quick-start-extended.md)
devstacks, a standalone Keystone CR named `keystone` runs without a ControlPlane
projecting it.

**Scale** by patching `spec.deployment.replicas`:

```bash
kubectl patch keystone keystone -n openstack \
  --type merge \
  -p '{"spec":{"deployment":{"replicas":5}}}'

kubectl rollout status deploy/keystone -n openstack
```

For load-driven scaling use `spec.autoscaling` instead. See
[Advanced Configuration: Autoscaling (HPA)](./advanced-configuration.md#autoscaling-hpa).

**Upgrade** by patching `spec.image.tag`:

```bash
kubectl patch keystone keystone -n openstack \
  --type merge \
  -p '{"spec":{"image":{"tag":"2026.1"}}}'
```

The same sequential-only constraint, the four-phase pipeline, and the
forward-only recovery path apply. Make the target image node-local first, or the
upgrade stalls at its first phase that needs it, `Expanding`, which runs
`db_sync --expand` with the new image:

```bash
docker pull ghcr.io/c5c3/keystone:2026.1
kind load docker-image ghcr.io/c5c3/keystone:2026.1 --name cobaltcore
```

With Podman, keep `KIND_EXPERIMENTAL_PROVIDER=podman` exported from the
Quick Start prerequisites and load the image into that provider:

```bash
podman pull ghcr.io/c5c3/keystone:2026.1
kind load docker-image ghcr.io/c5c3/keystone:2026.1 --name cobaltcore
```

On the [Quick Start (Extended)](../quick-start-extended.md) local-build path,
rebuild the service image with `RELEASE=2026.1` per that tutorial's Step 6
instead of pulling it.

**Rotate Fernet keys** against the `keystone-fernet-rotate` /
`keystone-credential-rotate` CronJobs, and tune or pause scheduled rotation with
the standalone-only `spec.fernet` fields:

```bash
kubectl -n openstack create job \
  --from=cronjob/keystone-fernet-rotate \
  keystone-fernet-rotate-manual-$(date +%s)
```

`spec.fernet.rotationSchedule` (a cron string, default weekly) sets the cadence,
`spec.fernet.suspend: true` (and `spec.credentialKeys.suspend: true`) pauses
scheduled rotation during an incident without deleting the CronJob, and
`spec.fernet.maxActiveKeys` bounds the overlap window.

**Suspend** with the same `spec.suspend` patch on `keystone`. No ControlPlane
projects this CR, so nothing else writes the field.

---

## Further reading

- [Observability & Diagnostics](./observability.md): reading conditions, events, and status fields while operations run
- [Rotate Keystone Fernet and Credential Keys](./keystone/keystone-key-rotation.md): the full staging-to-production rotation flow, validation contract, and recovery
- [Rotate the Keystone Admin Password](./keystone/keystone-admin-password-rotation.md): manual admin-password rotation at the OpenBao source
- [Schedule Keystone Admin Password Rotation](./keystone/keystone-admin-password-scheduled-rotation.md): CronJob-driven scheduled admin-password rotation
- [Keystone Upgrade Flow](../reference/keystone/keystone-upgrade-flow.md): state machine, job names, retry behavior
- [Keystone Controller Events](../reference/keystone/keystone-events.md): full event catalogue for upgrade, rotation, and scale events
- [Advanced Configuration](./advanced-configuration.md): brownfield DB, autoscaling, network policy, and more

## Tested by

Scale, release upgrade (Keystone and Horizon, and all eight children through the
ControlPlane), image upgrade, zero-downtime rollout, manual Fernet rotation,
suspension, the release floor, and the thread counts and `max_connections` after
an operator upgrade are each asserted on the CI e2e kind cluster by these
chainsaw suites:

```bash
chainsaw test --test-dir tests/e2e/c5c3/full-controlplane-keystone
chainsaw test --test-dir tests/e2e/keystone/release-upgrade
chainsaw test --test-dir tests/e2e/horizon/release-upgrade
chainsaw test --test-dir tests/e2e/keystone/image-upgrade
chainsaw test --test-dir tests/e2e/keystone/rolling-update-zero-downtime
chainsaw test --test-dir tests/e2e/keystone/fernet-rotation
chainsaw test --test-dir tests/e2e/keystone/suspend
chainsaw test --test-dir tests/e2e/c5c3/invalid-cr
chainsaw test --test-dir tests/e2e-operator-upgrade/keystone-helm-upgrade
chainsaw test --test-dir tests/e2e-operator-upgrade/nova-helm-upgrade
chainsaw test --test-dir tests/e2e-operator-upgrade/c5c3-helm-upgrade
chainsaw test --test-dir tests/e2e-autoscaling
```

The full-chain suite needs the stack the `e2e-controlplane` job brings up; see
[ControlPlane E2E Test Suites](../reference/testing/controlplane-e2e-tests.md#running-the-tests).
The upgrade suites run in the `e2e-operator-upgrade` job against a released
baseline operator (see
[Operator Upgrade E2E Tests](../reference/testing/operator-upgrade-e2e-tests.md)),
and `tests/e2e-autoscaling` in its own `e2e-autoscaling` job.

That a suspend set on a projected child holds across the ControlPlane's
projection, and that a suspended ControlPlane projects nothing until it is
resumed, is asserted against a real API server by the envtest tests
`TestIntegration_SuspendedKeystoneChildSurvivesProjection` and
`TestIntegration_SuspendedControlPlaneStopsProjection`
(`make test-integration OPERATOR=c5c3`).
