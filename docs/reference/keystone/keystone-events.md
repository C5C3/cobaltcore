---
title: Keystone Controller Events
quadrant: operator
---

# Keystone Controller Events

Reference documentation for Kubernetes events emitted by the Keystone controller. The controller emits events on key lifecycle transitions to provide
observability via `kubectl describe keystone` and `kubectl get events` without
requiring access to controller logs.

Events complement status conditions: conditions reflect current state for
programmatic consumers, while events provide a timestamped audit trail of
transitions for human operators and alerting systems.

For the reconciler architecture and sub-reconciler contracts, see
[Keystone Reconciler Architecture](./keystone-reconciler.md). For the upgrade
flow that drives most upgrade-related events, see
[Keystone Upgrade Flow](./keystone-upgrade-flow.md). For schema drift detection
events, see [Keystone Schema Drift Detection](./keystone-schema-drift-detection.md).

---

## Event Conventions

All events follow these conventions:

- **Reason strings** are stable PascalCase identifiers. They are part of the
  controller's public API and will not change without a deprecation notice.
- **Normal** type indicates successful completion of a lifecycle transition.
- **Warning** type indicates a failure, validation error, or unexpected condition
  that requires operator attention.
- **No events are emitted for in-progress/polling states** (e.g., while a Job is
  still running). This prevents event noise from repeated requeue cycles.
- The Kubernetes API server deduplicates events by (involvedObject, reason,
  message, source). Repeated identical events increment a counter rather than
  creating new event objects.

---

## Event Reasons Reference

### Bootstrap

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `BootstrapComplete` | Normal | Bootstrap Job completes successfully | `Keystone bootstrap completed successfully` |
| `BootstrapFailed` | Warning | Bootstrap Job fails | `Keystone bootstrap job failed: <error>` |
| `AdminSecretInvalid` | Warning | Admin password Secret is missing, unreadable, or has an empty `password` value | `Admin password Secret openstack/keystone-admin is missing, unreadable, or has an empty "password" value` |

**Source:** `reconcileBootstrap` in `reconcile_bootstrap.go`

### Database Endpoint

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `DatabaseMaxScaleBypassed` | Warning | The MariaDB names a MaxScale in `spec.maxScaleRef` that the connection does not go through, and the operator connects to `<name>-primary` or `<name>` instead | `MariaDB openstack/openstack-db names MaxScale openstack-db-maxscale, which the operator does not route through (MaxScaleNotSingleWriter); connecting to openstack-db-primary.openstack.svc:3306` |

**Source:** the shared `ReconcileConnectionSecret` in
`internal/common/database/connection.go`, called from `reconcileDBConnectionSecret` in
`reconcile_dbconnection_secret.go`

> **Note:** The reason in parentheses is `MaxScaleOtherNamespace`,
> `MaxScaleNotFound`, `MaxScaleServesOtherMariaDB` or `MaxScaleNotSingleWriter`.
> The [Keystone CRD reference](keystone-crd.md#managed-database-routes)
> describes each and the routes. The event repeats on every reconcile that
> bypasses the MaxScale, and the event recorder folds the repeats into one
> event with a count.

### Database Sync (Non-Upgrade)

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `DatabaseSynced` | Normal | `db_sync` and `schema-check` Jobs both complete successfully | `Database schema is up to date` |
| `DBSyncFailed` | Warning | `db_sync` Job fails | `db_sync job failed: <error>` |
| `SchemaDriftDetected` | Warning | `schema-check` Job fails after `db_sync` succeeds (schema does not match Alembic head) | `schema-check job failed: <error>` |
| `DBSyncMetricEmissionDeferred` | Warning | Patching the last-observed Job UID annotation fails, deferring `db_sync` metric emission to the next reconcile | `Patching last-observed db-sync Job UID failed; db_sync metric emission deferred to the next reconcile: <error>` |

**Source:** `reconcileDatabase` in `reconcile_database.go`; `recordDBJobTerminalState` in `db_job_metrics.go`

### Upgrade Initiation

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `UpgradeInitiated` | Normal | Upgrade validated and initiated with expand-migrate-contract pipeline | `Upgrade initiated: 2026.1 → 2026.2` |
| `VersionParseError` | Warning | Installed release or target release version string cannot be parsed | `Failed to parse installed release "invalid": <error>` |
| `DowngradeNotSupported` | Warning | Target release is older than installed release | `Downgrade from 2026.2 to 2026.1 is not supported` |
| `UpgradePathInvalid` | Warning | Target release skips an intermediate version (non-sequential upgrade) | `Upgrade from 2026.1 to 2027.1 is not sequential` |
| `ImageReleaseMismatch` | Warning | `spec.image.tag` moves one release ahead while `spec.image` still names the build of `status.installedImage`, so the phase Jobs would run the installed build; or an abort reverts `spec.image.tag` while a pinned digest still names the target build | `upgrade from 2026.1 to 2026.2 leaves spec.image unchanged (ghcr.io/c5c3/keystone@sha256:<digest>), so the phase Jobs would run the installed build: either bump spec.image.digest in lockstep with spec.image.tag, or, ...` |
| `UpgradeTargetChanged` | Warning | `spec.image.tag` changed while an upgrade is already in progress | `Image tag changed to 2027.1 during active upgrade 2026.1 → 2026.2` |
| `UpgradeAborted` | Normal | `spec.image.tag` reverted to the installed release while an upgrade was in progress; upgrade Jobs are deleted and phase/target reset | `Upgrade 2026.1 → 2026.2 aborted: spec.image.tag reverted to installed release 2026.1` |

**Source:** `initiateUpgrade` in `reconcile_upgrade.go`; `UpgradeTargetChanged` and `UpgradeAborted` from `reconcileDatabase`/`abortUpgrade` in `reconcile_database.go`; `ImageReleaseMismatch` from `rejectUnchangedImageUpgrade` and `rejectAbortOnTargetBuild` in `reconcile_database.go`

### Upgrade Phases

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `ExpandComplete` | Normal | Expand phase Job completes successfully | `Expand phase complete: 2026.1 → 2026.2` |
| `ExpandFailed` | Warning | Expand phase Job fails | `Expand job <name> failed: <error>` |
| `MigrateComplete` | Normal | Migrate phase Job completes successfully | `Migrate phase complete: 2026.1 → 2026.2` |
| `MigrateFailed` | Warning | Migrate phase Job fails | `Migrate job <name> failed: <error>` |
| `UpgradeComplete` | Normal | Contract phase Job completes, finishing the entire upgrade | `Upgrade complete: 2026.1 → 2026.2` |
| `ContractFailed` | Warning | Contract phase Job fails | `Contract job <name> failed: <error>` |

**Source:** `reconcileExpand`, `reconcileMigrate`, `reconcileContract`, and the shared
`runUpgradePhase` step driver in `reconcile_upgrade.go`

### Encryption Key Generation

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `FernetKeysGenerated` | Normal | Initial Fernet encryption keys Secret is created (first reconcile only) | `Initial Fernet encryption keys have been generated` |
| `CredentialKeysGenerated` | Normal | Initial credential encryption keys Secret is created (first reconcile only) | `Initial credential encryption keys have been generated` |

**Source:** `reconcileFernetKeys` in `reconcile_fernet.go`, `reconcileCredentialKeys` in `reconcile_credential.go`

> **Note:** These events fire only on initial Secret creation. Subsequent key
> rotations run as CronJobs; when the controller commits a completed rotation
> from the staging Secret it emits the events in
> [Rotation Commit (Staged)](#rotation-commit-staged) below.

### Rotation Commit (Staged)

The Fernet, credential-key, and admin-password rotation CronJobs write their
output to a staging Secret. The controller validates and commits the staged
payload onto the production Secret and reports the outcome as events:

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `FernetKeysRotated` | Normal | Staged Fernet rotation validated and applied to the main keys Secret | `rotation applied from staging secret keystone-fernet-keys-rotation (3 active keys)` |
| `CredentialKeysRotated` | Normal | Staged credential-key rotation validated and applied to the main keys Secret | `rotation applied from staging secret keystone-credential-keys-rotation (2 active keys)` |
| `RotationAnnotationInvalid` | Warning | Staging Secret's `cobaltcore.c5c3.io/rotation-completed-at` annotation is not valid RFC3339 (Fernet/credential) | `staging secret <name> has malformed cobaltcore.c5c3.io/rotation-completed-at annotation: <error>` |
| `RotationRejected` | Warning | Staged Fernet/credential key set fails validation (key count outside `[min, max]`); the staged data is cleared | `staging secret <name> rejected: <error>` |
| `AdminPasswordRotated` | Normal | Staged admin-password rotation validated and applied to the push-source Secret | `admin password rotation applied from staging secret <name>` |
| `AdminPasswordRotationAnnotationInvalid` | Warning | Admin-password staging Secret's completion annotation is malformed | `staging secret <name> has malformed cobaltcore.c5c3.io/rotation-completed-at annotation: <error>` |
| `AdminPasswordRotationRejected` | Warning | Staged admin password fails validation (e.g. below minimum length); the rejected password is retained for inspection | `staging secret <name> rejected: <error>` |

**Source:** shared `commitStagedRotation` in `rotation_staging.go`, invoked from
`reconcile_fernet.go`, `reconcile_credential.go`, and `reconcile_passwordrotation.go`

### Trust Flush

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `TrustFlushBypass` | Warning | `spec.trustFlush` is nil on a CR that predates webhook defaulting; the existing trust-flush CronJob is deleted | `Trust flush legacy bypass: spec.trustFlush is nil (webhook defaulting did not run); existing CronJob deleted` |

**Source:** `reconcileTrustFlush` in `reconcile_trustflush.go`

### Identity Backends

Domain-lifecycle events are emitted on the **KeystoneIdentityBackend** CR by
its dedicated controller; the projection warning is emitted on the
**Keystone** CR by the keystone-side sub-reconciler:

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `DomainCreated` | Normal | Manage mode provisions the domain through the identity API | `Created domain "corp" (id <id>)` |
| `DomainAdopted` | Normal | Adopt mode resolves the pre-existing domain by name (first observation only) | `Adopted pre-existing domain "corp" (id <id>)` |
| `DomainDisabled` | Normal | deletionPolicy Delete disables the domain before deleting it (keystone forbids deleting an enabled domain) | `Disabled domain "corp" before deletion` |
| `DomainDeleted` | Normal | deletionPolicy Delete removed the domain | `Deleted domain "corp" (id <id>)` |
| `DomainDeleteFailed` | Warning | Disabling/deleting the domain failed (retried on a bounded poll), or the admin credential vanished mid-teardown (fail-open: the domain is retained and the finalizer released). A request Keystone does not answer within 10 seconds counts as such a failure, and its message contains `request did not complete within 10s` | `Deleting domain "corp" failed: <error>` |
| `IdentityProviderCreated` | Normal | An OIDC backend's keystone identity provider is registered | `Created identity provider "keycloak-cobaltcore" (remote ID <issuer>)` |
| `MappingCreated` | Normal | The federation mapping is created from the typed rules | `Created federation mapping "keycloak-cobaltcore-mapping" (2 rules)` |
| `MappingUpdated` | Normal | Rules drift converged back with a single update | `Updated federation mapping "keycloak-cobaltcore-mapping" (2 rules)` |
| `ProtocolCreated` | Normal | The federation protocol is bound to the mapping | `Created protocol "openid" on identity provider "keycloak-cobaltcore" (mapping keycloak-cobaltcore-mapping)` |
| `FederationGroupCreated` | Normal | A declarative target group is created in the backend's domain | `Created group "federated-users" in domain <id>` |
| `FederationObjectsDeleted` | Normal | Finalizer teardown removed protocol, mapping, and identity provider (reverse dependency order) | `Deleted protocol "openid", mapping "keycloak-cobaltcore-mapping", and identity provider "keycloak-cobaltcore"` |
| `FederationTeardownFailed` | Warning | A federation-object delete failed (retried on a bounded poll), or the admin credential vanished mid-teardown (fail-open). A request Keystone does not answer within 10 seconds counts as such a failure, and its message contains `request did not complete within 10s` | `Deleting mapping "keycloak-cobaltcore-mapping" failed: <error>` |
| `IdentityBackendSkipped` | Warning | A required Secret or key is missing, metadata fetch or validation fails without a matching last-known-good document, a rendered value contains a control character, or the rendered backend config exceeds its size budget; that backend is skipped while healthy siblings keep projecting (emitted on the Keystone CR) | `Skipping identity backend corp-ldap: <error>` |
| `FederationProxyImageMissing` | Warning | At least one federation backend (OIDC or SAML) is attached but `spec.federation.proxyImage` is unset; every federation backend stays pending (emitted on the Keystone CR, once per reconcile pass) | `Identity backend keycloak-cobaltcore is pending: spec.federation.proxyImage is not set — configure the federation sidecar image before attaching federation backends` |
| `FederationMetadataStale` | Warning | An OIDC discovery or SAML URL metadata fetch/validation fails on a cache miss. If a persisted last-known-good document still matches the configured issuer or entity ID, it is reused and this event is emitted. Without a matching document, the backend is skipped and `IdentityBackendSkipped` is emitted instead (emitted on the Keystone CR). | OIDC: `Identity backend <name>: provider metadata unavailable (<error>); reusing the last-known-good discovery document so federation stays up`<br>SAML: `Identity backend <name>: IdP metadata unavailable (<error>); reusing the last-known-good document so federation stays up` |

**Source:** `keystoneidentitybackend_controller.go` (domain lifecycle);
`reconcile_federation_objects.go` (federation objects);
`reconcileIdentityBackends` in `reconcile_identitybackends.go`
(`IdentityBackendSkipped`, `FederationProxyImageMissing`);
`renderOIDCBackend` in `reconcile_federation.go` and
`resolveSAMLIdPMetadata` in `reconcile_federation_saml.go`
(`FederationMetadataStale`)

### Suspension

Emitted by the suspend gate when `spec.suspend` changes whether a Keystone CR is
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

Emitted while the two finalizers tear a deleted Keystone CR down. The
"Finalizing" events are gated on cleanup work, so brownfield CRs (no MariaDB
CRs) and repeated requeue polls do not produce noise: `FinalizingDatabase`
fires only on a pass that issued a Delete, `FinalizingOpenBaoSecrets` only while
a backup PushSecret is still live:

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `FinalizingDatabase` | Normal | The pass issued a Delete for a MariaDB Database, User or Grant this Keystone controls (managed mode only) | `Cleaning up MariaDB Database, User, and Grant before removing Keystone` |
| `DatabaseFinalized` | Normal | The MariaDB cleanup is handed over (or, for a brownfield CR, has nothing to do); database finalizer released in the same pass | `MariaDB Database, User, and Grant marked for deletion; releasing finalizer` |
| `FinalizingOpenBaoSecrets` | Normal | Deletion begins while OpenBao backup PushSecrets are still live | `Cleaning up OpenBao backup PushSecrets before removing Keystone` |
| `OpenBaoSecretsFinalized` | Normal | Backup PushSecrets deleted; OpenBao finalizer released | `OpenBao backup PushSecrets deleted; releasing openbao-finalizer` |
| `RemoteChildrenAbandoned` | Warning | Deletion begins while the target cluster the CR named no longer resolves; the finalizers are released without touching what was written there | `Target cluster is no longer registered; releasing the finalizer without deleting the MariaDB Database, User, and Grant on it` |
| `ESOAdoptionTimedOut` | Warning | A backup PushSecret was not adopted by ESO within the bounded wait after deletion; the controller force-deletes it to release the finalizer | `PushSecret "<name>" not adopted by ESO within <timeout> of deletion; force-deleting to release the openbao-finalizer (the OpenBao kv-v2 path may be orphaned only if ESO is not running)` |
| `OpenBaoCleanupStalled` | Warning | A backup PushSecret stayed Terminating behind ESO's cleanup finalizer past the bounded gone-wait — ESO can no longer purge its kv-v2 path, typically because a namespace deletion reaped the SecretStore the purge authenticates through; the controller force-removes the PushSecret finalizers so the CR (and its namespace) can finish deleting | `ESO could not delete the OpenBao data behind PushSecret(s) [<names>] within <timeout> of deletion; the kv-v2 path(s) [<paths>] may still hold the backed-up keys — delete them by hand` |

**Source:** finalizer handlers in `keystone_controller.go`; `ESOAdoptionTimedOut`
and `OpenBaoCleanupStalled` from the adoption-wait and gone-wait passes in
`reconcile_secrets.go`

### Deployment Rollout

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `DeploymentRolloutComplete` | Normal | Deployment becomes ready during the `UpgradePhaseRollingUpdate` phase of an upgrade | `Deployment rollout complete during upgrade 2026.1 → 2026.2` |

**Source:** `reconcileDeployment` in `reconcile_deployment.go`

> **Note:** This event fires only during an active upgrade's rolling update phase.
> Normal steady-state Deployment readiness does not emit an event.

### Configuration

| Reason | Type | Trigger Condition | Example Message |
| --- | --- | --- | --- |
| `ExtraConfigOwnedKeyOverride` | Warning | `spec.extraConfig` overrides one or more operator-owned configuration keys (the per-service ownership registry) | `spec.extraConfig overrides operator-owned keys: [DEFAULT] use_stderr (container logs will no longer reach kubectl logs)` |

**Source:** `reconcileConfig` in `reconcile_config.go`

> **Note:** The event is gated on the `ExtraConfigHealthy=False` condition's
> message — it fires once on the transition into `False` and once more when the
> overridden-key set changes, never on the steady reconcile poll. Removing the
> overrides transitions the condition back to `ExtraConfigHealthy=True,
> Reason=NoOwnedKeysOverridden` without a further event. The condition is
> informational and is not aggregated into `Ready`.

---

## Alerting Configuration

Event reason strings are designed to be stable identifiers for alerting rules.
Use `kubectl get events --field-selector` to filter by reason:

```bash
# Watch for any bootstrap failure
kubectl get events --field-selector reason=BootstrapFailed -w

# Watch for upgrade-related warnings
kubectl get events --field-selector reason=ExpandFailed -w
kubectl get events --field-selector reason=MigrateFailed -w
kubectl get events --field-selector reason=ContractFailed -w

# Watch for schema drift
kubectl get events --field-selector reason=SchemaDriftDetected -w

# Watch for all Warning events from the keystone-controller
kubectl get events --field-selector type=Warning,reportingComponent=keystone-controller -w
```

### Prometheus Alertmanager Example

When using [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics)
with event metrics enabled, you can alert on specific event reasons:

```yaml
groups:
  - name: keystone-events
    rules:
      - alert: KeystoneBootstrapFailed
        expr: |
          increase(kube_event_count{
            reason="BootstrapFailed",
            involved_object_kind="Keystone"
          }[5m]) > 0
        for: 0m
        labels:
          severity: critical
        annotations:
          summary: "Keystone bootstrap failed"
          description: "The Keystone bootstrap Job has failed. Check the Job logs for details."

      - alert: KeystoneSchemaDrift
        expr: |
          increase(kube_event_count{
            reason="SchemaDriftDetected",
            involved_object_kind="Keystone"
          }[5m]) > 0
        for: 0m
        labels:
          severity: warning
        annotations:
          summary: "Keystone schema drift detected"
          description: "The database schema does not match the expected Alembic migration head."

      - alert: KeystoneUpgradePhaseFailed
        expr: |
          increase(kube_event_count{
            reason=~"ExpandFailed|MigrateFailed|ContractFailed",
            involved_object_kind="Keystone"
          }[5m]) > 0
        for: 0m
        labels:
          severity: critical
        annotations:
          summary: "Keystone upgrade phase failed"
          description: "An upgrade phase Job has failed. The upgrade is stalled and requires investigation."
```

---

## Event Flow

![The event flow of the Keystone operator: the sub-reconcilers that emit events, and for each the condition and the event it emits. KeystoneReconciler.Reconcile(): finalizers (deletionTimestamp set) emits Normal FinalizingDatabase when Delete issued on an owned MariaDB CR; Normal DatabaseFinalized when MariaDB cleanup done; Normal FinalizingOpenBaoSecrets when Backup PushSecrets still live; Warning ESOAdoptionTimedOut when ESO adoption wait exceeded; Warning OpenBaoCleanupStalled when ESO purge gone-wait exceeded; Normal OpenBaoSecretsFinalized when PushSecrets deleted; reconcileBootstrap() emits Warning AdminSecretInvalid when Admin Secret missing/invalid; Normal BootstrapComplete when Job succeeds; Warning BootstrapFailed when Job fails; reconcileDatabase(): Non-upgrade path emits Warning DBSyncFailed when db_sync fails; Warning SchemaDriftDetected when schema-check fails; Normal DatabaseSynced when Both succeed; Warning DBSyncMetricEmissionDeferred when Job-UID patch fails; Upgrade path emits Warning UpgradeTargetChanged when Tag changed mid-upgrade; Normal UpgradeAborted when Tag reverted mid-upgrade; Warning ImageReleaseMismatch when Tag reverted, digest kept; Warning VersionParseError when Version parse error; Warning DowngradeNotSupported when Downgrade attempted; Warning UpgradePathInvalid when Non-sequential upgrade; Warning ImageReleaseMismatch when Release bump, image unchanged; Normal UpgradeInitiated when Upgrade validated; Normal ExpandComplete when Expand succeeds; Warning ExpandFailed when Expand fails; Normal MigrateComplete when Migrate succeeds; Warning MigrateFailed when Migrate fails; Normal UpgradeComplete when Contract succeeds; Warning ContractFailed when Contract fails; reconcileFernetKeys() emits Normal FernetKeysGenerated when Initial Secret created; Normal FernetKeysRotated when Staged rotation applied; Warning RotationAnnotationInvalid when Malformed completion annotation; Warning RotationRejected when Staged key set rejected; reconcileCredentialKeys() emits Normal CredentialKeysGenerated when Initial Secret created; Normal CredentialKeysRotated when Staged rotation applied; Warning RotationAnnotationInvalid when Malformed completion annotation; Warning RotationRejected when Staged key set rejected; reconcilePasswordRotation() emits Normal AdminPasswordRotated when Staged rotation applied; Warning AdminPasswordRotationAnnotationInvalid when Malformed completion annotation; Warning AdminPasswordRotationRejected when Staged password rejected; reconcileDBConnectionSecret() emits Warning DatabaseMaxScaleBypassed when MaxScale named, not routed through; reconcileConfig() emits Warning ExtraConfigOwnedKeyOverride when spec.extraConfig overrides operator-owned keys (gated on transition into ExtraConfigHealthy=False, Reason=OwnedKeysOverridden); reconcileTrustFlush() emits Warning TrustFlushBypass when Legacy nil spec.trustFlush bypass; reconcileDeployment() emits Normal DeploymentRolloutComplete when Ready during upgrade rollout;](../../diagrams/service-keystone-events.svg)

The figure shows selected event flows from several sub-reconcilers. The
[Event Reasons Reference](#event-reasons-reference) describes every reason.
