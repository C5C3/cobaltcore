---
title: Cinder Controller Events
quadrant: operator
---

# Cinder Controller Events

Reference documentation for the Kubernetes events the Cinder controllers emit.
The events make the lifecycle transitions readable through
`kubectl describe cinder` and `kubectl get events`, without access to the
controller logs.

Events complement the status conditions: a condition reflects current state for
programmatic consumers, while an event is a timestamped record of a transition
for human operators and alerting systems.

For the reconciler architecture and the sub-reconciler contracts, see
[Cinder Reconciler Architecture](./cinder-reconciler.md). For the two satellite
kinds whose contract is carried by conditions, see
[CinderBackend CRD](./cinder-backend-crd.md) and
[CinderBackupBackend CRD](./cinder-backup-backend-crd.md).

---

## Event Conventions

All events follow these conventions:

- Reason strings are stable PascalCase identifiers. They are part of the
  controllers' public API and will not change without a deprecation notice.
- Normal events report successful operations or other non-error states,
  including suspension or an aborted upgrade.
- Warning type indicates a failure, a validation error, or a condition that
  requires operator attention.
- No events are emitted for in-progress or polling states, such as a db-sync Job
  that is still running. This keeps repeated requeue cycles from producing event
  noise.
- Almost every event is emitted on the Cinder CR (`involvedObject.kind:
  Cinder`), including the ones a satellite's detach produces: the satellite is
  being deleted, so an event on it is collected with it, while the Cinder is
  where an operator reads why a detach is stuck. The one exception is
  `ServiceRemoveSkipped`, which lands on the `CinderBackend`. The
  `CinderBackupBackend` controller emits no events at all.
- Before sending events to the API server, the client-go event recorder
  correlates repeats by source, involved object, type, reason, and message. It
  updates the existing Event count for repeated matches.

---

## Event Reasons Reference

### Storage attachment

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `CinderBackendSkipped` | Warning | An attached volume backend carries no `spec.nfs` or `spec.rbd` block matching its type, a rendered value carries a control character, or the RBD key Secret vanished or stopped carrying a cephx key between the gate and the render; the backend is skipped while its healthy siblings keep projecting | `Skipping backend nfs-a: <error>` |
| `CinderBackupBackendSkipped` | Warning | The attached backup backend carries no `spec.nfs` or `spec.rbd` block matching its type, a rendered value carries a control character, or the RBD key Secret vanished or stopped carrying a cephx key between the gate and the render; nothing is projected and `BackupBackendReady` stays in its waiting state | `Skipping backup backend nfs-backups: <error>` |
| `CephKeyringConflict` | Warning | Two sources of the backup pod's `/etc/ceph` (the RBD backup target and the RBD volume backends) project a keyring under one file name with different keys; the first writer, the target and then the backends in name order, keeps the file, and the other source's keyring is not applied there | `backend rbd-b projects the keyring /etc/ceph/ceph.client.cinder.keyring that backend rbd-a already projects into the backup service with a different key, so its keyring is not applied there` |
| `SharedExportMountOptionsIgnored` | Warning | Two volume backends serve the same export, which the backup pod mounts once, and their `mountOptions` differ; the backup service mounts it with the options of the backend projected first, and the other backend's are not applied there | `Backend nfs-b serves the export nfs.example.com:/exports/volumes that backend nfs-a already mounts with "nfsvers=4.1,soft,timeo=30,retrans=2" in the backup service, so its own mountOptions "nfsvers=3,soft" are not applied there` |

**Source:** `reconcileBackends` in `reconcile_backends.go`;
`reconcileBackupBackend` in `reconcile_backup_backend.go`;
`reconcileBackupService` in `reconcile_backupservice.go`

### Backend detach

| Reason | Type | Object | Trigger Condition | Example Message |
| --- | --- | --- | --- | --- |
| `ServiceRemoved` | Normal | Cinder | The service-remove Job succeeded and the backend's finalizer was released | `Removed the volume service cinder@nfs-a from the service registry` |
| `ServiceRemoveJobFailed` | Warning | Cinder | The service-remove Job failed permanently; the finalizer stays and deleting the Job retries the removal | `Job cinder-nfs-a-service-remove could not remove the volume service of backend nfs-a` |
| `ServiceRemoveSkipped` | Normal | CinderBackend | The backend is deleting and its parent Cinder no longer exists, so no registry row can be removed and the finalizer is released unconditionally | `Parent Cinder openstack/cinder no longer exists, so no service registry row can be removed; released the backend` |
| `ServiceRemoveMetricEmissionDeferred` | Warning | Cinder | Patching the last-observed Job UID annotation failed, deferring the `service_remove` metric emission to the next reconcile | `Patching last-observed service-remove-nfs-a Job UID failed; metric emission deferred to the next reconcile: <error>` |

**Source:** `detachBackend` in `reconcile_volumeservices.go`
(`ServiceRemoved` / `ServiceRemoveJobFailed`); `reconcileDeleting` in
`cinderbackend_controller.go` (`ServiceRemoveSkipped`); the shared
`RecordJobTerminalState` in `internal/common/job/terminal.go`
(`ServiceRemoveMetricEmissionDeferred`)

### Configuration

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `ExtraConfigOwnedKeyOverride` | Warning | `spec.extraConfig` overrides one or more operator-owned configuration keys (the per-service ownership registry) | `spec.extraConfig overrides operator-owned keys: [DEFAULT] host (the volumes a backend owns are keyed by this identity, so renaming it strands them on a host no service backs)` |

**Source:** `reconcileConfig` in `reconcile_config.go`

> **Note:** The event is gated on the `ExtraConfigHealthy=False` condition's
> message. It fires once on the transition into `False` and once more when the
> overridden-key set changes, never on the steady reconcile poll. Removing the
> overrides transitions the condition back to `ExtraConfigHealthy=True,
> Reason=NoOwnedKeysOverridden` without a further event. The condition is
> informational and is not aggregated into `Ready`. The keys the webhook
> rejects outright never reach it; they are listed under
> [extraConfig](./cinder-crd.md#extraconfig).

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
| `DatabaseSynced` | Normal | The `db-sync` Job completes successfully | `Database schema is up to date` |
| `DBSyncFailed` | Warning | The `db-sync` Job fails | `db_sync job failed: <error>` |
| `DBSyncMetricEmissionDeferred` | Warning | Patching the last-observed Job UID annotation fails, deferring the `db_sync` metric emission to the next reconcile | `Patching last-observed db-sync Job UID failed; metric emission deferred to the next reconcile: <error>` |

**Source:** the shared `ReconcileSyncJobs` in
`internal/common/database/flow.go` (`DatabaseSynced` / `DBSyncFailed`);
`recordDBJobTerminalState` in `db_job_metrics.go`
(`DBSyncMetricEmissionDeferred`)

> **Note:** Cinder runs a single `cinder-manage db sync` with no separate
> schema-check Job, so `SchemaDriftDetected` never fires for Cinder.

### DB Purge

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `DBPurgeJobFailed` | Warning | The newest terminal Job spawned by the `{name}-db-purge` CronJob failed | `Database purge Job cinder-db-purge-29387520 failed; inspect its pod logs` |
| `DBPurgeMetricEmissionDeferred` | Warning | Patching the last-observed Job UID annotation fails, deferring the `db_purge` metric emission to the next reconcile | `Patching last-observed db-purge Job UID failed; metric emission deferred to the next reconcile: <error>` |

**Source:** `reconcileDBPurge` in `reconcile_dbpurge.go` (`DBPurgeJobFailed`);
the shared `RecordJobTerminalState` in `internal/common/job/terminal.go`
(`DBPurgeMetricEmissionDeferred`)

> **Note:** There is no Normal event for a successful purge run; a succeeding
> run only flips `DBPurgeReady` back to `True`. A run that remains active
> reaches a terminal `Failed` state through the Job's `activeDeadlineSeconds`
> within the hour and follows the same event path.
> `spec.dbPurge.suspend` pauses the CronJob without deleting it and raises no
> event: a suspended purge is visible only through the `DBPurgeSuspended`
> condition reason.

### Upgrade

A release transition (a `spec.openStackRelease` bump with the image in lockstep)
walks the shared expand-migrate-contract flow, which emits these events on the
Cinder CR. For the phase machine see
[Release upgrade](./cinder-reconciler.md#release-upgrade).

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `UpgradeInitiated` | Normal | An accepted release bump starts the upgrade | `Upgrade initiated: 2026.1 to 2026.2` |
| `ExpandComplete` | Normal | The expand phase Job succeeded | `Expand phase complete: 2026.1 to 2026.2` |
| `MigrateComplete` | Normal | The migrate phase Job succeeded | `Migrate phase complete: 2026.1 to 2026.2` |
| `UpgradeCheckCompleted` | Normal | The migrate phase's `cinder-status upgrade check` exited 0, or its exit code could not be read off the pod | `cinder-status upgrade check exit 0` |
| `UpgradeCheckWarnings` | Warning | The same check exited 1 (warnings) or 2 (a failed check, typically a volume whose `service_uuid` is still NULL); neither wedges the upgrade | `cinder-status upgrade check exit 2` |
| `DeploymentRolloutComplete` | Normal | The API Deployment rolled out; the phase flips to Contracting | `Deployment rollout complete during upgrade 2026.1 to 2026.2` |
| `UpgradeComplete` | Normal | The contract phase Job succeeded; the upgrade finished | `Upgrade complete: 2026.1 to 2026.2` |
| `UpgradeAborted` | Normal | `spec.openStackRelease` reverted to the installed release, cancelling the upgrade | `Upgrade 2026.1 to 2026.2 aborted: spec release reverted to installed release 2026.1` |
| `UpgradeCheckEventEmissionDeferred` | Warning | The last-observed Job UID annotation patch fails, so this reconcile emits the warning and skips the upgrade-check callback; the next reconcile tries the callback again | `Patching last-observed db-migrate-check Job UID failed; metric emission deferred to the next reconcile: <error>` |
| `VersionParseError` | Warning | The installed or target release cannot be parsed by `release.ParseRelease` | `Failed to parse target release "latest": ...` |
| `DowngradeNotSupported` | Warning | The target release is older than the installed release | `Downgrade from 2026.2 to 2026.1 is not supported` |
| `UpgradePathInvalid` | Warning | The requested jump is not a single sequential step | `Upgrade from 2024.2 to 2026.1 is not sequential` |
| `UpgradeTargetChanged` | Warning | `spec.openStackRelease` changed to a third value during an active upgrade | `Spec release changed to 2027.1 during active upgrade 2026.1 to 2026.2` |
| `ExpandFailed` | Warning | Running the expand phase Job returns an error | `Expand job cinder-db-expand failed: ...` |
| `MigrateFailed` | Warning | Running the migrate phase Job returns an error | `Migrate job cinder-db-migrate failed: ...` |
| `ContractFailed` | Warning | Running the contract phase Job returns an error | `Contract job cinder-db-contract failed: ...` |

**Source:** the shared expand-migrate-contract flow in
`internal/common/database/upgrade.go`; `reportUpgradeCheck` in
`reconcile_database.go` for the two check results; the shared
`RecordJobTerminalState` in `internal/common/job/terminal.go` for the deferred
warning

> **Note:** The shared helper's current message says “metric emission
> deferred.” This call site uses the deferred callback to emit the
> upgrade-check event, so the callback is the work retried on the next
> reconcile.

### Suspension

Emitted by the suspend gate when `spec.suspend` changes whether a Cinder CR is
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

Emitted while the finalizer tears a deleted Cinder CR down. Both database
events are managed-mode only: a brownfield CR (`spec.database.host`, no
`clusterRef`) created no MariaDB CRs and releases its finalizer without either.
`FinalizingDatabase` fires only on a pass that issued a Delete, so a pass that
finds the CRs terminating or gone does not repeat it.

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `FinalizingDatabase` | Normal | The pass issued a Delete for a MariaDB Database, User or Grant this Cinder controls; the finalizer is held for one more pass | `Cleaning up MariaDB Database, User, and Grant before removing Cinder` |
| `DatabaseFinalized` | Normal | No MariaDB CR this Cinder controls is left live (each is terminating or gone); the finalizer is released | `Owned MariaDB resources are absent or terminating; releasing finalizer` |
| `RemoteChildrenAbandoned` | Warning | Deletion begins while the target cluster the CR named no longer resolves; the finalizer is released without touching what was written there | `Target cluster is no longer registered; releasing the finalizer without deleting the MariaDB Database, User, and Grant on it` |

**Source:** `reconcileDelete` in `cinder_controller.go`

---

## Alerting Configuration

Event reason strings are stable identifiers for alerting rules. Use
`kubectl get events --field-selector` to filter by reason:

```bash
# Watch for a failed backend detach
kubectl get events --field-selector reason=ServiceRemoveJobFailed -w

# Watch for a failed database purge
kubectl get events --field-selector reason=DBPurgeJobFailed -w

# Watch for a skipped volume backend
kubectl get events --field-selector reason=CinderBackendSkipped -w

# Watch for all Warning events from the cinder-controller
kubectl get events --field-selector type=Warning,reportingComponent=cinder-controller -w
```

### Prometheus Alertmanager Example

With [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics) and
event metrics enabled, the Warning reasons that leave work undone are worth
alerting on: a failed db-sync, a failed purge, a stuck detach, and a failed
upgrade phase.

```yaml
groups:
  - name: cinder-events
    rules:
      - alert: CinderDBSyncFailed
        expr: |
          increase(kube_event_count{
            reason="DBSyncFailed",
            involved_object_kind="Cinder"
          }[5m]) > 0
        for: 0m
        labels:
          severity: critical
        annotations:
          summary: "Cinder db-sync failed"
          description: "The Cinder db-sync Job has failed. Check the Job logs for details."

      - alert: CinderDBPurgeFailed
        expr: |
          increase(kube_event_count{
            reason="DBPurgeJobFailed",
            involved_object_kind="Cinder"
          }[5m]) > 0
        for: 0m
        labels:
          severity: warning
        annotations:
          summary: "Cinder database purge failed"
          description: "The Cinder db-purge Job has failed. Soft-deleted volume, snapshot and backup rows keep accumulating until a run succeeds; check the Job logs for details."

      - alert: CinderServiceRemoveFailed
        expr: |
          increase(kube_event_count{
            reason="ServiceRemoveJobFailed",
            involved_object_kind="Cinder"
          }[5m]) > 0
        for: 0m
        labels:
          severity: warning
        annotations:
          summary: "Cinder backend detach is stuck"
          description: "A service-remove Job failed, so the detaching CinderBackend keeps its finalizer and stays in Terminating. Check the Job logs, then delete the Job to retry the removal."

      - alert: CinderUpgradePhaseFailed
        expr: |
          increase(kube_event_count{
            reason=~"ExpandFailed|MigrateFailed|ContractFailed",
            involved_object_kind="Cinder"
          }[5m]) > 0
        for: 0m
        labels:
          severity: critical
        annotations:
          summary: "Cinder database upgrade phase failed"
          description: "An expand, migrate, or contract Job failed during a Cinder release upgrade. Check the phase Job logs and consider aborting the upgrade."
```

---

## Event Flow

![The event flow of the Cinder operator: the two reconcilers, the sub-reconcilers that emit events, and for each the condition and the event it emits. CinderReconciler.Reconcile(): reconcileDelete() (deletionTimestamp set) emits Normal FinalizingDatabase when Delete issued on an owned MariaDB CR; Normal DatabaseFinalized when owned MariaDB CRs terminating or gone; Warning RemoteChildrenAbandoned when target cluster gone; reconcileBackends() emits Warning CinderBackendSkipped when per-backend fault; reconcileBackupBackend() emits Warning CinderBackupBackendSkipped when backup-target fault; reconcileDBConnectionSecret() emits Warning DatabaseMaxScaleBypassed when MaxScale named, not routed through; reconcileConfig() emits Warning ExtraConfigOwnedKeyOverride when extraConfig overrides an operator-owned key; reconcileDatabase() emits Warning DBSyncFailed when db_sync fails; Normal DatabaseSynced when db_sync succeeds; Warning DBSyncMetricEmissionDeferred when Job-UID patch fails; Normal UpgradeCheckCompleted and Warning UpgradeCheckWarnings when migrate phase terminal; Warning UpgradeCheckEventEmissionDeferred when the last-observed Job UID patch fails; Normal UpgradeInitiated or ExpandComplete or MigrateComplete or UpgradeComplete or UpgradeAborted and Warning VersionParseError or DowngradeNotSupported or UpgradePathInvalid or UpgradeTargetChanged or ExpandFailed or MigrateFailed or ContractFailed when release upgrade; reconcileVolumeServices() emits Normal ServiceRemoved when detach completed; Warning ServiceRemoveJobFailed when service-remove Job failed; Warning ServiceRemoveMetricEmissionDeferred when Job-UID patch fails; reconcileBackupService() emits Warning SharedExportMountOptionsIgnored when shared export, divergent mountOptions; Warning CephKeyringConflict when one keyring file, two keys; reconcileDeployment() emits Normal DeploymentRolloutComplete when rollout ready mid-upgrade; reconcileDBPurge() emits Warning DBPurgeJobFailed when newest run failed; Warning DBPurgeMetricEmissionDeferred when Job-UID patch fails; CinderBackendReconciler.Reconcile(): reconcileDeleting() (parent Cinder already gone) emits Normal ServiceRemoveSkipped when finalizer released;](../../diagrams/service-cinder-events.svg)

The figure groups events by emitting reconciler; the [Suspension](#suspension)
section covers the two events emitted by `GateSuspend`.
