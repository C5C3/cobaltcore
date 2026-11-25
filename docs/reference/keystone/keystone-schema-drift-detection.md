---
title: Keystone Schema Drift Detection
quadrant: operator
---

# Keystone Schema Drift Detection

Reference documentation for the Keystone schema drift detection feature.
After the `db_sync` Job completes successfully, the operator runs
`keystone-manage db_sync --check`. This read-only check reports whether the
database still needs expand, migrate, or contract migrations before Keystone
pods serve traffic.

For the reconciler architecture and sub-reconciler contracts, see
[Keystone Reconciler Architecture](./keystone-reconciler.md). For the upgrade flow
(which has its own schema validation), see
[Keystone Upgrade Flow](./keystone-upgrade-flow.md).

---

## Overview

The schema-check Job is inserted into the `reconcileDatabase` flow as a second stage
after `db_sync`, before `DatabaseReady` is set to `True`. It is implemented as a
separate Kubernetes Job (not an init container) because:

1. It reuses the existing `job.RunJob` infrastructure with pod-spec hash comparison
   for stale detection.
2. It allows an independent `backoffLimit` (2 vs 4 for `db_sync`) to fail faster on
   permanent schema drift while still retrying transient database connection failures.
3. The completed Job lingers as the `job.RunJob` pod-spec-hash state record;
   `ttlSecondsAfterFinished` is intentionally left unset so the TTL-after-finished
   controller cannot delete the finished Job and trigger re-creation on the next
   reconcile.
4. It cleanly separates the write operation (`db_sync`) from the read-only verification
   (`schema-check`).

The schema-check Job applies only to the non-upgrade (simple `db_sync`) path. The
upgrade flow (expand-migrate-contract) has its own validation via Alembic's
`_validate_upgrade_order` check.

---

## Data Flow

![The database step of the Keystone operator with the schema check. reconcileDatabase first waits for the MariaDB resources in managed mode and hands an upgrade path to reconcileUpgrade. The existing db_sync Job sets DatabaseReady=False/DBSyncFailed and returns the error when it failed, DatabaseReady=False/DBSyncInProgress with a 30s requeue while it runs, and proceeds to the schema check when it is done. The schema-check Job runs keystone-manage db_sync --check, sets DatabaseReady=False/SchemaDriftDetected and returns the error when it failed, DatabaseReady=False/SchemaCheckInProgress with a 30s requeue while it runs, and proceeds when it is done. Then, if spec.image.tag is non-empty, status.installedRelease is set to that tag; DatabaseReady=True/DatabaseSynced is set with a message that includes revision verified.](../../diagrams/service-keystone-schema-check-flow.svg)

---

## Schema Check Job

### Job Specification

| Field | Value |
| --- | --- |
| Name | `{name}-schema-check` |
| Image | `spec.image.Reference()` (tag- or digest-pinned) |
| Command | `/bin/sh -eu -c`: `keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ db_sync --check` |
| BackoffLimit | 2 |
| TTLSecondsAfterFinished | not set |
| RestartPolicy | `Never` |
| SecurityContext | PSS Restricted profile via `restrictedSecurityContext()` |
| Config mount | Keystone configuration ConfigMap at `/etc/keystone/keystone.conf.d/` (read-only) |

The Job shares the same Keystone container image, SecurityContext, and config volume
mount as the `db_sync` Job. The differences are:

| Property | db_sync | schema-check |
| --- | --- | --- |
| BackoffLimit | 4 | 2 |
| TTLSecondsAfterFinished | not set | not set |
| Command | `/bin/sh -eu -c`: `scripts/db_sync_reset.py`, then `keystone-manage db_sync` | `/bin/sh -eu -c` with embedded Python script |

### Stale Job Detection

The schema-check Job uses the same `job.RunJob` infrastructure as `db_sync`. If the
operator detects a completed schema-check Job whose pod template spec differs from
the desired spec (e.g., after an operator upgrade changes the container image), the
stale Job is deleted and a new one is created. This ensures the verification always
runs with the current image.

---

## Schema Check Command

`keystoneJobSetParams` configures the schema-check Job to run
`keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ db_sync --check`.
It uses the same image, configuration mount, and database connection Secret as
the `db_sync` Job. The controller code documents exit code 0 as up to date and
exit codes 1–4 as requiring expand, migrate, or contract migrations.

### Check and failure handling

The shared `ReconcileSyncJobs` flow runs this Job only after `db_sync`
completes. A running Job sets `DatabaseReady=False/SchemaCheckInProgress` and
requeues after 30 seconds. A failed Job sets `DatabaseReady=False/SchemaDriftDetected`
and returns an error, which controller-runtime retries with backoff. The
repository configures no separate script that queries `alembic_version` or
compares revision strings.

### Safety Properties

- **Read-only** -- The Keystone job parameters identify `db_sync --check` as a
  read-only schema verification command. It runs after `db_sync` completes.
- **Idempotent** -- Running the schema check multiple times produces the same result,
  assuming no concurrent schema changes.
- **Same connection** -- The `db_sync` and schema-check Jobs use the same
  derived database connection Secret and configuration mount.

### Error Scenarios

| Scenario | Outcome |
| --- | --- |
| `db_sync --check` returns 0 | The Job completes; after all configured sync checks finish, the flow sets `DatabaseReady=True/DatabaseSynced`. |
| `db_sync --check` returns 1–4 | Keystone reports pending migration phases; the failed Job sets `DatabaseReady=False/SchemaDriftDetected` and returns an error. |
| Command or database error | The Job fails; inspect its logs for the command output. The flow sets `DatabaseReady=False/SchemaDriftDetected` and returns an error. |

---

## Condition Reasons

The `DatabaseReady` condition reflects schema-check state with specific reasons:

### Progress Reasons

| Reason | Description |
| --- | --- |
| `SchemaCheckInProgress` | The schema-check Job is running or pending. Reconciler requeues with 30s interval. |

### Success Reasons

| Reason | Description |
| --- | --- |
| `DatabaseSynced` | Both `db_sync` and schema-check completed successfully. The condition message includes `"revision verified"` to indicate the schema check passed. |

### Failure Reasons

| Reason | Description |
| --- | --- |
| `SchemaDriftDetected` | The schema-check Job failed, including when `db_sync --check` reports pending migration phases or encounters a command or database error. The operator returns an error (not just a requeue), so the failure is visible in controller logs. |

All conditions include `ObservedGeneration` set to `keystone.Generation`.

---

## Interaction with Upgrade Flow

The schema-check Job runs only on the **non-upgrade** (simple `db_sync`) path. The
expand-migrate-contract upgrade flow has its own validation through Alembic's
`_validate_upgrade_order` check, which ensures expand, migrate, and contract steps
execute in the correct order.

When the upgrade flow completes, the contract phase sets `DatabaseReady=True` with
reason `DatabaseSynced` and a message indicating the upgrade versions. No separate
schema-check Job is created during upgrades.

---

## Interaction with InstalledRelease

The `status.installedRelease` field is set only after **both** `db_sync` and
schema-check complete successfully. If `db_sync` succeeds but the schema-check fails
(drift detected), `installedRelease` is **not** updated to the new tag. This prevents
the operator from recording a successful deployment when the database schema is in an
inconsistent state.

---

## Troubleshooting

### Checking Schema Check Status

Inspect the `DatabaseReady` condition for schema-check-specific reasons:

```bash
kubectl get keystone <name> -o jsonpath='{.status.conditions[?(@.type=="DatabaseReady")]}'
```

During a schema check, this shows:

```json
{
  "type": "DatabaseReady",
  "status": "False",
  "reason": "SchemaCheckInProgress",
  "message": "schema-check job is running",
  "observedGeneration": 3
}
```

On successful completion:

```json
{
  "type": "DatabaseReady",
  "status": "True",
  "reason": "DatabaseSynced",
  "message": "Database schema is up to date (revision verified)",
  "observedGeneration": 3
}
```

### Inspecting the Schema Check Job

```bash
kubectl get job <name>-schema-check
kubectl logs job/<name>-schema-check
kubectl describe job/<name>-schema-check
```

### Common Issues

#### SchemaDriftDetected

**Symptom:** `DatabaseReady=False`, reason `SchemaDriftDetected`.

**Possible causes:**

1. `db_sync --check` reports that expand, migrate, or contract migrations remain.
2. The check command failed, for example because the database is unreachable.

**Resolution:**

1. Check the schema-check Job logs for the specific error:
   ```bash
   kubectl logs job/<name>-schema-check
   ```
2. Confirm that the `db_sync` Job completed against the intended database with the
   expected Keystone image and connection settings.
3. If the check command reports pending migration phases, investigate why `db_sync`
   did not bring the schema up to date before repairing the database.
4. After resolving the root cause, delete the failed Job to allow the operator to
   retry:
   ```bash
   kubectl delete job <name>-schema-check
   ```

#### SchemaCheckInProgress Stuck

**Symptom:** `DatabaseReady=False`, reason `SchemaCheckInProgress` for an extended
period.

**Possible causes:**

1. The schema-check pod is stuck in `Pending` (resource constraints, node scheduling).
2. The database is unreachable, causing the script to hang on connection.

**Resolution:**

1. Check pod status: `kubectl get pods -l job-name=<name>-schema-check`
2. Check pod events: `kubectl describe pod -l job-name=<name>-schema-check`
3. Verify database connectivity from within the namespace.

---

## Limitations

1. **The controller does not expose a revision hash.** The `DatabaseSynced`
   condition message uses the static `"revision verified"` marker. The controller
   does not parse a revision hash from the completed Job. Inspect the Job logs for
   the `db_sync --check` command output:
   ```bash
   kubectl logs job/<name>-schema-check
   ```

2. **Non-upgrade path only.** Schema drift detection runs only after the simple
   `db_sync` path. The expand-migrate-contract upgrade flow relies on Alembic's
   built-in validation.

3. **Schema-check Job resources.** The schema-check Job takes its resources,
   priority class and node placement from `spec.jobs`, falling back to
   `spec.deployment` (see [JobSpec](./keystone-crd.md#jobspec)). Unset, it
   requests `70m` CPU and runs with `368Mi` memory as request and limit.

4. **Transient connectivity failures.** The `backoffLimit: 2` provides limited retry
   for transient database connectivity issues. If the database is temporarily
   unreachable, the schema-check may fail with `SchemaDriftDetected` even though the
   schema is correct. Deleting the failed Job triggers a retry on the next reconcile.
