---
title: Neutron Controller Events
quadrant: operator
---

# Neutron Controller Events

Reference documentation for the Kubernetes events the two Neutron controllers
emit. They make a failed migration Job, a refused release transition and a
failed OVN comparison visible through `kubectl describe neutron` and
`kubectl get events` without reading controller logs.

Events complement status conditions. A condition reports current state for
programmatic consumers; an event records an occurrence, often a transition,
for operators and alerting rules.
For the conditions themselves see [Neutron CRD](./neutron-crd.md#conditions) and
[NeutronMetadataAgent CRD](./neutron-metadata-agent-crd.md#conditions); for the
pipelines that set them, [Reconciler Architecture](./neutron-reconciler.md).

---

## Event Conventions

- Reason strings are PascalCase identifiers. Alerting rules can match them,
  but this reference does not promise a deprecation window; review dependent
  rules when upgrading the operator.
- **Normal** marks the successful completion of a lifecycle transition,
  **Warning** a failure, a refused transition or a degradation that needs
  attention.
- No event is emitted for an in-progress or polling state, so a requeue cycle
  produces no event noise. `DBSyncInProgress`, `ExpandInProgress` and their
  siblings are condition reasons only.
- An event on a `Neutron` (`involvedObject.kind: Neutron`) carries the recorder
  name `neutron-controller`, and one on a `NeutronMetadataAgent` carries
  `neutronmetadataagent-controller`. That is what the `reportingComponent` field
  selector matches. Both recorders are wired in `operators/neutron/main.go`.
- The API server deduplicates events by (involvedObject, reason, message,
  source). Repeated identical events increment a counter rather than creating
  new objects.

---

## Event Reasons Reference

### Configuration

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `ExtraConfigOwnedKeyOverride` | Warning | `spec.extraConfig` overrides one or more operator-owned configuration keys of the kind's ownership registry | `spec.extraConfig overrides operator-owned keys: [ovn] ovn_l3_scheduler` |

**Source:** the shared `RecordExtraConfigHealth` in
`internal/common/config/ownership.go`, called from `reconcileConfig` in
`reconcile_config.go` for a `Neutron` and from `reconcileAgentConfig` in
`reconcile_agent_config.go` for a `NeutronMetadataAgent`

> **Note:** The event is gated on the `ExtraConfigHealthy=False` condition's
> message. It fires once on the transition into `False` and once more when the
> overridden-key set changes, never on the steady reconcile poll. Removing the
> overrides transitions the condition back to `ExtraConfigHealthy=True,
> Reason=NoOwnedKeysOverridden` without a further event. The condition is
> informational and is not aggregated into `Ready`. The keys the validating
> webhook refuses at admission (fourteen on `Neutron`, six on
> `NeutronMetadataAgent`) never reach this path.

### Database Endpoint

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `DatabaseMaxScaleBypassed` | Warning | The MariaDB names a MaxScale in `spec.maxScaleRef` that the connection does not go through, and the operator connects to `<name>-primary` or `<name>` instead | `MariaDB openstack/openstack-db names MaxScale openstack-db-maxscale, which the operator does not route through (MaxScaleNotSingleWriter); connecting to openstack-db-primary.openstack.svc:3306` |

**Source:** the shared `ReconcileConnectionSecret` in
`internal/common/database/connection.go`, called from `reconcileDBConnectionSecret` in
`reconcile_dbconnection_secret.go`

> **Note:** The reason in parentheses is `MaxScaleOtherNamespace`,
> `MaxScaleNotFound`, `MaxScaleServesOtherMariaDB` or `MaxScaleNotSingleWriter`.
> The [Keystone CRD reference](../keystone/keystone-crd.md#managed-database-routes)
> describes each and the routes. The event repeats on every reconcile that
> bypasses the MaxScale, and the event recorder folds the repeats into one
> event with a count.

### Database Sync

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `DatabaseSynced` | Normal | The `{name}-db-sync` Job completes successfully and `DatabaseReady` enters `True/DatabaseSynced` | `Database schema is up to date` |
| `DBSyncFailed` | Warning | The `{name}-db-sync` Job fails | `db_sync job failed: <error>` |
| `DBSyncMetricEmissionDeferred` | Warning | Patching the last-observed Job UID annotation onto the `Neutron` fails, deferring the `db_sync` metrics to the next reconcile | `Patching last-observed db-expand Job UID failed; metric emission deferred to the next reconcile: <error>` |

**Source:** the shared `ReconcileSyncJobs` in `internal/common/database/flow.go`
(`DatabaseSynced` / `DBSyncFailed`); the shared `RecordJobTerminalState` in
`internal/common/job/terminal.go`, wired through `recordDBJobTerminalState` in
`db_job_metrics.go` (`DBSyncMetricEmissionDeferred`)

One deferral reason covers four Jobs. The `%s` in the message is the phase
suffix the metrics are keyed on, so it reads `db-sync` in steady state and
`db-expand`, `db-migrate` or `db-contract` during a release upgrade.

### Release Transitions

The release gate validates a `spec.openStackRelease` change against
`status.installedRelease` before the upgrade flow is entered. A refused
transition sets `DatabaseReady=False`, raises one Warning event whose reason
names the rule that refused it, and returns an error so the controller backs
off.

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `VersionParseError` | Warning | The installed release, or a requested value that bypassed CRD schema validation, is unparseable. Normal admission rejects requested values outside the schema pattern | `parsing requested release "latest": invalid release format "latest": expected YYYY.N` |
| `DowngradeNotSupported` | Warning | The requested release is older than the installed one | `downgrade from 2026.2 to 2026.1 is not supported` |
| `UpgradePathInvalid` | Warning | The requested jump is more than one release | `upgrade from 2024.2 to 2026.1 is not sequential; upgrade one release at a time` |
| `ImageReleaseMismatch` | Warning | The requested release bump leaves `spec.image` at the reference that migrated the installed schema, so no migration would run | see the message below |

**Source:** `gateReleaseTransition` and `rejectReleaseTransition` in
`reconcile_database.go`

The gate runs ahead of the upgrade flow, so the wording an operator sees for the
first three reasons is the gate's. The shared `InitiateUpgrade` carries the same
three reasons with capitalised wording of its own, behind that gate.

`ImageReleaseMismatch` names both readings of the state it refuses, because only
the operator knows which one applies and the recovery differs:

```text
upgrade from %s to %s leaves spec.image unchanged (%s), so no migration would run: either bump spec.image in lockstep with spec.openStackRelease, or — if that image already migrated the schema on an earlier pass, because its digest was bumped before spec.openStackRelease was — patch status.installedRelease to %s to record the migration that has already run
```

> **Note:** `ImageReleaseMismatch` has a second trigger that raises **no event**.
> When a tag-pinned `spec.image` names a different OpenStack release than
> `spec.openStackRelease`, `checkImageReleaseMismatch` sets `DatabaseReady=False`
> with that reason and requeues without recording anything, because the check
> runs on every pass and would otherwise re-fire for as long as the two fields
> disagree. For this case, consult the condition; no event is recorded.

### Upgrade

An accepted release bump walks the shared expand-migrate-contract flow. Neutron
runs the full phase machine: its alembic tree splits into an expand and a
contract branch, and `status.upgradePhase` reports where a bump has got to.

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `UpgradeInitiated` | Normal | An accepted release bump starts the upgrade | `Upgrade initiated: 2026.1 → 2026.2` |
| `ExpandComplete` | Normal | The `{name}-db-expand` Job succeeded | `Expand phase complete: 2026.1 → 2026.2` |
| `MigrateComplete` | Normal | The `{name}-db-migrate` Job succeeded | `Migrate phase complete: 2026.1 → 2026.2` |
| `DeploymentRolloutComplete` | Normal | The API Deployment rolled out onto the target-release image; the phase flips to Contracting | `Deployment rollout complete during upgrade 2026.1 → 2026.2` |
| `UpgradeComplete` | Normal | The `{name}-db-contract` Job succeeded; the upgrade finished | `Upgrade complete: 2026.1 → 2026.2` |
| `UpgradeAborted` | Normal | `spec.openStackRelease` reverted to the installed release, cancelling the upgrade and deleting the three phase Jobs | `Upgrade 2026.1 → 2026.2 aborted: spec release reverted to installed release 2026.1` |
| `UpgradeTargetChanged` | Warning | `spec.openStackRelease` changed to a third value during an active upgrade | `Spec release changed to 2027.1 during active upgrade 2026.1 → 2026.2` |
| `ExpandFailed` | Warning | The expand phase Job failed permanently | `Expand job neutron-db-expand failed: <error>` |
| `MigrateFailed` | Warning | The migrate phase Job failed permanently | `Migrate job neutron-db-migrate failed: <error>` |
| `ContractFailed` | Warning | The contract phase Job failed permanently | `Contract job neutron-db-contract failed: <error>` |
| `VersionParseError`, `DowngradeNotSupported`, `UpgradePathInvalid` | Warning | The same three rules, re-checked inside `InitiateUpgrade` | `Downgrade from 2026.2 to 2026.1 is not supported` |

**Source:** the shared expand-migrate-contract flow in
`internal/common/database/upgrade.go`, wired through `upgradeFlowParams` in
`reconcile_database.go` and `CompleteRollingUpdate` in `reconcile_deployment.go`

The migrate phase runs `neutron-db-manage current`. Neutron's alembic tree has
no data-migration command between expand and contract, and printing the revision
each branch sits at keeps the phase readable in the Job log.

### OVN Schema Sync

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `OVNDBSyncJobFailed` | Warning | The newest terminal run of the `{name}-ovn-db-sync` CronJob failed | see the template below |
| `OVNDBSyncMetricEmissionDeferred` | Warning | Patching the last-observed Job UID annotation onto the `Neutron` failed, so the OVN sync metrics are deferred to the next reconcile | `Patching last-observed ovn-db-sync Job UID failed; metric emission deferred to the next reconcile: <error>` |

**Source:** `reconcileOVNDBSync` in `reconcile_ovndbsync.go`; the second reason
is the deferral reason its `RecordJobTerminalState` call passes

```text
OVN database synchronisation Job %s failed; inspect its pod logs. A "Could not retrieve schema from <address>" line means the Northbound database was unreachable rather than out of step
```

That line is the one distinction the log carries. `log` mode exits 0 whether or
not the two databases agree, so a non-zero exit is an unreachable Northbound or
a broken run, never drift.

`OVNDBSyncJobFailed` is also the reason of the `OVNDBSyncReady=False` condition,
and the two fire on different schedules. The condition is set on every pass for
as long as the failed Job stays the newest terminal one. The controller emits
the Warning on each such pass with the same reason and message; the API server
correlates repeats into one event with an increasing count. The terminal-state
helper separately dedupes metric emission by Job UID through an annotation on
the CR.

### BGP Cleanup

Emitted by the step that removes the Northbound rows of the `ovn-bgp` plugin
after `spec.bgp` is cleared.

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `BGPTopologyRemoved` | Normal | The `{name}-bgp-cleanup` Job completed, and the step clears `status.bgpTopologyPresent` | `Job neutron-bgp-cleanup removed the bgp-* rows of the ovn-bgp plugin from the Northbound database; its pod log counts them per table` |
| `BGPCleanupFailed` | Warning | The `{name}-bgp-cleanup` Job failed | `Job neutron-bgp-cleanup did not remove the bgp-* rows from the Northbound database; its pod log names the cause. The routes the plugin built stay announced. Delete the Job to run it again` |

**Source:** `reconcileBGPCleanup` in `reconcile_bgp_cleanup.go`

`BGPTopologyRemoved` fires once per detach, on the pass that clears the flag;
the passes after it find the flag cleared and emit nothing. `BGPCleanupFailed`
is also the reason of the `BGPReady=False` condition and fires on every pass that
finds the failed Job. The API server folds the repeats into one event with a
rising count, until the Job is deleted or the spec changes.

### Suspension

Emitted by the suspend gate when `spec.suspend` changes whether a Neutron CR is
reconciled. Both fire on a transition only, never on the steady pass of a
suspended CR, and neither fires for a CR that is being deleted, because the
deletion branch runs before the gate.

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `ReconciliationSuspended` | Normal | `spec.suspend` is `true` and the CR does not carry `Suspended=True` yet; the gate sets the condition | `Reconciliation suspended by spec.suspend` |
| `ReconciliationResumed` | Normal | `spec.suspend` is cleared on a CR that carries a `Suspended` condition; the gate removes it | `Reconciliation resumed: spec.suspend is cleared` |

**Source:** `GateSuspend` in `internal/common/reconcile/suspend.go`, called by
the shared `lifecycle.Service` (`internal/common/lifecycle`) right after the
deletion stage

### Finalization

Emitted while the finalizers tear a deleted `Neutron` down. Both database
events are managed-mode only: a brownfield CR (`spec.database.host`, no
`clusterRef`) created no MariaDB CRs and releases its finalizer without either.
`FinalizingDatabase` fires only on a pass that issued a Delete, so a pass that
finds the CRs terminating or gone does not repeat it.

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `FinalizingDatabase` | Normal | The pass issued a Delete for a MariaDB Database, User or Grant this Neutron controls; the finalizer is held for one more pass | `Cleaning up MariaDB Database, User, and Grant before removing Neutron` |
| `DatabaseFinalized` | Normal | No MariaDB CR this Neutron controls is left live (each is terminating or gone); the finalizer is released | `Owned MariaDB resources are absent or terminating; releasing finalizer` |
| `RemoteChildrenAbandoned` | Warning | Deletion begins while the target cluster the CR named no longer resolves; the finalizer is released without touching what was written there | `Target cluster is no longer registered; releasing the finalizer without deleting the MariaDB Database, User, and Grant on it` |

**Source:** `reconcileDelete` in `neutron_controller.go`

A placed `Neutron` carries a second finalizer for the children on the target
cluster, and its sweep raises `RemoteChildrenAbandoned` under a message of its
own:

```text
Target cluster is no longer registered; releasing the remote-children finalizer without deleting the objects on it labelled as owned by this Neutron
```

**Source:** `SweepRemoteChildren` in `internal/common/reconcile/teardown.go`,
called from `reconcileDeleteRemoteChildren` in both controllers

Before the abandon window expires the deletion requeues instead, and the wait is
reported with reason `TargetClusterUnavailable` on the first condition of the
CR's pipeline: `SecretsReady=False` on a `Neutron`, `ChassisReady=False` on a
`NeutronMetadataAgent`. Engagement of a target cluster is asynchronous, so an
operator restart looks like a deregistration until the provider has synced.

### Metadata Agent Controller

`neutronmetadataagent-controller` records three reasons. The first two are
shared with the Neutron controller and listed above:

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `ExtraConfigOwnedKeyOverride` | Warning | `spec.extraConfig` overrides one or more keys of `MetadataAgentOwnedConfigKeys` | `spec.extraConfig overrides operator-owned keys: [oslo_concurrency] lock_path (the operator mounts a writable volume at this path; another path names a directory the container cannot write)` |
| `RemoteChildrenAbandoned` | Warning | A placed agent is deleted while its target cluster no longer resolves | `Target cluster is no longer registered; releasing the remote-children finalizer without deleting the objects on it labelled as owned by this NeutronMetadataAgent` |
| `MetadataSharedSecretMirrorReaped` | Normal | A placed agent is deleted and no other live agent in its namespace on its cluster names a metadata shared-secret copy the ControlPlane delivered there. One event per deleted copy | `Deleted the metadata shared-secret mirror controlplane-nova-metadata-agent-secret: no other NeutronMetadataAgent on this cluster names it` |

Nothing else in that pipeline raises an event. The chassis, the credentials and
the DaemonSet all report through their conditions, since each of their states is
one to wait out and retry; none of them is a transition worth an audit record.

### Reasons that never fire for Neutron

| Reason | Why it cannot occur |
| --- | --- |
| `SchemaDriftDetected` | The Job set carries no schema-check command (`SchemaCheckCommand: nil`). `neutron-db-manage upgrade head` applies every pending revision of both branches in one idempotent pass, so a second read-only Job would assert nothing |
| `DBSyncInProgress`, `ExpandInProgress`, `MigrateInProgress`, `ContractInProgress`, `UpgradeRollingUpdate` | `DatabaseReady=False` condition reasons while a Job or a rollout runs, never events: the polling states raise none |
| `BGPCleanupPending`, `BGPCleanupRunning` | `BGPReady=False` condition reasons while the rollout without the plugin or the cleanup Job runs, never events |
| Every reason of `ChassisReady`, `OVNEndpointsReady`, `DeploymentReady`, `WorkersReady`, `NeutronAPIReady`, `HTTPRouteReady`, `HPAReady`, `VPAReady` and `NetworkPolicyReady` | These steps report on their conditions alone. Read the current state there |

---

## Alerting Configuration

Event reason strings are designed to be stable identifiers for alerting rules.
Use `kubectl get events --field-selector` to filter by reason:

```bash
# Watch for db-sync failures
kubectl get events --field-selector reason=DBSyncFailed -w

# Watch for a rejected release upgrade path
kubectl get events --field-selector reason=UpgradePathInvalid -w

# Watch for a failed comparison against the OVN Northbound database
kubectl get events --field-selector reason=OVNDBSyncJobFailed -w

# Watch for bgp-* rows left announced after a detach
kubectl get events --field-selector reason=BGPCleanupFailed -w

# Watch for an extraConfig override of an operator-owned key
kubectl get events --field-selector reason=ExtraConfigOwnedKeyOverride -w

# Watch for children left behind on a deregistered target cluster
kubectl get events --field-selector reason=RemoteChildrenAbandoned -w

# Watch for all Warning events from either controller
kubectl get events --field-selector type=Warning,reportingComponent=neutron-controller -w
kubectl get events --field-selector type=Warning,reportingComponent=neutronmetadataagent-controller -w
```

### Prometheus Alertmanager Example

When using [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics)
with event metrics enabled, you can alert on specific event reasons:

```yaml
groups:
  - name: neutron-events
    rules:
      - alert: NeutronDBSyncFailed
        expr: |
          increase(kube_event_count{
            reason="DBSyncFailed",
            involved_object_kind="Neutron"
          }[5m]) > 0
        for: 0m
        labels:
          severity: critical
        annotations:
          summary: "Neutron db-sync failed"
          description: "The Neutron db-sync Job has failed. Check the Job logs for details."
```

A failed OVN comparison also moves
`neutron_operator_ovn_db_sync_total{result="failed"}`, which is the signal to
alert on where the event stream is not collected.

---

## Event Flow

![The event flow of the Neutron operator: the two reconcilers, the sub-reconcilers that emit events, and for each the condition and the event it emits. NeutronReconciler.Reconcile(): reconcileDelete() (deletionTimestamp set) emits Normal FinalizingDatabase when Delete issued on an owned MariaDB CR; Normal DatabaseFinalized when owned MariaDB CRs terminating or gone; Warning RemoteChildrenAbandoned when target cluster unresolvable; reconcileDBConnectionSecret() emits Warning DatabaseMaxScaleBypassed when MaxScale named, not routed through; reconcileConfig() emits Warning ExtraConfigOwnedKeyOverride when spec.extraConfig overrides operator-owned keys (gated on transition into ExtraConfigHealthy=False, Reason=OwnedKeysOverridden); reconcileDatabase() emits nothing when tag/release mismatch (condition only); Warning VersionParseError or DowngradeNotSupported or UpgradePathInvalid or ImageReleaseMismatch when release gate refuses; Normal UpgradeInitiated when upgrade accepted; Normal ExpandComplete or MigrateComplete or UpgradeComplete when expand / migrate / contract Job succeeded; Warning ExpandFailed or MigrateFailed or ContractFailed when phase Job failed; Warning UpgradeTargetChanged when spec release moved; Normal UpgradeAborted when spec release reverted; Warning DBSyncFailed when db_sync fails; Normal DatabaseSynced when db_sync succeeds; Warning DBSyncMetricEmissionDeferred when Job-UID patch fails; reconcileDeployment() emits Normal DeploymentRolloutComplete when rollout done in the RollingUpdate phase; reconcileBGPCleanup() emits Normal BGPTopologyRemoved when cleanup Job removed the bgp-* rows; Warning BGPCleanupFailed when cleanup Job failed; reconcileOVNDBSync() emits Warning OVNDBSyncJobFailed when newest terminal sync Job failed; Warning OVNDBSyncMetricEmissionDeferred when Job-UID patch failed; NeutronMetadataAgentReconciler.Reconcile(): deletion, target cluster unresolvable past the abandon window emits Warning RemoteChildrenAbandoned (finalizer released, children left behind); deletion of a placed agent, reapMetadataSharedSecretMirrors() emits Normal MetadataSharedSecretMirrorReaped when labelled copy no other agent there names; reconcileAgentConfig() emits Warning ExtraConfigOwnedKeyOverride when spec.extraConfig overrides operator-owned keys;](../../diagrams/service-neutron-events.svg)

The figure draws which sub-reconciler emits which event, and on what. The
[Event Reasons Reference](#event-reasons-reference) describes every reason.
