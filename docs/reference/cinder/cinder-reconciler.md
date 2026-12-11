---
title: Cinder Reconciler Architecture
quadrant: operator
---

# Cinder Reconciler Architecture

The Cinder controller runs the shared table-driven pipeline
(`internal/common/reconcile`) with thirteen sequential sub-reconcilers and a
parallel group of four. Every step is instrumented under the `cinder_operator`
metrics prefix. A sequential step that returns a non-zero result or an error
stops the pipeline; all members of the parallel group run before its combined
result returns. Conditions and the requeue are persisted on every exit path
through the shared status skeleton.

The pass around the pipeline runs on `lifecycle.Service`
(`internal/common/lifecycle`), the shared driver of the service controllers. It
handles deletion before suspension, resolves the target cluster, installs the
finalizers one per pass, and then calls the pipeline;
[Operator Contracts](../operator-contracts.md#lifecycle-stages) describes the
stages for every controller.

Two Prometheus vectors cover the pipeline
(`cinder_operator_reconcile_duration_seconds`,
`cinder_operator_reconcile_errors_total`, the latter labelled by
`sub_reconciler` and `condition_type`). Three per-CR collector pairs cover the
Jobs: `cinder_operator_db_sync_total` and
`cinder_operator_db_sync_duration_seconds` for the schema migrations,
`cinder_operator_db_purge_*` for the recurring purge, and
`cinder_operator_service_remove_*` for a backend detach. Each pair is labelled
by `cinder` and `namespace`, and the counters carry the terminal `result`. The
Grafana dashboard `operators/cinder/dashboards/cinder-operator.json` reads them
under the uid `cinder-operator`.

Two more controllers run beside it, one per satellite kind. Each is the single
writer of its own CR's status and creates nothing.

## Pipeline

![The sub-reconciler pipeline of the Cinder operator. A pass runs its entries one after another and ends at the first that returns a requeue or an error: Secrets, DBConnectionSecret, TransportURLSecret, Backends, BackupBackend, NetworkPolicy, Config, Database, Scheduler, VolumeServices, BackupService, Deployment, DBPurge, then a parallel group of HTTPRoute, HealthCheck, HPA and VPA. Every member of the group starts, and the group returns the shortest requeue. Each step sets one condition; DBConnectionSecret, TransportURLSecret and Config report through SecretsReady. The three Secret steps hand on their digests and the broker egress port, Backends the backends and the NFS share hosts, BackupBackend the backup backend, and Config the name of the ConfigMap. NetworkPolicy reads the egress port and both backend projections, Database reads the ConfigMap name and the backend count, the four workload steps read the digests, Deployment sets status.endpoint, and DBPurge reads the ConfigMap name. Backends and BackupBackend never end the pass. The early exit and the full pass both end in the status write, which aggregates Ready from the sub-conditions and writes the status only when it changed.](../../diagrams/service-cinder-pipeline.svg)

The figure draws the pattern the Keystone operator set: a lane of steps that
ends the pass at the first requeue or error, and a group whose members all run.
[Reconciliation Flow](../keystone/keystone-reconciler.md#reconciliation-flow)
describes that pattern in full.

| Step | What it does | Condition |
| --- | --- | --- |
| Secrets | Gates on the selected secret store (`spec.secretStoreRef`, default `openbao-cluster-store`), then the ESO-synced database and service-user credential Secrets; digests the service-user password for the rollout annotation | `SecretsReady` |
| DBConnectionSecret | Materializes the pymysql DSN into the derived `{name}-db-connection` Secret and digests it; reports through `SecretsReady` | `SecretsReady` |
| TransportURLSecret | Materializes the `rabbit://` URL into the derived `{name}-transport-url` Secret, digests it, and resolves the broker port the NetworkPolicy step opens; reports through `SecretsReady` | `SecretsReady` |
| Backends | Renders every attached, credential-ready `CinderBackend` into its own content-hashed Secret and sweeps the base names nothing projects anymore. Waiting states never short-circuit the pipeline: with no backends, this step returns zero so later steps run; the `VolumeServices` step reports `VolumeServicesReady=False` with reason `NoBackends`. A backend's status flip re-enqueues through the watch | `BackendsReady` |
| BackupBackend | Renders the single attached, credential-ready `CinderBackupBackend`, under the same never-short-circuit contract | `BackupBackendReady` |
| NetworkPolicy | Creates and deletes the NetworkPolicy (auto-derived egress, including the broker port, one rule for the NFS exports and one rule for the networks the RBD backends name); refuses an empty ingress list (fail-closed) | `NetworkPolicyReady` |
| Config | Renders `cinder.conf` and `scheduler.conf` (plus `logging.ini` and `policy.yaml` when applicable) into an immutable content-addressed ConfigMap, and maintains the informational `ExtraConfigHealthy` condition. It deletes no earlier revision; see [Artefact history](#artefact-history). A failed read of the policy ConfigMap or the managed cache's server list writes no ConfigMap and ends the pass. A section carrying a control character is not re-rendered: the step returns the artefacts the live API Deployment currently mounts, so the running pods keep their last-good config. Failures report through `SecretsReady` with the reason `ConfigError` | `SecretsReady` |
| Database | Provisions and migrates the schema (MariaDB gate, `Database`/`User`/`Grant`, one `cinder-manage db sync` Job); a release bump instead runs the expand-migrate-contract flow; promotes `installedRelease`; sizes the SQL user's connection cap | `DatabaseReady` |
| Scheduler | Ensures the `{name}-scheduler` Deployment. No Service, no PodDisruptionBudget, no autoscaling: the scheduler takes its work off the bus. `SchedulerReady` turns True only once every replica runs the current pod template; a rollout still in progress reports `WaitingForScheduler` and one past its progress deadline `ProgressDeadlineExceeded`, without ending the pass | `SchedulerReady` |
| VolumeServices | Ensures one `{name}-volume-{backend}` Deployment per projected backend, deletes the Deployments of backends that left, reports `status.volumeServices`, and drives the detach of the backends that are being deleted | `VolumeServicesReady` |
| BackupService | Ensures the `{name}-backup` Deployment, or deletes it when no backup target is projected. It mounts every NFS volume backend's export and projects every RBD volume backend's keyring as well, because a backup reads the source volume itself | `BackupServiceReady` |
| Deployment | Ensures the API Deployment, its Service (port 8776) and the PDB, and stamps `status.endpoint` once every replica runs the current pod template. Until then it reports `WaitingForDeployment`, or `ProgressDeadlineExceeded` for a rollout that stalled behind available old pods, and requeues after 10 s. Mid-upgrade it flips the `RollingUpdate` phase to `Contracting` once the rollout has fully converged | `DeploymentReady` |
| DBPurge | Projects the `{name}-db-purge` CronJob and reports the newest terminal run it spawned. It runs before the parallel group rather than inside it, because it needs only the rendered config the Config step produced | `DBPurgeReady` |
| HTTPRoute | Full `spec.gateway` lifecycle; reflects the Gateway's Accepted condition | `HTTPRouteReady` |
| HealthCheck | HTTP GET of the cluster-local `/healthcheck` through the shared TTL probe cache | `CinderAPIReady` |
| HPA | Creates and deletes the HorizontalPodAutoscaler of the API Deployment | `HPAReady` |
| VPA | [`reconcileVPA`](../keystone/keystone-reconciler.md#reconcilevpa) applies or removes the VerticalPodAutoscalers of the API, scheduler, volume and backup Deployments through the shared VPA flow; a detached backend or a removed backup target loses its VPA with its Deployment | `VPAReady` |

`DBConnectionSecret`, `TransportURLSecret` and `Config` share `SecretsReady`
because all three produce artefacts that gate the same downstream graph. The
error counter's distinct `sub_reconciler` label identifies which step failed,
while the status contract stays minimal.

NetworkPolicy runs as soon as the Secret and backend steps have resolved the
inputs of its egress rules, ahead of the Database Jobs and the workload
Deployments. It applies the desired policy as it stands: a deleted backend
leaves the projection at once, so its export or Ceph networks leave the policy
on the pass that sees the deletion, while the detach still removes its volume
Deployment.

The four members of the parallel group have no inter-dependency. Each operates
on its own copy of the CR and sets exactly one condition, and the group merges
the conditions back before the status write.

## Conditions

The aggregate `Ready` is True (reason `AllReady`) when all fourteen
sub-conditions are True for the current generation and the pass succeeds. A
missing, stale or unready condition gives `NotAllReady`, and a failed pass with
all fourteen conditions current and true gives `ReconcileError`; see
[Ready aggregation](../operator-contracts.md#ready-aggregation). `ExtraConfigHealthy`
is outside the aggregate: it reports on an overlay the user owns
and must not depool a Cinder whose API serves fine.

| Type | True reasons | False reasons |
| --- | --- | --- |
| `SecretsReady` | `SecretsAvailable` | `TargetClusterUnavailable`, `SecretStoreNotReady`, `ClusterSecretStoreUnsupported`, `WaitingForDBCredentials`, `WaitingForServiceUserCredentials`, `WaitingForMessagingCredentials`, `ConfigError` |
| `BackendsReady` | `AllBackendsProjected`, `NoBackends` | `WaitingForBackends` |
| `BackupBackendReady` | `BackupBackendProjected`, `NoBackupBackend` | `WaitingForBackupBackend`, `MultipleBackupBackends` |
| `DatabaseReady` | `DatabaseSynced` | `ClusterNotReady`, `WaitingForDatabase`, `WaitingForConfig`, `ImageReleaseMismatch`, `DBSyncFailed`, `DBSyncInProgress`, `VersionParseError`, `DowngradeNotSupported`, `UpgradePathInvalid`, `UpgradeTargetChanged`, `ExpandInProgress`, `MigrateInProgress`, `UpgradeRollingUpdate`, `ContractInProgress`, `ExpandFailed`, `MigrateFailed`, `ContractFailed` |
| `SchedulerReady` | `SchedulerReady` | `WaitingForScheduler`, `ProgressDeadlineExceeded` |
| `VolumeServicesReady` | `AllVolumeServicesReady` | `NoBackends`, `WaitingForVolumeServices`, `ServiceRemoveJobFailed` |
| `BackupServiceReady` | `BackupServiceReady`, `BackupNotConfigured` | `WaitingForBackupService` |
| `DeploymentReady` | `DeploymentReady` | `WaitingForDeployment`, `ProgressDeadlineExceeded` |
| `CinderAPIReady` | `APIHealthy` | `APIUnhealthy`, `EndpointNotReady`, `HealthCheckTimeout`, `ConnectionFailed`, `HealthCheckFailed` |
| `HPAReady` | `HPAReady`, `HPANotRequired` | errors propagate |
| `VPAReady` | `VPAReady`, `VPANotRequired` | `VPANotInstalled`, `CapabilityProbeFailed`, `VPAError` |
| `NetworkPolicyReady` | `NetworkPolicyReady`, `NetworkPolicyNotRequired` | errors propagate |
| `HTTPRouteReady` | `HTTPRouteAccepted`, `HTTPRouteNotRequired` | `HTTPRouteNotAccepted`, `GatewayAPINotInstalled`, `CapabilityProbeFailed` |
| `DBPurgeReady` | `DBPurgeScheduled`, `DBPurgeSuspended` | `DBPurgeJobFailed` |
| `ExtraConfigHealthy` | `NoOwnedKeysOverridden` | `OwnedKeysOverridden` |

Three True reasons describe an absent configuration. `NoBackends` means no
volume backend is attached, and the API and scheduler still run.
`NoBackupBackend` means there is no backup target; `BackupNotConfigured` is the
backup-workload counterpart. `DBPurgeSuspended` is a separate operator-selected
state: a paused purge keeps its condition True while the metric stops
incrementing.

`TargetClusterUnavailable` is set when `spec.targetClusterRef` cannot be
resolved. On an active CR, this gate runs before the sub-reconcilers and
requeues after 15 seconds. If the target cannot be resolved before a finalizer
is added, the controller creates no children and adds no finalizer. If it
becomes unavailable after a finalizer exists, an active CR retains that
finalizer. During deletion, the controller waits for the target or follows the
remote-child abandonment path below. An attached satellite reports the same
reason on its own `CredentialsReady`. See
[Target Clusters](../target-clusters.md).

The two satellite controllers set `CredentialsReady`, `ConfigProjected` and
their own aggregate `Ready`. Their vocabulary lives with the kinds:
[CinderBackend](./cinder-backend-crd.md#conditions) and
[CinderBackupBackend](./cinder-backup-backend-crd.md#conditions).

### Suspension

`spec.suspend: true` ends every pass right after the deletion branch, before the
target cluster is resolved, a finalizer is added or any sub-reconciler runs.
`GateSuspend` in `internal/common/reconcile/suspend.go` sets `Suspended=True`
with reason `ReconciliationSuspended` and returns an empty result. Nothing
requeues the CR: no health probe runs, so the re-probe requeue stops as well.
The exception is a failed status write by the gate, on suspend or on resume.
On a 409 Conflict the gate logs the Info line
`status update conflict, requeueing` and requeues the pass after
`RequeueNextPass` (1 s), which retries the write. On any other failure it
returns the wrapped error, and controller-runtime retries the pass with its
error backoff.
`Ready` and `status.observedGeneration` keep the values of the last full pass,
and a spec change made meanwhile shows as `status.observedGeneration` below
`metadata.generation`. `Suspended` is never part of the `Ready` aggregation.
Clearing `spec.suspend` bumps the generation, which starts the next pass: the
gate removes the condition and the pass runs in full.

The rotations and rollouts the pipeline drives stop with it. The `spec.dbPurge`
CronJob keeps its schedule, because Kubernetes runs it without the operator. A
credential that changes outside the CR in the meantime, such as a password an
ESO resync delivers into a credential Secret, reaches the pods only after the
resume. Deleting a suspended CR runs the deletion path as usual, because it
comes before the gate.

The two events the gate emits are listed under
[Suspension](./cinder-events.md#suspension).

## Database

The Database step runs the shared provisioning flow first: a MariaDB cluster
gate and `Database`/`User`/`Grant` in managed mode, a no-op in brownfield. It
then waits for a rendered config, because the migration Jobs mount the config
ConfigMap as their whole config directory and an empty name would render a
volume the API server rejects (`DatabaseReady=False`, reason
`WaitingForConfig`).

Before either path advances release tracking, the step compares a tag-pinned
`spec.image` against `spec.openStackRelease`. The two fields are
separate, so that a digest-pinned image still resolves a schema, and nothing
else enforces that they agree: an image whose tag names a different release
would run the wrong `cinder-manage` binary against a schema already at its own
head, and the phase Jobs would exit 0 as no-ops while `installedRelease` was
promoted to a release the pods do not run. A mismatch sets
`DatabaseReady=False` under `ImageReleaseMismatch` and requeues. An image
without a tag and an unparseable tag carry no comparable release and are left
to the explicit `spec.openStackRelease` declaration; a patch suffix such as
`2026.1-p1` still matches `2026.1`.

Steady state is a single `{name}-db-sync` Job running `cinder-manage db sync`,
which applies every pending alembic revision in one idempotent pass. There is no
schema-check Job, so `SchemaDriftDetected` never fires for Cinder.
`installedRelease` is promoted on Job success.

### Connection cap

The MariaDB `User` is created with a `max_user_connections` cap sized for the
CR's own topology, because the mariadb-operator default of 10 is exceeded by the
default topology before a single request is served, and a cap below the fleet's
steady state does not degrade gracefully: the last processes to start fail their
pool with MySQL error 1226 and crash-loop their pod.

```text
(apiPods + 2) x uwsgiProcesses x (5 + uwsgiThreads - 1)
  + 5 x (schedulerReplicas + 2 + volumeDeployments + 1)
  + 2
```

`apiPods` is the autoscaling ceiling when an HPA owns the count, and the `+ 2`
beside it is the rolling-update surge pod plus one old pod that is still
Terminating. Each process pools up to five connections, oslo.db's
`max_pool_size`, which the rendered `[database]` section leaves at its default,
and an API process holds one more for every uWSGI thread beyond the first. The
second line is the single-writer services, each with a pool of its own: every
scheduler pod plus the surge pod and the Terminating pod of its rolling update,
every `cinder-volume` Deployment, and the one backup service (the last `+ 1`).
The `cinder-volume` and backup Deployments use the Recreate strategy, where the
old pod is gone before the new one starts, so they have no surge or Terminating
pod. The trailing `+ 2` is headroom for a migration Job overlapping the fleet. The
default topology (three API pods of two processes and four threads, one
scheduler and one backend) sizes to `(3+2)×2×(5+3) + 5×(1+2+1+1) + 2 = 107`.
Without a backend it comes to 102.

The cap rises in the pass that sizes it. It is lowered only once the API and
scheduler Deployments carry the new sizing in their
`cobaltcore.c5c3.io/sql-connection-cap` annotation, have finished their
rollout, run no more pods than the formula counts, and report no Terminating
pod; until then the operator keeps the higher live value on the `User` and logs
`holding the SQL user's connection cap until the fleet settles`.
The Terminating check reads `status.terminatingReplicas`, which a cluster
reports only with the feature gate `DeploymentReplicaSetTerminatingReplicas`
on, the default from Kubernetes 1.35. Without it, the hold ends once the
rollout has finished and the replica count is down, while a pod on its way out
can still hold its connections.

A scheduler that reconnects after a broker outage drains the casts queued while
it was gone, and every `create_volume` opens a session of its own. Sized at two
connections per process, the `cinder-broker-pod-kill` chaos suite's user was
capped at 16, the scheduler's `create_volume` failed with MySQL error 1226
before it could set the volume to `error`, and the volume stayed `creating`.

### Release upgrade

A `spec.openStackRelease` bump with the image in lockstep dispatches to the
shared expand-migrate-contract flow (`internal/common/database`), the same phase
machine Keystone and Glance run. The step validates the path against
`installedRelease` and rejects a downgrade or a non-sequential jump
(`VersionParseError`, `DowngradeNotSupported`, `UpgradePathInvalid`), then walks
four phases.

| Phase | What runs | Job |
| --- | --- | --- |
| `Expanding` | `cinder-manage db sync`. Cinder has no separate expand verb, and the sync is the same idempotent upgrade-to-head the steady state runs | `{name}-db-expand` |
| `Migrating` | `cinder-status upgrade check`, which reports readiness for the target release | `{name}-db-migrate` |
| `RollingUpdate` | No Job. The scheduler, the volume services, the backup service and the API roll onto the new image, in that order, because that is the order the pipeline ensures them in. Each step requeues until its Deployments have fully converged, so a later phase never runs against a process still on the old image | |
| `Contracting` | `cinder-manage db online_data_migrations`, the backfill the new schema needs, which the completed rollout makes safe | `{name}-db-contract` |

The upgrade check's exit code reports severity: 0 means no findings, 1 carries
warnings, and 2 means a check failed, typically because a volume's
`service_uuid` is NULL and Cinder will backfill it. None of these codes may
wedge an upgrade, so the phase Job normalises 0, 1 and 2 to a zero exit and lets
anything else fail. The real code travels in the pod's termination message,
which the operator turns into an `UpgradeCheckCompleted` or
`UpgradeCheckWarnings` event.

The message is read off the migrate Job's pod that succeeded, because the Job
runs each retry as a pod of its own and a failed attempt with exit 3 or more
sits beside the retry that completed. A Job without a succeeded pod is read off
its newest one. Only pods carrying the Job's UID count, so a pod that an earlier
migrate Job of the same name left behind is never read. The pods are listed
through the uncached API reader of the cluster that holds them. The operator
reads one pod's message once per Job and never watches pods, and a read through
the cached client would start an informer over every pod of the cluster that
the operator's `get`/`list` RBAC does not allow to watch. If the operator cannot
read the selected pod's termination message, or the uncached reader cannot
resolve the target cluster, it emits `UpgradeCheckCompleted` with the exit code
unavailable. If target-cluster client resolution fails before the pipeline
starts, the migrate step does not run and this event is not emitted on that
pass.

`installedRelease` is promoted only after the contract phase completes. That
promotion changes the `cinder.c5c3.io/installed-release` pod annotation, which
rolls the scheduler, the volume services and the backup service once more. Each
of them caches the RPC version its peers announced at startup, and the cache
pins the wire format for the life of the process, so the second roll is what
drops it. The API carries no such annotation: it rolled during `RollingUpdate`
and came up holding the new minimum.

The operator-facing walkthrough of the same flow, with the pre-flight checks and
the abort recipe, is [Cinder Upgrade Flow](./cinder-upgrade-flow.md).

## Volume services and the detach sequence

The VolumeServices step projects one Deployment per backend. Each
`cinder-volume` owns its backend through a host identity. Separate Deployments
let the operator restart one backend without restarting its siblings; a backend
whose export is unreachable likewise stays isolated from the others.

A deleted `CinderBackend` is held by the
`cinder.openstack.c5c3.io/service-remove` finalizer, and this step releases it,
one backend per pass, in name order:

1. The volume Deployment is deleted and the pass stops. A running
   `cinder-volume` reports itself in the service registry every few seconds;
   removing its entry while the process still runs would cause it to reappear.
2. Once a later pass finds the Deployment gone, the
   `{name}-{backend}-service-remove` Job runs `cinder-manage service remove
   cinder-volume {name}@{backend}` against the same database and with the same
   environment the volume service ran with. Exit code 2 is tolerated.
3. The backend's projection Secrets are swept whole, with no rollback history:
   they name an export this Cinder no longer serves.
4. The finalizer is released, a `ServiceRemoved` event is emitted on the Cinder,
   and the run feeds the `cinder_operator_service_remove_*` pair once per
   (backend, Job UID) tuple.

A failed Job stops at step 2 and keeps the finalizer:
`VolumeServicesReady=False` under `ServiceRemoveJobFailed` names the Job, and
deleting that Job retries the removal once the cause is understood.

## DBPurge

The DBPurge step runs sequentially, before the parallel group: it needs only the
rendered config the Config step produced. It projects the `{name}-db-purge`
CronJob on every pass with the settings `effectiveDBPurge` resolves, and it
takes its run visibility from the Jobs the CronJob spawned instead of from the
CronJob object. It lists the Jobs carrying the Cinder's common labels and
reports on the newest that reached a terminal state.

The command is `cinder-manage db purge <retentionDays>`, and the age is its
whole argument list. Neither 27.0.0 nor 28.0.0 accepts a `--max_rows` cap, so
there is no per-invocation bound to set. The purge issues one unbounded
`DELETE … WHERE deleted IS TRUE AND deleted_at < <age>` per table, all of them
in a single transaction. `spec.dbPurge.retentionDays` is therefore the only
lever on how much one run deletes; `spec.dbPurge.schedule` moves when a run
fires and nothing else, so it is no help against a backlog a single run cannot
finish.

Two CronJob settings bound what that costs. `ConcurrencyPolicy: Forbid` keeps a
run that outlasts its interval from being overtaken by the next firing, which is
what a first pass over a long backlog invites. `activeDeadlineSeconds: 3600`
catches a run that wedges instead of failing: an unschedulable pod, or a
`cinder-manage` blocked on a database lock. Either reaches a terminal `Failed`
state within the hour and surfaces as `DBPurgeReady=False` under
`DBPurgeJobFailed` with a matching Warning event, instead of leaving the
condition reporting a purge that never happened. A later successful run flips it
back to `True`. A CronJob suspended through `spec.dbPurge.suspend` keeps
`DBPurgeReady` at `True` under its own reason `DBPurgeSuspended`, because
nothing else would report it: a suspended CronJob never fires, so no run fails
and no event follows.

The hour is sized for a steady state that deletes a day of rows, which makes a
brownfield backlog the case the deadline is least forgiving of: a first pass
that runs past it is terminated mid-transaction, the database rolls the whole
thing back, and the next firing spends another hour on the same rows. Walk such
a backlog down instead of leaving it to a retention window a single run cannot
reach the end of. Suspend the CronJob, raise `spec.dbPurge.retentionDays` past
the age of the oldest soft-deleted row so the first run finds nothing to delete,
unsuspend, and lower it a step at a time, letting one run succeed at each step
before taking the next. `spec.dbPurge.suspend` exists for this pass.

The purge is also what finally removes the registry rows a detach leaves behind.
`cinder-manage service remove` flips the backend's `services` row to
`deleted=1`, and no other code path deletes it.

See [DBPurgeSpec](./cinder-crd.md#dbpurgespec) for the settings. The defaults
are 30 days of retention, a daily run at `1 0 * * *`, and an active CronJob.

## Artefact history

Every rendered artefact is content-hashed, so a change produces a new revision
next to the old ones: the config ConfigMap, each projected backend's Secret and
the backup target's Secret. The Config, Backends and BackupBackend steps never
delete an earlier revision of an artefact they still project. The history is
pruned after the pipeline, and only on a pass that converged:

- Nothing is deleted while any Deployment of the Cinder has not finished rolling
  onto its current pod template, because the pods of the previous ReplicaSet
  still mount the revisions it names.
- Each base name keeps its current revision plus three older ones, so a
  rollback has something to roll back to.
- A revision a Job still mounts is kept until that Job is gone, whatever its
  age: a migration or phase Job, a `service-remove` run, or a purge run started
  from an older CronJob template. The migration Jobs carry no label to select
  them by, so every Job in the namespace is read; a failed read deletes nothing.

A prune failure reports through `SecretsReady` with the reason `ConfigError`.
The projection Secrets of a backend or backup target this Cinder no longer
projects are swept whole by the Backends and BackupBackend steps, with no
history, since they name an export the Cinder no longer serves.

## Requeue semantics

| Interval | Constant | Used by |
| --- | --- | --- |
| 1s | `RequeueNextPass` | After a finalizer add, and after the `RollingUpdate` to `Contracting` flip |
| 10s | `RequeueDeploymentPolling` | Deployment readiness polling, the rollout wait of every workload step, and each stage of a detach |
| 15s | `RequeueSecretPolling` | The secret-store and credential gates, the derived-Secret steps, an unresolvable target cluster, and the satellite controllers' projection backstop |
| 30s | `RequeueDatabaseWait` | The MariaDB gate, the db-sync wait, the config wait, and the finalizer hold on the pass that issued a MariaDB Delete |
| 30s | `RequeueUpgradeWait` | The expand, migrate and contract phase Jobs |
| 10s / 30s TTL | health-check retry, probe cache | A failed `/healthcheck` probe retries; a passing one is reused within the TTL, and a converged pass requeues when that entry expires |

## Watches and indexes

The Cinder controller `Owns` its Deployment, Service, ConfigMap, Secret,
PodDisruptionBudget, HorizontalPodAutoscaler, NetworkPolicy, Job and CronJob.
The CronJob is in that list for its `status.active`: the list changes as each
spawned run starts and finishes, which is what wakes the reconcile that
refreshes `DBPurgeReady`. The HTTPRoute joins the set only when the Gateway API
CRD is installed on the management cluster; otherwise `spec.gateway` surfaces
`HTTPRouteReady=False / GatewayAPINotInstalled` instead of crashing the
controller. A probe the API server does not answer (anything but a no-match)
fails the operator's start after three attempts, so the operator never starts
without the watch for a kind its cluster serves at that moment. A CR that
names a target cluster has the kind probed against that
cluster's RESTMapper on every pass, and the same children are watched once more
on the clusters a CR can project onto, using ownership labels.

Beyond the owned set it watches:

- Secrets, mapped to the Cinder CRs that reference them by name through the
  `spec.secretRefs.name` field index (the union of
  `spec.database.secretRef.name`, `spec.serviceUser.secretRef.name` and
  `spec.messaging.secretRef.name`) or own them through an owner reference, and
  to the parent Cinder of every `CinderBackend` whose key Secret they are,
  through the CinderBackend `spec.secretRefs.name` field index
  (`spec.rbd.keySecretRef.name`), and to the parent Cinder of the
  `CinderBackupBackend` whose key Secret they are, through the
  CinderBackupBackend `spec.secretRefs.name` field index
  (`spec.rbd.keySecretRef.name`). A Secret an RBD backend references therefore
  enqueues the backend's parent, so a rotated key re-renders the backend's
  Secret and rolls its volume service and the backup service; a Secret an RBD
  backup target references re-renders the target's Secret and rolls the backup
  service. A Secret that matches several watch mappings yields one reconcile
  request.
- MariaDB clusters referenced by `spec.database.clusterRef`, so an upstream
  database outage reflects in `DatabaseReady` without waiting for a periodic
  requeue.
- Both the cluster-scoped `ClusterSecretStore` and the namespaced `SecretStore`
  a Cinder can select, so a store-backend outage reflects in `SecretsReady`.
  The `ClusterSecretStore` watch is not registered when the operator runs with
  `--namespace`.
- ConfigMaps named by `spec.policyOverrides.configMapRef`, mapped to the Cinder
  CRs that name them through the `spec.policyOverrides.configMapRef.name` field
  index. The user owns that ConfigMap, so `Owns` never sees it. An edit renders
  a new `policy.yaml` revision, and a missing ConfigMap that appears again ends
  the `ConfigError` wait at watch latency instead of after the error backoff.
  The ConfigMap is read on the cluster the workloads run on, so the watch is
  engaged on the management cluster and on every target cluster, and an event
  counts only when it comes from the cluster the Cinder projects onto.
- `CinderBackend` and `CinderBackupBackend`, mapped to their parent through the
  two `spec.cinderRef.name` field indexes, with no generation predicate: the
  status flip to `CredentialsReady=True` and the deletion timestamp are the
  signals. Both satellite watches stay local, because these CRs live on the
  management plane.

The Cinder reconciler registers all six field indexes at setup, so it has to
be set up before the two satellite controllers. Each satellite controller in
turn watches its parent Cinder with no generation predicate: the rendered
section landing in a Deployment is the wake signal its `ConfigProjected` gate
waits on.

## Rotation and deletion

Credential rotation happens at the OpenBao source. The service-user password,
the assembled DSN and the transport URL are all environment-delivered, so a
restart is required for a rotation to take effect. The three credential steps
digest each value into a pod-template annotation
(`cinder.c5c3.io/authtoken-hash`, `cinder.c5c3.io/db-connection-hash`,
`cinder.c5c3.io/transport-url-hash`), so a changed digest rolls the workloads
that carry it.

Deletion runs the `cinder.openstack.c5c3.io/finalizer`. In managed mode it
deletes the MariaDB `Database`/`User`/`Grant` CRs this Cinder controls through
`database.FinalizeOwnedResources`, each with a UID and resourceVersion
precondition, before the owner-ref chain disappears. A pass that issued a
Delete emits `FinalizingDatabase` and holds the finalizer for one more pass;
the next pass emits `DatabaseFinalized`, releases the finalizer, drops the
per-CR metrics and evicts the health probe cache. A brownfield CR deletes
nothing. Every other owned resource is namespace-scoped with a controller
owner reference, so Kubernetes garbage collection reclaims it. A CR whose target
cluster was deregistered in the meantime cannot reach any of it: the finalizer
is released against no cleanup at all, a `RemoteChildrenAbandoned` Warning names
what stays behind, and the CR leaves etcd instead of hanging in Terminating.

Deleting a Cinder does not unregister its volume services. The registry lives in
the database that is being torn down, so a `CinderBackend` whose parent is
already gone releases its finalizer unconditionally and records a
`ServiceRemoveSkipped` event.

Each finalizer release is one update through `commonreconcile.RemoveFinalizer`:
the Cinder finalizer, the remote-children finalizer that
`commonreconcile.SweepRemoteChildren` releases for a CR naming a target
cluster, and the service-remove finalizer of a `CinderBackend`. A 404 on the
update means an earlier pass already released the object, and the pass ends.
The Cinder's metrics and probe cache entry are dropped all the same, while
`ServiceRemoveSkipped` and `ServiceRemoved` are recorded only for a release the
pass wrote. A 409 means the pass read a stale copy: it logs the Info line
`finalizer removal conflict, requeueing` and requeues after `RequeueNextPass`
(1 s), so the next pass releases from a fresh read. Any other failure returns
the wrapped error, and controller-runtime retries the pass with its error
backoff.
