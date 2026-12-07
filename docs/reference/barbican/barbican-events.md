---
title: Barbican Controller Events
quadrant: operator
---

# Barbican Controller Events

Reference documentation for Kubernetes events emitted by the Barbican operator.
Two controllers run in the one manager and both record events: the Barbican
controller on the Barbican CR, the BarbicanSecretStore controller on its own CR.
They provide observability via `kubectl describe barbican`,
`kubectl describe barbicansecretstore`, and `kubectl get events` without access
to controller logs.

Events complement status conditions: conditions reflect current state for
programmatic consumers, while events provide a timestamped audit trail of
transitions for human operators and alerting systems.

For the reconciler architecture and sub-reconciler contracts, see
[Barbican Reconciler Architecture](./barbican-reconciler.md). For the spec and
status contracts the conditions belong to, see [Barbican CRD](./barbican-crd.md)
and [BarbicanSecretStore CRD](./barbican-secret-store-crd.md).

---

## Event Conventions

All events follow these conventions:

- **Reason strings** are stable PascalCase identifiers. They are part of the
  controllers' public API and will not change without a deprecation notice.
- **Normal** type indicates successful completion of a lifecycle transition.
- **Warning** type indicates a failure, validation error, or unexpected condition
  that requires operator attention.
- **No events are emitted for in-progress/polling states** (e.g. while the
  db-sync Job is still running). This prevents event noise from repeated requeue
  cycles.
- Events on the **Barbican** CR (`involvedObject.kind: Barbican`) come from the
  recorder named `barbican-controller`; events on the **BarbicanSecretStore** CR
  come from `barbicansecretstore-controller`. Both names are wired in
  `operators/barbican/main.go` and are what the `reportingComponent` field
  selector matches.
- The Kubernetes API server deduplicates events by (involvedObject, reason,
  message, source). Repeated identical events increment a counter rather than
  creating new event objects.

---

## Event Reasons Reference

### Configuration

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `ExtraConfigOwnedKeyOverride` | Warning | `spec.extraConfig` overrides one or more operator-owned configuration keys (the per-service ownership registry) | `spec.extraConfig overrides operator-owned keys: [queue] enable (enabling the queue makes the API hand order processing to a worker that is not deployed, so orders stay pending instead of failing)` |

**Source:** the shared `RecordExtraConfigHealth` in
`internal/common/config/ownership.go`, called from `reconcileConfig` in
`reconcile_config.go`

> **Note:** The event is gated on the `ExtraConfigHealthy=False` condition's
> message. It fires once on the transition into `False` and once more when the
> overridden-key set changes, never on the steady reconcile poll. Removing the
> overrides transitions the condition back to `ExtraConfigHealthy=True,
> Reason=NoOwnedKeysOverridden` without a further event. The condition is
> informational and is not aggregated into `Ready`. The three credential keys
> the validating webhook refuses at admission never reach this path. The guard
> runs before the last-good-retention short-circuit, so it stays maintained even
> on a pass that re-renders nothing.

### Secret Stores

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `BarbicanSecretStoreSkipped` | Warning | The default store passed its own credential gate, but its credentials Secret cannot be read this pass, or an assembled `[vault_plugin]` option carries a newline | `Skipping secret store openbao-primary: secret "openbao-primary-approle" key "secret-id" not found` |
| `SecretStoreDetached` | Warning | A store recorded in `status.projectedSecretStores` is absent from the projection this pass renders | `Secret store "openbao-legacy" is no longer projected: its [secretstore:openbao-legacy] section is dropped from barbican.conf, so every secret barbican wrote through that store stops resolving` |

**Source:** `reconcileSecretStores` and `recordProjectedStores` in
`reconcile_secretstores.go`

> **Note:** `SecretStoreDetached` fires on the pass that de-projects the store,
> which is the pass the operator would otherwise report as a success. Nothing
> else marks the loss: no finalizer holds the store CR and its deletion is not
> validated. The counting violations behind
> `SecretStoresReady=False / NoDefaultSecretStore` and `MultipleOpenBaoStores`
> raise **no** event; read those off the condition.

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
| `DatabaseSynced` | Normal | The `db-sync` and `db-index` Jobs complete successfully | `Database schema is up to date` |
| `DBSyncFailed` | Warning | The `db-sync` Job fails | `db_sync job failed: <error>` |
| `DBIndexFailed` | Warning | The `{name}-db-index` Job used up its backoff limit, or the API server refused its create; raised on every pass that observes it | `Job barbican-db-index failed: job has permanently failed: openstack/barbican-db-index` |
| `DBSyncMetricEmissionDeferred` | Warning | Patching the last-observed Job UID annotation fails, deferring `db_sync` metric emission to the next reconcile | `Patching last-observed db-sync Job UID failed; metric emission deferred to the next reconcile: <error>` |

**Source:** the shared `ReconcileSyncJobs` in `internal/common/database/flow.go`
(`DatabaseSynced` / `DBSyncFailed`, and `DBIndexFailed`, the `FailedReason` of
the post-sync Job that `reconcileDatabase` passes from `reconcile_dbindex.go`);
the shared `RecordJobTerminalState` in
`internal/common/job/terminal.go`, wired through `recordDBJobTerminalState` in
`db_job_metrics.go` (`DBSyncMetricEmissionDeferred`)

### Release Transitions

The release gate validates a `spec.openStackRelease` change against
`status.installedRelease` before any migration Job runs. A refused transition
sets `DatabaseReady=False`, raises one Warning event whose reason names the rule
that refused it, and returns an error so the controller backs off.

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `VersionParseError` | Warning | The installed or the requested release is not a valid `YYYY.N` string | `parsing requested release "latest": invalid release format "latest": expected YYYY.N` |
| `DowngradeNotSupported` | Warning | The requested release is older than the installed one | `downgrade from 2026.2 to 2026.1 is not supported` |
| `UpgradePathInvalid` | Warning | The requested jump is more than one release | `upgrade from 2024.2 to 2026.1 is not sequential; upgrade one release at a time` |
| `ImageReleaseMismatch` | Warning | The requested release bump leaves `spec.image` at the reference that migrated the installed schema, so no migration would run | `upgrade from 2026.1 to 2026.2 leaves spec.image unchanged (ghcr.io/c5c3/barbican:2026.1), so no migration would run: either bump spec.image in lockstep with spec.openStackRelease, or […] patch status.installedRelease to 2026.2` |

**Source:** `gateReleaseTransition` and `rejectReleaseTransition` in
`reconcile_database.go`

> **Note:** `ImageReleaseMismatch` has a second trigger that raises **no event**.
> When a tag-pinned `spec.image` names a different OpenStack release than
> `spec.openStackRelease`, `checkImageReleaseMismatch` sets `DatabaseReady=False`
> with that reason and requeues without recording anything, because the check
> runs on every pass and would otherwise re-fire for as long as the two fields
> disagree. Read that case off the condition, not the event stream.

### Database Clean-up

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `DBCleanJobFailed` | Warning | The newest terminal Job the `{name}-db-clean` CronJob spawned failed | `Database clean-up Job barbican-db-clean-29387460 failed; inspect its pod logs — the soft-deleted secret, container and order rows keep accumulating until a run succeeds` |
| `DBCleanMetricEmissionDeferred` | Warning | Patching the last-observed Job UID annotation fails, deferring `db_clean` metric emission to the next reconcile | `Patching last-observed db-clean Job UID failed; metric emission deferred to the next reconcile: <error>` |

**Source:** `reconcileDBClean` in `reconcile_dbclean.go` (`DBCleanJobFailed`);
the shared `RecordJobTerminalState` (`DBCleanMetricEmissionDeferred`)

> **Note:** A run that wedges instead of failing produces the same event. Each
> Job carries an `activeDeadlineSeconds` of one hour, so a pod stuck in
> `ImagePullBackOff` or a `barbican-manage` blocked on a database lock reaches a
> terminal failure within the hour instead of staying active while
> `DBCleanReady` keeps reporting a healthy schedule. A suspended clean-up raises
> no event at all: it reports `DBCleanReady=True` under its own reason, and the
> only signal that the backlog is growing is that the `db_clean` metric stops
> incrementing. The failed Job and its pod logs exist until a later run
> completes. The operator then deletes the Job, and the event and
> `barbican_operator_db_clean_total{result="failed"}` remain.

### Suspension

Emitted by the suspend gate when `spec.suspend` changes whether a Barbican CR is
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

Emitted while the finalizer tears a deleted Barbican CR down. Both database
events are managed-mode only: a brownfield CR (`spec.database.host`, no
`clusterRef`) created no MariaDB CRs and releases its finalizer without either.
`FinalizingDatabase` fires only on a pass that issued a Delete, so a pass that
finds the CRs terminating or gone does not repeat it.

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `FinalizingDatabase` | Normal | The pass issued a Delete for a MariaDB Database, User or Grant this Barbican controls; the finalizer is held for one more pass | `Cleaning up MariaDB Database, User, and Grant before removing Barbican` |
| `DatabaseFinalized` | Normal | No MariaDB CR this Barbican controls is left live (each is terminating or gone); the finalizer is released | `Owned MariaDB resources are absent or terminating; releasing finalizer` |
| `RemoteChildrenAbandoned` | Warning | Deletion begins while the target cluster the CR named no longer resolves; the finalizer is released without touching what was written there | `Target cluster is no longer registered; releasing the finalizer without deleting the MariaDB Database, User, and Grant on it` |

**Source:** `reconcileDelete` in `barbican_controller.go`

### Secret Store Controller

Every waiting and failure state of the BarbicanSecretStore controller goes
through one helper, which records the False sub-condition and a Warning event
carrying the same reason and message. None of these states reaches the workqueue
as an error: an unreachable server or a credential nobody has provided yet is a
state to report and retry (at 30s, or at 15s for `WaitingForParent` and
`TargetClusterUnavailable`), not a reconcile failure. The reason vocabulary is
therefore identical to the condition reasons documented under
[Conditions](./barbican-secret-store-crd.md#conditions).

| Reason | Type | Condition it lands on | Trigger Condition |
| --- | --- | --- | --- |
| `WaitingForCredentials` | Warning | `CredentialsReady` | A referenced Secret does not carry a non-empty `role-id`, `secret-id`, or `ca.crt` yet |
| `InvalidCredentials` | Warning | `CredentialsReady` | The server rejects the AppRole credentials. A brownfield store reports that at once; a managed store reports it when the re-mint cooldown declines to replace them, or when the server rejects a freshly minted secret ID too |
| `InsufficientCapabilities` | Warning | `CredentialsReady` | The AppRole policy does not grant the required capabilities on the mount's data path |
| `OpenBaoUnreachable` | Warning | `CredentialsReady` or `ProvisioningReady` | The server did not answer, or the client could not be built |
| `InstanceNotFound` | Warning | `ProvisioningReady` | The referenced `OpenBaoCluster` does not exist |
| `WaitingForInstance` | Warning | `ProvisioningReady` | The instance is not Available yet, or its provisioner ServiceAccount is missing |
| `WaitingForInstanceTLS` | Warning | `ProvisioningReady` | The `<instance>-tls-ca` Secret does not carry the trust bundle yet |
| `InstanceNotProvisioned` | Warning | `ProvisioningReady` | The KV mount or the AppRole the self-init contract provisions is absent |
| `ProvisioningDenied` | Warning | `CredentialsReady` or `ProvisioningReady` | The operator may not mint a bound token for the provisioner ServiceAccount, or OpenBao answered 403 |

**Source:** the `fail` and `failOpenBao` helpers in
`barbicansecretstore_controller.go`

> **Note:** `ConfigProjected=False / WaitingForProjection` raises no event. It is
> the normal state between a store turning credential-ready and the parent
> rolling the new config out, so an event per store per install would be noise.

### Reasons that never fire for Barbican

| Reason | Why it cannot occur |
| --- | --- |
| `SchemaDriftDetected` | The Job set carries no schema-check command (`SchemaCheckCommand: nil`). `barbican-manage db upgrade` is an idempotent alembic upgrade to head, so a second read-only Job would assert nothing the sync itself has not already established |
| `UpgradeInitiated`, `ExpandComplete`, `MigrateComplete`, `DeploymentRolloutComplete`, `UpgradeComplete`, `UpgradeAborted`, `UpgradeTargetChanged`, `ExpandFailed`, `MigrateFailed`, `ContractFailed` | These belong to the shared expand-migrate-contract flow. Barbican runs no phase machine and its CR carries no `upgradePhase`; a release bump takes the same single db-sync Job a fresh install takes |
| `DBSyncInProgress`, `DBIndexInProgress` | `DatabaseReady=False` condition reasons while the db-sync or the db-index Job runs, never an event: the polling states raise none |

---

## Alerting Configuration

Event reason strings are designed to be stable identifiers for alerting rules.
Use `kubectl get events --field-selector` to filter by reason:

```bash
# Watch for db-sync failures
kubectl get events --field-selector reason=DBSyncFailed -w

# Watch for a clean-up run that failed or ran past its deadline
kubectl get events --field-selector reason=DBCleanJobFailed -w

# Watch for a secret store dropping out of the rendered config
kubectl get events --field-selector reason=SecretStoreDetached -w

# Watch for all Warning events from the barbican-controller
kubectl get events --field-selector type=Warning,reportingComponent=barbican-controller -w

# Watch for all Warning events from the store controller
kubectl get events --field-selector type=Warning,reportingComponent=barbicansecretstore-controller -w
```

### Prometheus Alertmanager Example

When using [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics)
with event metrics enabled, you can alert on specific event reasons:

```yaml
groups:
  - name: barbican-events
    rules:
      - alert: BarbicanSecretStoreDetached
        expr: |
          increase(kube_event_count{
            reason="SecretStoreDetached",
            involved_object_kind="Barbican"
          }[5m]) > 0
        for: 0m
        labels:
          severity: critical
        annotations:
          summary: "A Barbican secret store was de-projected"
          description: "Secrets written through the detached store no longer resolve. Re-attach the store or restore it from the last-good config."
```

---

## Event Flow

![The event flow of the Barbican operator: the two reconcilers, the sub-reconcilers that emit events, and for each the condition and the event it emits. BarbicanReconciler.Reconcile(): reconcileDelete() (deletionTimestamp set) emits Normal FinalizingDatabase when Delete issued on an owned MariaDB CR; Normal DatabaseFinalized when owned MariaDB CRs terminating or gone; reconcileSecretStores() emits Warning BarbicanSecretStoreSkipped when credentials unreadable; Warning SecretStoreDetached when store de-projected; nothing when no/several defaults (condition only); reconcileDBConnectionSecret() emits Warning DatabaseMaxScaleBypassed when MaxScale named, not routed through; reconcileConfig() emits Warning ExtraConfigOwnedKeyOverride when spec.extraConfig overrides operator-owned keys (gated on transition into ExtraConfigHealthy=False, Reason=OwnedKeysOverridden); reconcileDBClean() emits Warning DBCleanJobFailed when newest terminal run failed; Warning DBCleanMetricEmissionDeferred when Job-UID patch fails; reconcileDatabase() emits nothing when tag/release mismatch (condition only); Warning VersionParseError or DowngradeNotSupported or UpgradePathInvalid or ImageReleaseMismatch when release gate refuses; Warning DBSyncFailed when db_sync fails; Warning DBIndexFailed when db-index fails; Normal DatabaseSynced when both Jobs succeed; Warning DBSyncMetricEmissionDeferred when Job-UID patch fails; BarbicanSecretStoreReconciler.Reconcile(): Warning InstanceNotFound or WaitingForInstance or WaitingForInstanceTLS or InstanceNotProvisioned or ProvisioningDenied or OpenBaoUnreachable or InvalidCredentials when reconcileManaged(); Warning WaitingForCredentials or InvalidCredentials or InsufficientCapabilities or OpenBaoUnreachable when reconcileBrownfield(); nothing when config projection observed (condition only);](../../diagrams/service-barbican-events.svg)

The figure draws which sub-reconciler emits which event, and on what. The
[Event Reasons Reference](#event-reasons-reference) describes every reason.
