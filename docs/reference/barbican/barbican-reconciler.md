---
title: Barbican Reconciler Architecture
quadrant: operator
---

# Barbican Reconciler Architecture

The Barbican controller runs the shared table-driven pipeline
(`internal/common/reconcile`) with twelve sub-reconcilers. Every step is
instrumented under the `barbican_operator` metrics prefix. Sequential steps
stop at the first non-zero result or error; the parallel group runs all members
and returns the shortest requeue. For pipeline outcomes, the shared status
skeleton aggregates conditions and writes status only when it changes. The
controller returns the requeue result separately. A second reconciler in the
same manager owns the attached
[`BarbicanSecretStore`](./barbican-secret-store-crd.md) CRs.

The pass around the pipeline runs on `lifecycle.Service`
(`internal/common/lifecycle`), the shared driver of the service controllers. It
handles deletion before suspension, resolves the target cluster, installs the
finalizers one per pass, and then calls the pipeline;
[Operator Contracts](../operator-contracts.md#lifecycle-stages) describes the
stages for every controller.

Two Prometheus vectors cover the pipeline
(`barbican_operator_reconcile_duration_seconds`,
`barbican_operator_reconcile_errors_total`, the latter labelled by
`sub_reconciler` and `condition_type`). Five per-CR collectors cover the Jobs
and the store credentials: `barbican_operator_db_sync_total` and
`barbican_operator_db_clean_total`, each labelled by `barbican`, `namespace`,
and the terminal `result`; `barbican_operator_db_sync_duration_seconds` and
`barbican_operator_db_clean_duration_seconds`, labelled by `barbican` and
`namespace`; and `barbican_operator_secretstore_remints_total`, labelled by
`store`, `namespace`, and a `trigger` of `proactive` (the operator refreshed the
AppRole secret ID before its TTL lapsed) or `reactive` (the server had already
rejected it). The split shows whether the schedule refreshes credentials before
they expire or only after the server rejects them. The Job series are dropped
when a Barbican's finalizer completes. The secret-ID refresh series is keyed by
the store CR, so the store controller drops it when a pass observes that store's
deletion.

## Pipeline

![The sub-reconciler pipeline of the Barbican operator. A pass runs its entries one after another and ends at the first that returns a requeue or an error: Secrets, DBConnectionSecret, SecretStores, NetworkPolicy, Config, DBClean, Database, Deployment, then a parallel group of HTTPRoute, HealthCheck, HPA and VPA. Every member of the group starts, and the group returns the shortest requeue. Each step sets one condition; DBConnectionSecret and Config report through SecretsReady. Secrets hands on the digest of the service-user password, DBConnectionSecret the digest of the DSN, SecretStores the store projection, which NetworkPolicy and Config read, and Config the name of the config Secret, which DBClean and Database read. Deployment reads the projection and the two digests and sets status.endpoint. SecretStores never ends the pass. The early exit and the full pass both end in the status write, which aggregates Ready from the sub-conditions and writes the status only when it changed.](../../diagrams/service-barbican-pipeline.svg)

The figure draws the pattern the Keystone operator set: a lane of steps that
ends the pass at the first requeue or error, and a group whose members all run.
[Reconciliation Flow](../keystone/keystone-reconciler.md#reconciliation-flow)
describes that pattern in full.

| Step | What it does | Condition |
| --- | --- | --- |
| Secrets | Gates on the selected External Secrets store (`spec.secretStoreRef`, default `openbao-cluster-store`), then the ESO-synced database and service-user credential Secrets; digests the service-user password for the rollout annotation | `SecretsReady` |
| DBConnectionSecret | Creates the pymysql DSN in the derived `{name}-db-connection` Secret and digests it; **reports through `SecretsReady`** | `SecretsReady` |
| SecretStores | Aggregates the attached, credential-ready `BarbicanSecretStore`s into the secret-store sections of `barbican.conf`, records what it projected, and resolves the OpenBao egress hosts | `SecretStoresReady` |
| NetworkPolicy | Creates/deletes the NetworkPolicy (auto-derived DNS, database, Keystone, cache, and OpenBao egress); refuses an empty ingress list (fail-closed) | `NetworkPolicyReady` |
| Config | Renders `barbican.conf` and `barbican-api-paste.ini` (plus `policy.yaml` when applicable) into an immutable content-hashed Secret and records the `ExtraConfigHealthy` guard. The history is pruned down to three only once the pass has converged. On an invalid projection it re-renders nothing and returns the Secret name the live Deployment mounts. **Reports through `SecretsReady`** (failure reason `ConfigError`) | `SecretsReady` |
| DBClean | Projects the `{name}-db-clean` CronJob against the rendered config and reports the newest terminal run it spawned; once that run completed, deletes the failed runs created before it, with background propagation | `DBCleanReady` |
| Database | Provisions the schema (MariaDB cluster gate, `Database`/`User`/`Grant` in managed mode), gates the requested release against the installed one, runs the `{name}-db-sync` Job, promotes `installedRelease`, then runs the `{name}-db-index` Job that builds the list-query indexes | `DatabaseReady` |
| Deployment | Ensures the API Deployment, Service (port 9311), and PDB, narrows the Service selector to the API component once the rollout has converged, and stamps `status.endpoint` once every replica runs the current pod template (`deployment.RolledOut`); until then `DeploymentReady` stays `False` with `WaitingForDeployment`. It creates nothing while the projection is invalid | `DeploymentReady` |
| HTTPRoute | Full `spec.gateway` lifecycle; reflects the Gateway's Accepted condition. It renders no request timeout, since barbican answers short JSON requests and the gateway implementation's default is the right cap | `HTTPRouteReady` |
| HealthCheck | HTTP GET of the cluster-local `/healthcheck` app through the shared TTL probe cache. The paste composite routes that path outside the authtoken pipeline, so a 2xx means the WSGI app serves requests without a token or a database round trip | `BarbicanAPIReady` |
| HPA | Creates/deletes the HorizontalPodAutoscaler | `HPAReady` |
| VPA | [`reconcileVPA`](../keystone/keystone-reconciler.md#reconcilevpa) applies or removes the VerticalPodAutoscaler of the API Deployment through the shared VPA flow; reports `VPANotInstalled` for an opt-in on a cluster without the VPA | `VPAReady` |

`DBConnectionSecret` and `Config` reuse `SecretsReady` instead of a dedicated
`ConfigReady` condition, the same mapping the sibling operators use: both
produce Secret artefacts that gate the same downstream graph, so a distinct
`sub_reconciler` label on the error counter disambiguates them during triage
while the status contract stays minimal.

Two orderings in that chain are decisions rather than data dependencies:

- **DBClean runs ahead of Database.** The clean-up's bulk `DELETE`s contend with
  the DDL locks a schema migration holds, so the CronJob has to be suspended for
  the length of a migration. The pipeline short-circuits at the Database step
  for as long as the sync Job runs, which means a step placed behind it is never
  reached during the one window that needs pausing. Its only input is the
  rendered config the CronJob mounts, which the Config step above already
  produced. The pause ends when `installedRelease` is promoted, which happens
  before the `{name}-db-index` Job runs, so a clean-up that fires during an
  index build runs its `DELETE`s beside it. A single MariaDB admits them as
  concurrent writes; on a Galera cluster they wait behind the build like every
  other write. The window is as long as the build: seconds on a fresh install,
  24.5 seconds for 5,370,391 `secrets` rows on one node.
- **SecretStores never short-circuits.** Every waiting state of that step (a
  store whose spec changed since its credentials were checked, no default,
  several defaults, several OpenBao stores, an unreadable credentials Secret)
  returns a zero result and no error, so a first install proceeds to the steps
  that report what is missing. A store's status flip re-enqueues the
  parent through the `BarbicanSecretStore` watch, which is a faster signal than
  any requeue interval.

NetworkPolicy runs right behind SecretStores, which resolves its OpenBao hosts,
so the clean-up CronJob, the migration Jobs and the API pods start under the
policy the current spec and stores request. A store that leaves a valid
projection takes its host out of the policy on that pass, before the API pods
roll onto the config without it.

The four members of the parallel group have no inter-dependency once the
Deployment and Service exist. Each works on its own copy of the CR, sets one
condition type, and always sets it, so a cluster without Gateway API or without
autoscaling still resolves the aggregate through the `NotRequired` reasons.

## Conditions

The aggregate `Ready` condition is `True` (reason `AllReady`) when all ten
sub-conditions are `True` for the current generation and the pass succeeds. A
missing, stale or unready condition gives `NotAllReady`, and a failed pass with
all ten conditions current and true gives `ReconcileError`; see
[Ready aggregation](../operator-contracts.md#ready-aggregation).

| Type | True reasons | False reasons |
| --- | --- | --- |
| `SecretsReady` | `SecretsAvailable` | `TargetClusterUnavailable`, `SecretStoreNotReady`, `ClusterSecretStoreUnsupported`, `WaitingForDBCredentials`, `WaitingForServiceUserCredentials`, `ConfigError` |
| `SecretStoresReady` | `AllStoresProjected` | `NoDefaultSecretStore`, `MultipleOpenBaoStores`, `WaitingForSecretStores` |
| `DBCleanReady` | `DBCleanScheduled`, `DBCleanSuspended` | `DBCleanJobFailed`, `DBCleanBlocked`, `WaitingForSecretStores` |
| `DatabaseReady` | `DatabaseSynced` | `WaitingForSecretStores`, `WaitingForDatabase`, `DBSyncInProgress`, `DBSyncFailed`, `DBIndexInProgress`, `DBIndexFailed`, `VersionParseError`, `DowngradeNotSupported`, `UpgradePathInvalid`, `ImageReleaseMismatch`, plus the shared cluster-gate reason the provisioning flow sets while the referenced MariaDB is unavailable |
| `DeploymentReady` | `DeploymentReady` | `WaitingForSecretStores`, `WaitingForDeployment` |
| `BarbicanAPIReady` | `APIHealthy` | `APIUnhealthy`, `HealthCheckTimeout`, `ConnectionFailed`, `HealthCheckFailed`, plus the shared pre-endpoint wait the probe flow sets before `status.endpoint` is stamped |
| `HPAReady` | `HPAReady`, `HPANotRequired` | — (errors propagate) |
| `VPAReady` | `VPAReady`, `VPANotRequired` | `VPANotInstalled`, `CapabilityProbeFailed`, `VPAError` |
| `NetworkPolicyReady` | `NetworkPolicyReady`, `NetworkPolicyNotRequired` | — (errors propagate) |
| `HTTPRouteReady` | `HTTPRouteAccepted`, `HTTPRouteNotRequired` | `HTTPRouteNotAccepted`, `GatewayAPINotInstalled`, `CapabilityProbeFailed` |

`TargetClusterUnavailable` is set ahead of every sub-reconciler, when
`spec.targetClusterRef` names a target cluster that is not registered or no
longer resolves. The message carries the resolver's error, the CR requeues after
15 seconds and acquires no finalizer, and nothing is created on any cluster. The
attached `BarbicanSecretStore` reports the same reason on `CredentialsReady`.
See [Target Clusters](../target-clusters.md).

`WaitingForSecretStores` appears on four condition types. On
`SecretStoresReady` it reports a credentials Secret this pass could not read, or
an attached store whose spec changed since its controller last checked the
credentials. On
`DBCleanReady`, `DatabaseReady`, and `DeploymentReady` it reports the cascade a
missing default store causes: the CronJob and the migration Job have no config
Secret to mount, and the API pods have no store to resolve secrets through.

`DBCleanSuspended` is a True reason twice over, once for
`spec.dbClean.suspend` and once for the pause a schema convergence imposes. The
migration pause reports `DBCleanBlocked` and `False` instead when the release
gate rejected the transition it is waiting for: nothing is running, the
convergence is not coming, and the backlog grows until `spec.openStackRelease`
and `spec.image` are corrected.

One further condition is set and never aggregated. `ExtraConfigHealthy` reports
whether `spec.extraConfig` overrides an operator-owned key: `True` with reason
`NoOwnedKeysOverridden`, `False` with reason `OwnedKeysOverridden` and a message
naming each overridden key. It stays out of the sub-condition list so an
override the operator honors reports itself without holding the aggregate down.
The three credential overrides that would already have done their damage by the
time a condition could report them are refused at admission; see
[Defaulting and validation](./barbican-crd.md#defaulting-and-validation).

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

The rotations and rollouts the pipeline drives stop with it. The `spec.dbClean`
CronJob keeps its schedule, because Kubernetes runs it without the operator. A
credential that changes outside the CR in the meantime, such as a password an
ESO resync delivers into a credential Secret, reaches the pods only after the
resume. Deleting a suspended CR runs the deletion path as usual, because it
comes before the gate.

The two events the gate emits are listed under
[Suspension](./barbican-events.md#suspension).

## Secret-store aggregation

The SecretStores step lists the attached stores through the
`spec.barbicanRef.name` field index, sorts them by name so the rendered sections
and the config Secret's content hash are stable across passes, and keeps the
ones whose `CredentialsReady` condition is True for the store's current
generation. It never consults the store's aggregate `Ready`, which also requires
`ConfigProjected` and would deadlock, since `ConfigProjected` only turns True
after this step projects the store.

A store whose `CredentialsReady` is still True for an older generation holds
the whole projection. Its spec changed, and its controller has not checked the
new one yet: projecting without it would de-project its section and strand
every secret written through it, and projecting with it would put a server URL
nobody has checked into the config and the egress rules. The step sets
`SecretStoresReady=False` with reason `WaitingForSecretStores` and a message
naming the store, keeps the egress hosts the last valid projection recorded,
and the pods keep their last-good config. The store's next status write wakes
the Barbican through the store watch.

What it renders into the one content-hashed config Secret:

- `[secretstore]`, the process-global registry, carrying
  `enable_multiple_secret_stores = true` and a `stores_lookup_suffix` list of
  the ready store names.
- One `[secretstore:<name>]` per ready store, each with
  `secret_store_plugin = vault_plugin`. The default store's section also carries
  `global_default = True`; the option is written on that store alone, since a
  second global default is a configuration error barbican refuses to start with.
- `[vault_plugin]`, derived from the default store alone. It is process-global,
  and the single-OpenBao-store rule guarantees the default is the only store
  that can contribute to it.

`approle_secret_id` is never rendered. The AppRole secret ID reaches the pods as
the `OS_VAULT_PLUGIN__APPROLE_SECRET_ID` environment variable, sourced from the
Secret the store itself owns, and its SHA-256 is stamped into a pod-template
annotation so a refreshed secret ID rolls the Deployment. The rendered document
is a Secret, but every API pod mounts it and the store controller reads it back
to observe `ConfigProjected`, so the secret ID's only copy stays where the store
keeps it.
The role ID does travel in the file, which is why the config artefact is a
Secret and not a ConfigMap.

Three historical config Secrets are retained beside the current one, so a
rollback has something to roll back to. The history is pruned only after a pass
in which every step converged on a valid projection: the Deployment and the
db-clean CronJob template then name the current revision, and the db-sync and
db-index Jobs that read it have finished. A db-clean run the CronJob started
from an earlier template still reads the revision it started with, so a
revision any Job in the namespace reads is kept however old it is, and a failed
read of the Jobs deletes nothing. An invalid projection re-renders nothing at
all and prunes nothing: the Config step returns the Secret name the live
Deployment mounts, and the running pods keep the configuration they started
with. The NetworkPolicy step also follows the last-good projection. When the
current projection is invalid, it retains the hosts in
`status.projectedSecretStoreHosts`. The controller writes that status field
only after a valid projection. A dropped host has no matching OpenBao egress
rule; with `Egress` in `policyTypes`, the policy denies traffic there unless
another egress rule allows it. Deriving the host from the live store spec would
let someone who can edit a store change `spec.openBao.server.url` and add a
chosen destination to the API pods' egress rules. That could happen while the
resulting projection is invalid, even though the user cannot edit the API pods.

A store that drops out of `status.projectedSecretStores` raises the
`SecretStoreDetached` Warning event on the pass that de-projects it, naming what
the change costs: barbican resolves each stored secret through the
`secret_stores` row that names the store it was written to, so the material
written through a de-projected store stops resolving.

## Database

The Database step runs the shared provisioning flow first: a MariaDB cluster
gate and `Database`/`User`/`Grant` in managed mode, a no-op in brownfield, and no
`User`/`Grant` under `credentialsMode: Dynamic`, where an external engine issues
the credential. The SQL user's `max_user_connections` is sized from the CR's own
topology, `(pods + 2) × processes × threads + 2`, with `pods` taken from
`spec.autoscaling.maxReplicas` when an HPA owns the replica count. The `+ 2` on
`pods` is the surge pod a rollout adds and one old pod that is still
Terminating, so the default topology (3 replicas, 2 processes, 4 threads) sizes
to `(3+2)×2×4+2 = 42`. Left unsized, the
mariadb-operator default of 10 applies, which a raised
`spec.apiServer.uwsgi.processes` exceeds before a single request is served.

The cap rises in the pass that sizes it. It is lowered only once the API
Deployment carries the new sizing in its `cobaltcore.c5c3.io/sql-connection-cap`
annotation, has finished its rollout, runs no more pods than the formula counts,
and reports no Terminating pod; until then the operator keeps the higher live
value on the `User` and logs `holding the SQL user's connection cap until the
fleet settles`.
The Terminating check reads `status.terminatingReplicas`, which a cluster
reports only with the feature gate `DeploymentReplicaSetTerminatingReplicas`
on, the default from Kubernetes 1.35. Without it, the hold ends once the
rollout has finished and the replica count is down, while a pod on its way out
can still hold its connections.

The migration is a single `{name}-db-sync` Job running `barbican-manage db
upgrade`, one alembic upgrade to head that applies every pending revision in one
pass. The Job passes no `--config-file`: `barbican-manage` builds its
oslo.config from the project name and resolves `barbican.conf` through the fixed
search path, which the mounted config directory is on, so the Job and the API
pods read the identical file. Because that one pass is idempotent, the Job set
carries no schema-check command, and `SchemaDriftDetected` never fires for
Barbican.

Once db-sync has completed and `installedRelease` is promoted, the step runs the
`{name}-db-index` Job. Barbican deletes a secret, order or container by flagging
its row, and the list queries of the three filter on the project and on
`deleted = false` and sort by `created_at`. The upstream schema indexes
`project_id` alone, so every list request reads every row the project has ever
had. The Job runs `python3 -c <script> secrets orders containers` with the
image, connection override, mounts and pod settings of the db-sync Job. For each
table the script creates `c5c3_<table>_project_id_deleted_created_at` on
`(project_id, deleted, created_at)` and logs `created index`, unless an index on
that column list exists under any name, which it logs as
`an index on (project_id, deleted, created_at) exists`. On a project with 1,130 live and
293,261 soft-deleted rows in each table, the three list calls took 0.28 to
0.31 seconds for a page of 100 without the index and 0.003 to 0.007 seconds with
it (MariaDB 12.3.3, the 2026.1 image). The indexes sit outside Alembic's
history: `barbican-manage db upgrade` neither knows nor touches them. While the
Job runs, `DatabaseReady` is `False / DBIndexInProgress` and the step requeues
after 5 seconds, and the Deployment step waits as it does for db-sync. The Job
runs again whenever its pod template changes (a new `spec.image`, or an operator
that renders another template), finds the indexes, and exits.

A Job that used up its five attempts sets `DatabaseReady=False / DBIndexFailed`,
raises a Warning event of the same reason on every pass that observes it, and
returns an error. The controller backs off, and
`barbican_operator_reconcile_errors_total{sub_reconciler="Database"}` counts
the failure. The API pods keep serving, but the steps behind Database are not
reached until the Job completes. `kubectl logs job/{name}-db-index` shows the
driver's error: `NoSuchTableError` for a missing table, `OperationalError` 1142
(`INDEX command denied`) for a database user without the privilege, and 2003
for an unreachable database. The managed user holds `ALL PRIVILEGES`; a
brownfield user needs `INDEX` on the schema. A failed Job stays failed until its
pod template changes or `kubectl delete job {name}-db-index` removes it, after
which the next pass creates it again. Until then the release gate refuses a
release bump that keeps the image, as described below.

An operator upgrade finds no `{name}-db-index` Job on an existing Barbican,
creates it, and the Job builds the three indexes on the tables as they are.
`CREATE INDEX` on InnoDB builds in place and admits concurrent writes. Each
statement commits on its own, so a run that fails at one table keeps the indexes
it built, and the retry skips them. On a single MariaDB node the build took
0.5 seconds per table on the tables of the measurement above, and 24.5 seconds
on a `secrets` table of 5,370,391 rows. On a Galera cluster `CREATE INDEX`
replicates in total order isolation, so writes to every database on that
cluster wait for the build; that stall has not been measured, and no option
skips the Job.
`DROP INDEX c5c3_<table>_project_id_deleted_created_at ON <table>` removes an
index, and the next run of the Job creates it again. An
operator downgrade leaves the indexes in place, where they keep serving the
list queries. Each insert and soft delete on the three tables maintains one more
index entry; that write cost has not been measured.

A release transition is a `spec.openStackRelease` bump with the image in
lockstep. There is no phase machine: the release gate validates the requested
release against `status.installedRelease` before any Job runs, and rejects an
unparseable release on either side (`VersionParseError`), a downgrade
(`DowngradeNotSupported`), and a jump of more than one release
(`UpgradePathInvalid`). Each rejection sets `DatabaseReady=False` with the shared
reason, raises a Warning event, and returns an error so the controller backs off.
An accepted bump stamps `status.targetRelease`, the db-sync Job runs on the new
image, the Deployment rolls onto it, and the sync flow promotes
`status.installedRelease` on Job success, at which point `targetRelease` is
cleared. `status.installedImage` records the image that ran the migration once
the db-sync and db-index Jobs have both completed.
The second panel of the figure under
[Phase Transitions](../keystone/keystone-upgrade-flow.md#phase-transitions)
draws this single pass beside the phase machine it does without.

Two guards keep the release marker honest, one per pinning style. A tag-pinned
image whose tag names a different release than `spec.openStackRelease` sets
`DatabaseReady=False / ImageReleaseMismatch` and requeues, since the Job would
run the wrong `barbican-manage` binary. A release bump that leaves `spec.image`
untouched is refused under the same reason, because the Job's pod template would
be identical, the shared flow would short-circuit on the already-completed Job,
and `installedRelease` would advance off a run of the previous release's binary.
The second guard compares `status.installedImage`, so it covers a digest-pinned
image the first one cannot read. While the index Job of a promoted release runs
or has failed, `installedImage` still names the image of the release before, so
for a bump the gate has not accepted yet the second guard also compares
`spec.image` with the image of the completed `{name}-db-sync` Job.

The single pass has one consequence the phased flow does not. This step runs
ahead of the Deployment step and requeues while either Job runs, so the schema
reaches release N before a single pod of release N exists: from Job completion
until the last old pod terminates, release N-1 code serves traffic against a
release N schema. Whether that window is safe is a property of the alembic
revisions the target release carries. A release with a non-additive revision (a
dropped or renamed column) needs the API drained before the upgrade;
`DatabaseReady` goes True the moment both Jobs complete and reports nothing about
the rollout that follows.

## Requeue semantics

| Interval | Used by |
| --- | --- |
| 5s | The `{name}-db-index` Job wait |
| 10s | Deployment readiness polling, HTTPRoute acceptance, health-check retry |
| 15s | ESO secret-gate polling (Secrets, DBConnectionSecret), the store controller's `WaitingForParent` and `TargetClusterUnavailable` states, and its remote-children finalizer hold while a deleted store's target cluster does not resolve or nothing names it |
| 30s | MariaDB and db-sync database wait, the finalizer hold on the pass that issued a MariaDB Delete, and every other waiting or failure state of the store controller |
| 30s TTL | Health-probe cache (a passing `/healthcheck` probe is reused within the TTL); a converged pass requeues when the entry expires, so the API is probed again |
| 15m | Store credential revalidation: every pass for a brownfield store, and for a managed store whose secret ID has no TTL and therefore no refresh timer |

A managed store with a TTL requeues at its proactive credential-refresh
threshold, two thirds of the recorded lifetime, floored at the 30s retry
cadence. That leaves a full third of the TTL in which a failed refresh can be
retried while the credential in the pods is still valid.

## Rotation and deletion

- **Credential rotation** happens at the source. The service-user password
  (`OS_KEYSTONE_AUTHTOKEN__PASSWORD`), the assembled DSN
  (`OS_DATABASE__CONNECTION`), and the AppRole secret ID
  (`OS_VAULT_PLUGIN__APPROLE_SECRET_ID`) are all environment-variable-delivered,
  so a restart is required for a rotation to take effect. Each value is digested
  into a pod-template annotation, `barbican.c5c3.io/authtoken-hash`,
  `barbican.c5c3.io/db-connection-hash`, and
  `barbican.c5c3.io/secret-store-credentials-hash`, so a changed digest rolls the
  Deployment. Each annotation is omitted while its digest is empty, which is what
  the requeue and error paths upstream produce, so a short-circuited pass causes
  no spurious rollout. The API container also carries
  `OS_DATABASE__CONNECTION_PARAMETERS=connect_timeout=5&read_timeout=10&write_timeout=10`,
  which bounds every database connection attempt and every socket read and
  write. It is a plain value with no
  digest annotation, and the operator omits it while
  `spec.extraConfig.database.connection_parameters` is set.
- **Deletion** runs the `barbican.openstack.c5c3.io/finalizer`. In managed
  mode it deletes the MariaDB `Database`/`User`/`Grant` CRs this Barbican
  controls through `database.FinalizeOwnedResources`, each with a UID and
  resourceVersion precondition, before the owner-ref chain disappears. A pass
  that issued a Delete emits `FinalizingDatabase` and holds the finalizer for
  one more pass; the next pass finds them terminating or gone, emits
  `DatabaseFinalized` and releases the finalizer. A brownfield CR deletes
  nothing.
  Every other owned resource is namespace-scoped with a controller owner
  reference, so Kubernetes garbage collection reclaims it. Releasing the
  finalizer also drops the CR's metric series and evicts its health-probe cache
  entry. A CR whose target cluster was deregistered in the meantime cannot
  reach any of it: the finalizer is released against no cleanup at all, a
  `RemoteChildrenAbandoned` Warning names what stays behind, and the CR
  leaves etcd instead of hanging in Terminating. See
  [Target Clusters](../target-clusters.md).
  A `BarbicanSecretStore` carries no finalizer while its parent is on the
  management cluster, and the remote-children finalizer while its parent names
  `spec.targetClusterRef`; see
  [Retained Artefacts](./barbican-secret-store-crd.md#retained-artefacts).
  Each finalizer release is one update through
  `commonreconcile.RemoveFinalizer`: the Barbican finalizer, the
  remote-children finalizer that `commonreconcile.SweepRemoteChildren` releases
  for a Barbican naming a target cluster, and the one of a
  `BarbicanSecretStore`. A 404 on the update means an earlier pass already
  released the object, and the pass ends; the metrics and the probe cache entry
  are dropped all the same. A 409 means the pass read a stale copy: it logs the
  Info line `finalizer removal conflict, requeueing` and requeues after
  `RequeueNextPass` (1 s), so the next pass releases from a fresh read. Any
  other failure returns the wrapped error, and controller-runtime retries the
  pass with its error backoff.

## Watches

The Barbican controller `Owns` its Deployment, Service, Secret,
PodDisruptionBudget, HorizontalPodAutoscaler, NetworkPolicy, Job, and CronJob.
The HTTPRoute is added to the `Owns` set only when the Gateway API CRD is
installed on the management cluster, probed at setup through the RESTMapper;
without it `spec.gateway` surfaces
`HTTPRouteReady=False / GatewayAPINotInstalled` instead of failing the
controller at start with an unknown kind. A probe the API server does not
answer (anything but a no-match) fails the operator's start after three
attempts, so the operator never starts without the watch for a kind its
cluster serves at that moment. That setup probe answers for CRs
without a `spec.targetClusterRef`; a CR that names a target cluster has the
kind probed against that cluster's RESTMapper on every pass, so the verdict
follows the cluster hosting its children. The CR's own status-only updates are
filtered out, so a status write does not re-wake the controller.

Beyond the owned set it watches:

- **Secrets**, mapped to the Barbican CRs that reference them. One field index
  holds the deduplicated union of `spec.serviceUser.secretRef.name` and
  `spec.database.secretRef.name`; a second holds the AppRole credentials and CA
  bundle Secrets a brownfield store references, so a rotated store credential
  re-renders the config through the store's parent. A managed store indexes under
  nothing there, since it references no Secret by name. ESO-managed Secrets are
  owned by the ExternalSecret controller, so an owner-reference watch alone would
  never match them.
- **BarbicanSecretStores**, mapped to their parent, without a generation
  predicate: the status transitions are the signal. `CredentialsReady` turning
  True triggers projection and a `DeletionTimestamp` triggers de-projection.
- **ConfigMaps** named by `spec.policyOverrides.configMapRef`, mapped to the
  Barbican CRs that name them through the
  `spec.policyOverrides.configMapRef.name` field index. The user owns that
  ConfigMap, so `Owns` never sees it. An edit renders a new `policy.yaml`
  revision, and a missing ConfigMap that appears again ends the `ConfigError`
  wait at watch latency instead of after the error backoff. The ConfigMap is
  read on the cluster the workloads run on, so the watch is engaged on the
  management cluster and on every target cluster, and an event counts only
  when it comes from the cluster the Barbican projects onto.
- **MariaDB** clusters referenced by `spec.database.clusterRef`, so an upstream
  database outage reflects in `DatabaseReady` without waiting for the periodic
  requeue.
- Both the cluster-scoped `ClusterSecretStore` and the namespaced `SecretStore` a
  Barbican can select, so a backend outage reflects in `SecretsReady` as soon as
  ESO flips the store's Ready condition. A Barbican that omits
  `spec.secretStoreRef` resolves to the shared cluster store, so the default
  fan-out is preserved while a Barbican pinned to a namespaced store is woken
  only by its own. The `ClusterSecretStore` watch is not registered when the
  operator runs with `--namespace`.

The store controller watches three objects of its own. The third is its
credentials Secret on a target cluster. The other two carry no generation
predicate, for the same reason: the parent `Barbican`, whose status flips carry
the projection landing in the Deployment, and the `OpenBaoCluster` a managed
store names, whose Available condition is what unblocks a store waiting on it.
Both resolve through field indexes registered by the Barbican controller's
`SetupWithManager`, which is the single registration site and therefore runs
first.
