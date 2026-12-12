---
title: Barbican CRD
quadrant: operator
---

# Barbican CRD

`barbicans.barbican.openstack.c5c3.io/v1alpha1`, kind `Barbican`. The CRD is
generated from `operators/barbican/api/v1alpha1/barbican_types.go`; the
validating and defaulting webhooks live in
`operators/barbican/api/v1alpha1/barbican_webhook.go`. The Helm chart ships a
synced copy (`make sync-crds` / `make verify-crd-sync`).

One Barbican CR describes the Key Manager API server: its OpenStack release,
container image, database and cache connections, the Keystone integration, and
the recurring database clean-up. The secret stores that hold the material
barbican protects are separate CRs
([`BarbicanSecretStore`](./barbican-secret-store-crd.md)), so the spec below
stays close to the plain API-server shape.

`kubectl get barbicans` prints Ready
(`.status.conditions[?(@.type=='Ready')].status`), Release
(`.status.installedRelease`), Endpoint (`.status.endpoint`),
Suspended (`.spec.suspend`), and Age.

## Spec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `openStackRelease` | `string` | yes | The OpenStack release the operator deploys and drives; pattern `^\d{4}\.[12]$` (the `YYYY.N` cadence, `N` ∈ {1,2}). It governs install and upgrade schema tracking: `status.installedRelease` is promoted to this value after a successful db-sync. Kept separate from the image tag so digest-pinned images still resolve a schema. The rendered `barbican-api-paste.ini` carries the oslo `request_id` filter in every pipeline and no `repoze.profile` pipeline or filter on every supported release. The validating webhook rejects a value below `2026.1`, the oldest supported release, on create and on change, and warns on an unchanged one. |
| `deployment` | `DeploymentSpec` | no | Shared pod-level knobs: `replicas` (default 3), `resources` (resolved per resource when the pod is rendered: 70m CPU request, no CPU limit, and 912Mi memory request and limit at the default `spec.apiServer.uwsgi` counts, see the [resource defaults](../keystone/keystone-crd.md#resource-defaults)), `terminationGracePeriodSeconds`, `preStopSleepSeconds`, `strategy`, `topologySpreadConstraints`, `priorityClassName`, and the node placement `nodeSelector`, `tolerations` and `affinity` (see [NodePlacementSpec](../keystone/keystone-crd.md#nodeplacementspec)) |
| `deployment.verticalAutoscaling` | [`*VerticalAutoscalingSpec`](../keystone/keystone-crd.md#verticalautoscalingspec) | no | Opts the Barbican API Deployment into a VerticalPodAutoscaler that controls the requests of its containers; see [VerticalAutoscalingSpec](../keystone/keystone-crd.md#verticalautoscalingspec). Rejected beside `spec.autoscaling`, which scales the same Deployment. On a cluster without the VPA, `VPAReady` turns False with reason `VPANotInstalled`. |
| `jobs` | [`*JobSpec`](../keystone/keystone-crd.md#jobspec) | no | Sizes, prioritizes and places the pods of the db-sync and db-index Jobs and the db-clean CronJob. A field left unset falls back to `spec.deployment`; unset resources default to a `70m` CPU request and `368Mi` memory as request and limit |
| `image` | `ImageSpec` | yes | Container image. At least one of `tag` or `digest` is required (shared CEL rule, re-checked by the webhook); with both, the digest decides what runs. The field carries no immutability rule |
| `database` | `DatabaseSpec` | yes | MariaDB connection, rendered into `[database]`. One of `clusterRef` (managed) or `host` (brownfield), never both; plus `database`, `secretRef`, and the optional `port`, `credentialsMode`, and `tls`. `credentialsMode` selects how the credential in `secretRef` is provisioned: `Static` (the default) keeps a long-lived password and has the operator manage the MariaDB `User`/`Grant` CRs, `Dynamic` takes short-lived engine-issued credentials and manages neither. `Dynamic` requires `clusterRef`. The mutual-exclusivity and Dynamic-requires-clusterRef rules are inherited from `commonv1.DatabaseSpec`, and so are `replicas` and `storageSize`: both sit in the schema, but only the c5c3 operator's managed-mode projection reads them, so the Barbican operator ignores whatever they say. With `tls` enabled the client keypair is projected into the API pods, the db-sync and db-index Jobs, and the clean-up CronJob alike |
| `cache` | `CacheSpec` | yes | Memcached backing the keystonemiddleware token cache, rendered as `[keystone_authtoken] memcached_servers`. One of `clusterRef` (managed) or `servers` (brownfield), never both. `backend` is webhook-defaulted to `dogpile.cache.pymemcache`. `replicas` is inherited from `commonv1.CacheSpec` on the same terms as the database counterparts: schema-visible, honoured by the c5c3 operator's managed-mode projection, ignored here |
| `keystoneEndpoint` | `string` | yes | The Keystone auth URL rendered as `[keystone_authtoken] auth_url`; must match `^https?://` and parse with a host. keystonemiddleware validates a token against it server-side on every authenticated request, so it must be reachable from inside the cluster: use the cluster-local Service URL, not an externally routable address |
| `keystonePublicEndpoint` | `string` | no | The browser-facing Keystone base URL rendered as `[keystone_authtoken] www_authenticate_uri`, the address a 401 points unauthenticated clients at; must match `^https?://` when set. When empty the operator falls back to `keystoneEndpoint` at render time (see `EffectiveKeystonePublicEndpoint`), which holds only when the internal and public Keystone URLs coincide |
| `serviceUser` | [`ServiceUserSpec`](#serviceuserspec) | yes | The Keystone service account Barbican authenticates as, and the Secret holding its password |
| `region` | `string` | no | The Keystone region (`[keystone_authtoken] region_name`); when empty the option is omitted and Barbican uses the catalog's default region |
| `apiServer` | [`*APIServerSpec`](#apiserverspec) | no | uWSGI process tuning. When nil the reconciler applies the same defaults the webhook writes into a present block |
| `dbClean` | [`*DBCleanSpec`](#dbcleanspec) | no | Tunes the recurring `barbican-manage db clean` CronJob. A nil block resolves like an empty one: the clean-up is scheduled either way, and the operator resolves the knobs at reconcile time, so the defaulting webhook leaves the block untouched |
| `gateway` | `*GatewaySpec` | no | External exposure via a Gateway API HTTPRoute forwarding to the `{name}` Service on port 9311; requires `hostname` and `parentRef.name`, and takes an optional `path` (default `/`) and an optional `annotations` map, copied verbatim onto the generated HTTPRoute's metadata for implementation-specific settings such as rate limits or CORS. Setting it also changes what barbican advertises: `[DEFAULT] host_href` and `status.endpoint` become `https://{hostname}`. Removing the block deletes the HTTPRoute |
| `networkPolicy` | `*NetworkPolicySpec` | no | Ingress restricted to TCP 9311 from the listed sources; egress auto-derived (DNS, the database, the Keystone endpoint's port, the cache, and the OpenBao servers of the projected stores), with `additionalEgress` appended after it. At least one ingress source is required (fail-closed) |
| `autoscaling` | `*AutoscalingSpec` | no | HPA bounds, CPU/memory utilization targets and scaling behavior. At least one of `targetCPUUtilization` or `targetMemoryUtilization` is required, and an unset `minReplicas` resolves to `spec.deployment.replicas`. The bound also sizes the database user's `max_user_connections`, which the operator derives from `maxReplicas` when an HPA owns the replica count |
| `podDisruptionBudget` | [`*PodDisruptionBudgetSpec`](../keystone/keystone-crd.md#poddisruptionbudgetspec) | no | Budget of the API PodDisruptionBudget, `minAvailable` or `maxUnavailable`. When `nil`, the operator renders `minAvailable: 1` above a lower replica bound of one and `maxUnavailable: 1` at one. A set budget must allow one voluntary eviction at the lower replica bound |
| `logging` | `*LoggingSpec` | no | oslo.log settings: `format` (`text`/`json`), `level`, `debug`, `perLoggerLevels`. The defaulting webhook materializes the block (`text`/`INFO`/`debug: false`) and the validating webhook checks the enums and the per-logger map, but the config renderer does not read the field yet, so no `[DEFAULT]` logging key is derived from it. Set the logging options through `spec.extraConfig` until it is wired |
| `secretStoreRef` | `*SecretStoreRefSpec` | no | Selects the External Secrets store the operator resolves `SecretsReady` against: `kind` (`ClusterSecretStore` \| `SecretStore`, default `ClusterSecretStore`) and a required `name`. When omitted the shared cluster-scoped `openbao-cluster-store` is used. A namespaced store is resolved in the Barbican's own namespace. Normally projected from the owning [ControlPlane](../c5c3/controlplane-crd.md). It selects the ESO store the credential Secrets arrive through and has nothing to do with the secret stores barbican itself writes to |
| `targetClusterRef` | `*TargetClusterRefSpec` | no | Names the registered target cluster that receives this Barbican's children: the Deployment, the ConfigMaps, the Secrets, and the database CRs. The CR itself does not move, and neither do its status, its finalizers, or the webhooks that admit it. When omitted the children are created on the local cluster the operator runs on, so an existing CR keeps its behavior without an edit. `name` must be a non-empty DNS-1123 subdomain matching the registration Secret. **Immutable** (CEL transition rule): adding, removing, or renaming the ref strands the children already created on the previously selected cluster; delete and recreate instead. See [Target Clusters](../target-clusters.md) |
| `policyOverrides` | `*PolicySpec` | no | Custom oslo.policy rules. A CEL rule requires at least one of `rules` or `configMapRef`; when set, the operator renders a `policy.yaml` into the config Secret and wires `[oslo_policy] policy_file` at it. Inline `rules` win over `configMapRef` entries of the same name |
| `middleware` | `[]MiddlewareSpec` | no | WSGI filters inserted into the `barbican-api-keystone` pipeline, the one `composite:main` routes `/v1` to. Each entry carries `name`, `filterFactory`, `position` (`before` or `after` the base filters), and a `config` map rendered as the filter's own paste section. The other pipelines the image ships are rendered verbatim and are unreachable through `composite:main` |
| `plugins` | `[]PluginSpec` | no | Service plugins or drivers, each with a `name`, a `configSection`, and a `config` map. Modeled as a list-map keyed by `configSection`, so the API server rejects duplicate sections structurally and server-side apply merges entries by section instead of replacing the whole list. Plugin sections lose to the operator defaults on a key collision and to `extraConfig` on top of that |
| `extraConfig` | `map[string]map[string]string` | no | Free-form INI sections for configuration not covered by explicit fields, the escape hatch for options with no dedicated knob. The render-time merge is `plugins < operator defaults < extraConfig`, so user values win. Overrides of operator-owned keys are honored but surfaced through the `ExtraConfigHealthy` condition and an `ExtraConfigOwnedKeyOverride` Warning event, with three exceptions the validating webhook refuses outright (see [Defaulting and validation](#defaulting-and-validation)). Option names are checked at admission against a per-release option catalog embedded in the operator, selected by `spec.openStackRelease`; a release with no embedded catalog skips the check with an admission warning. The per-store `[secretstore:<name>]` sections are exempt from the catalog scan, since their names come from the attached store CRs and no release catalog can list them. A deprecated-but-accepted option is admitted with a warning naming its replacement. Values are checked for one thing: a newline or carriage return in a section name, key, or value is rejected, because the rendered INI writes each verbatim and a newline would inject config lines past the ownership and catalog gates |
| `suspend` | `bool` | no | Pauses the operator's reconciliation of this Barbican. While it is `true` the operator creates, updates and deletes nothing for the CR: no provisioning, no rollout of spec changes, no release upgrade or schema migration, and no correction of drift in the objects it owns. Workloads that already run keep running, the `spec.dbClean` CronJob included. The CR reports `Suspended=True` and keeps its last `Ready` condition and `status.observedGeneration`. Deleting a suspended CR runs its finalizer cleanup as usual. Setting it to `false` or removing it resumes reconciliation. `spec.dbClean.suspend` pauses the clean CronJob only, while the rest of the CR keeps reconciling. See [Suspension](./barbican-reconciler.md#suspension). |

### ServiceUserSpec

The name and domain fields are webhook-defaulted, so a minimal CR need only
supply the password Secret reference.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `username` | `string` | no | `barbican` | Keystone username (`[keystone_authtoken] username`) |
| `projectName` | `string` | no | `service` | The project the service user scopes to (`project_name`) |
| `userDomainName` | `string` | no | `Default` | The domain the service user lives in (`user_domain_name`) |
| `projectDomainName` | `string` | no | `Default` | The domain the service project lives in (`project_domain_name`) |
| `secretRef` | `SecretRefSpec` | yes | `key` → `password` | The Secret holding the service-user password; the password is injected as the `OS_KEYSTONE_AUTHTOKEN__PASSWORD` env var and never rendered into config |

Each of the four identity fields is rendered verbatim into
`[keystone_authtoken]`, so the validating webhook rejects a newline or carriage
return in any of them. `spec.region` lands in the same section through the same
renderer and goes through the same check.

### APIServerSpec

Tunes the API server process. It carries the uWSGI block alone: barbican ships
a WSGI application and no eventlet server, so there is no launch mode to select
and no worker count to configure outside uWSGI. The sibling Glance operator's
`workers` field has no counterpart here.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `uwsgi` | [`*UWSGISpec`](#uwsgispec) | no | uWSGI application-server parameters |

### UWSGISpec

The shared `commonv1.UWSGISpec`. A cross-field CEL rule mirrors the webhook:
`httpKeepAliveTimeout` may only be set when `httpKeepAlive` is true, since the
idle timeout is otherwise never rendered. A nil `httpKeepAlive` counts as unset
and resolves to the default `true`, so only an explicit `false` conflicts with a
set timeout.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `processes` | `int32` (Minimum=1) | no | `2` | uWSGI worker-process count (`--processes`) |
| `threads` | `int32` (Minimum=1) | no | unset (`4` at render time) | Threads per worker (`--threads`). Neither the CRD schema nor the webhook stores a default: an unset count renders `DefaultUWSGIThreads` (`4`) of the Barbican API package, so a later change of that constant reaches every resource that never set the field. A stored count, including a `1` an earlier CRD default wrote, keeps its value |
| `httpKeepAlive` | `*bool` | no | `true` | Enables `--http-keepalive`. A nil-preserving pointer: nil restores the default, an explicit `false` is honored verbatim and drops the flag |
| `harakiri` | `*int32` (Minimum=1) | no | — | Per-request worker lifetime cap (`--harakiri`, seconds). Omitted from the command when nil, with no hidden default. The webhook requires `harakiri < terminationGracePeriodSeconds − preStopSleepSeconds`. uWSGI enforces harakiri only while it serves: during the graceful shutdown that SIGTERM starts, only the kubelet's SIGKILL at the end of the grace period bounds a request ([Keystone shutdown sequence](../keystone/keystone-crd.md#shutdown-sequence)) |
| `httpKeepAliveTimeout` | `*int32` (Minimum=2) | no | — | Idle time (seconds) a keep-alive connection may stay open between requests, rendered as `--http-keepalive=<n>`. Omitted when nil, which leaves the bare `--http-keepalive`. Values below 2 are rejected on create and on change, since uWSGI reads 1 as no idle timer and 0 as keep-alive off. A 1 stored under the earlier minimum stays admitted while an update leaves it unchanged, and the bare `--http-keepalive` is rendered for it |

Raising `processes` raises the pooled connection count: every worker holds at
least one connection once its app has loaded, because each one syncs the
secret-store table at start-up. The operator sizes the SQL user's
`max_user_connections` from the topology (`(pods + 2) × processes × threads + 2`),
so a raised `processes` needs no manual grant.

### DBCleanSpec

Barbican only soft-deletes, so the operator projects a CronJob running
`barbican-manage db clean` to hard-delete the rows that fell out of the
retention window. The block is resolved at reconcile time by `effectiveDBClean`
(`operators/barbican/internal/controller/reconcile_dbclean.go`) and is left
alone by the defaulting webhook (`barbican_webhook.go`), so a field left unset
keeps tracking the operator default across upgrades instead of freezing today's
value into the stored CR. `batchSize` and `batchPauseMilliseconds` are the
exception: the operator resolves no default for them and passes them only when
set, so an unset one keeps the image's default. A nil block resolves like an
empty one. A ControlPlane
sets this block through
[`spec.services.barbican.dbClean`](../c5c3/controlplane-crd.md#servicebarbicandbcleanspec).

| Field | Type | Required | Resolved default | Description |
| --- | --- | --- | --- | --- |
| `retentionDays` | `*int32` (Minimum=1) | no | `90` | How long a soft-deleted row survives before the clean-up hard-deletes it (`--min-days`). Barbican's own default. The floor of one day keeps the sweep from racing rows an in-flight request just wrote. Lowering it applies retroactively at the next firing |
| `schedule` | `string` | no | `"1 0 * * *"` | The cron expression the CronJob runs on. The validating webhook checks the grammar and the CRD carries no pattern for it: the accepted grammar includes descriptors such as `@daily`, which no regex expresses without also rejecting valid expressions |
| `softDeleteExpiredSecrets` | `*bool` | no | `true` | Adds the `--soft-delete-expired-secrets` pass, which soft-deletes secrets whose expiration has passed so the same run can purge them under the retention window. The `true` default is a documented deviation from barbican's CLI default of `false`: an expired secret is unusable, and without the pass its row is never soft-deleted and therefore never purged. Set it to `false` for the upstream behaviour |
| `cleanUnassociatedProjects` | `*bool` | no | `false` | Adds the `--clean-unassociated-projects` pass, which deletes project rows that no longer own a secret, container, or order, along with their quota records. Opt-in: the pass keys off barbican's own associations and not off Keystone, so a project whose secrets were all deleted loses its configured quotas too |
| `suspend` | `bool` | no | `false` | Pauses the CronJob without deleting it. `DBCleanReady` stays True while suspended, under its own reason, because a paused clean-up is an operator's posture. It is the staging escape hatch for a brownfield database whose backlog has never been cleaned |
| `batchSize` | `*int32` (Minimum=1) | no | none, the image's 500 | Rows the clean-up changes per committed batch (`--batch-size`). The operator passes the flag only when the field is set. A set field needs an image that carries the option: an older image rejects the flag, the run fails, and `DBCleanReady` turns False with reason `DBCleanJobFailed` |
| `batchPauseMilliseconds` | `*int32` (Minimum=0) | no | none, the image's 0 (no pause) | Milliseconds the clean-up waits after each committed batch (`--batch-pause-ms`); `0` disables the pause. The operator passes the flag only when the field is set, and a set field needs an image that carries the option, as for `batchSize` |

The CronJob is also suspended for the length of a schema convergence, whatever
`suspend` says: `barbican-manage db upgrade` takes DDL locks the clean-up's bulk
`DELETE`s contend with. Each run carries an `activeDeadlineSeconds` of one hour
and a `Forbid` concurrency policy, so a wedged run fails instead of accumulating
one active Job per firing.

The clean-up of the Barbican image changes rows in batches and commits each
batch, 500 rows per commit by default
([source patches](../ci-cd/container-images.md#barbican)). On a Galera cluster
one batch is one write set, which the other members apply with their applier
thread before they apply any later commit, of any database. The MariaDB of a
ControlPlane runs one applier thread: the c5c3-operator sets only
`Galera{Enabled: …}`, and mariadb-operator defaults `replicaThreads` to 1. On
a three-member rig under that configuration, the longest commit of another
database during a run took 17.5 s with 10,000 rows per batch and 2.8 s with
500, below the 10 s socket read timeout of the API containers
([issue #1830](https://github.com/C5C3/cobaltcore/issues/1830)).
`batchPauseMilliseconds` adds a wait after each committed batch. It is off by
default, because pauses of 100 to 500 ms showed no benefit on the rig.

A run ends after the one-hour `activeDeadlineSeconds`, so it cleans at most
3,600,000 × `batchSize` / (`batchPauseMilliseconds` + *t*) rows, where *t* is
the milliseconds one batch takes; on the rig a 500-row batch took about one
second. Each batch reads its ids on from the last id of the batch before, so
*t* does not grow with the rows earlier batches passed. A run that the
deadline ends is reported as `DBCleanJobFailed`, and the next run continues
behind the committed batches. For an unset field the
operator passes no flag, so an image built before the two options keeps
cleaning with its own default.

The passes over secrets, orders and containers delete the rows that still
reference a parent they delete through one of these foreign keys, whether those
rows were soft-deleted or not:

| Parent | Foreign keys |
| --- | --- |
| `Order` | `OrderPluginMetadatum.order_id`, `OrderBarbicanMetadatum.order_id` |
| `Secret` | `EncryptedDatum.secret_id`, `SecretUserMetadatum.secret_id`, `SecretStoreMetadatum.secret_id`, `ContainerSecret.secret_id`, `SecretConsumerMetadatum.secret_id` |
| `Container` | `ContainerConsumerMetadatum.container_id`, `ContainerSecret.container_id` |

A row stays while every parent it references through these keys is live or
still inside its retention. A `container_secret` row references both a
container and a secret and is deleted with either one. A live container can
therefore lose its reference to a purged secret, and `GET /v1/containers/{id}`
no longer returns that reference.

A row that was never soft-deleted has no `deleted_at` and is deleted when its
parent is past the retention. This includes the consumers of an expired secret,
which the pass over expired secrets does not soft-delete. Nothing limits the
number of these rows below one parent, so a pass deletes them before its first
parent, at most `batchSize` rows per commit, with the pause after each commit.
Rows of `secret_store_metadata` are the exception. Barbican writes only a few
of them per payload, and the clean-up deletes them in the transaction of their
secret. Each batch that deletes rows that were never soft-deleted logs a WARNING
per table that names up to ten of the parents and counts the rest.

Barbican sets `deleted_at` on a parent and on each of its child rows
separately, in whole seconds, so a soft-deleted child row can carry a later
value than its parent. Such a row can be deleted before its own retention ends,
by at most the gap between the two values. It is deleted in the transaction of
its parent, and so is a row that appears after the pass deleted the rows that
were never soft-deleted. That batch can therefore change more than `batchSize`
rows.

The `key_id` row of `secret_store_metadata` is the only reference to a payload
in OpenBao. If this row was never soft-deleted, the `DELETE` of the secret did
not read it, and the payload may still be in OpenBao. The clean-up deletes the
row together with its secret, but not the payload. Before that it logs a WARNING
for every such row, however many there are:
`Clean-up batch for Secret/no-Order deletes the live key_id <key_id> of secret <id>; its payload may still be in the secret store`.
A batch that is retried or fails can log the line and keep the row. The batch
that deletes the row logs the line again. After that batch is committed, only
this line names the payload, and later attempts do not repeat it.

Before its first batch of secrets, the pass checks whether a table outside these
keys references a secret that it would delete. The run would fail on that
secret, after it had committed the batches before it. If there is such a secret,
the run keeps every other secret with a `key_id` row that was never
soft-deleted, and still deletes the other secrets in those batches. The first
run that finds no such secret deletes the secrets that were kept, and logs the
line for each of these `key_id` rows.

Kubernetes does not keep the log of every run. The CronJob keeps the pods of its
last three successful Jobs. A run can still fail after it has deleted `key_id`
rows, for example on a `container_acls` row in the pass over containers, or on a
`secret_acls` row that was committed after the check. Its container then
restarts in the same pod, and by default the kubelet keeps the log of the last
terminated container only. When the Job reaches its backoff limit or its
deadline, the Job controller deletes the running pod, and its logs go with it.
To keep the lines, collect the logs of the clean-up pods while they run, for
example with a log collector on each node.

To look for a payload and to delete it with all its versions, run these commands
against the OpenBao server of the store. Replace `barbican` with the
`kvMountpoint` of the store, and set `BAO_NAMESPACE` if the store has a
`namespace`:

```bash
bao kv metadata get -mount=barbican <key_id>
bao kv metadata delete -mount=barbican <key_id>
```

If the payload is gone, the first command prints `No value found` and exits
with code 2. The second command needs a token with the `delete` capability on
`barbican/metadata/*`, which the AppRole of Barbican does not have.

A row in a table outside these keys still fails the run with MariaDB error
1451: a `secret_acls` row when `softDeleteExpiredSecrets` is `false`, or a
`container_acls` row. Each batch tries to delete its blocked parents before any
other row, whatever the `batchSize`. A batch that fails on one deletes no row
and logs no delete, and the rows below a blocked parent stay. The rows of other
parents that were never soft-deleted are already deleted and committed by then,
except those of `secret_store_metadata`. Only the batches before the failed one
delete these, together with their secrets. If the check above found a blocked
secret, these batches keep the secrets with a `key_id` row that was never
soft-deleted. The run logs an ERROR that names the referencing column and up to
ten of the parents, and `DBCleanReady` turns False with reason
`DBCleanJobFailed`. A failed run logs how many rows its batches committed before
the failure.

A batch that conflicts with a concurrent API write (MariaDB error 1020, 1213 or
1205) is rolled back, logged at WARNING and retried, up to ten times. A run that
still fails keeps the batches it committed, and the next attempt of the Job
continues behind them. Once a later run has completed, the operator deletes the
failed Jobs the CronJob created before it, so a `KubeJobFailed` alert ends with
the next successful run. The deletion also runs while the clean-up is
suspended. A failed run that is the newest finished run is never deleted.

### Defaulting and validation

The mutating webhook applies the shared `DeploymentSpec` default (replicas 3),
sets the `dogpile.cache.pymemcache` cache backend and fills in the `LoggingSpec`
defaults and the `ServiceUserSpec` identity fields (`barbican` / `service`
/ `Default` / `Default`, `secretRef.key` → `password`), and, only when
`spec.apiServer.uwsgi` is present, the uWSGI sub-field defaults (`processes` 2,
`httpKeepAlive` true); `threads` stays unset and renders 4. `spec.dbClean` is left untouched, for the
reason [DBCleanSpec](#dbcleanspec) gives. The webhook writes no `resources`: the
reconciler resolves them when it renders the Deployment, sizing memory from the
uWSGI process and thread count, so the effective values show on the Deployment
and its Pods.

`metadata.name` is bounded at 43 characters. The db-clean CronJob is the child
object with the tightest name budget: Kubernetes caps a CronJob name at 52
characters, its controller appending an 11-character timestamp suffix to every
Job it spawns, and the `-db-clean` suffix spends that budget down. The two
constants say the same thing,
`MaxBarbicanNameLength = MaxCronJobNameLength − len("-db-clean")` = 52 − 9 = 43.
The rule runs on create only: the name is immutable, so on update it could only
fire against an object a pre-upgrade operator already admitted, including the
finalizer-removal update that completes a deletion, and rejecting that would
wedge the CR in `Terminating` with no field left to edit. A name the bound would
reject keeps reconciling: `dbCleanCronJobName` collapses it onto a content-stable
hash instead of building an object the API server refuses.

The validating webhook accumulates every violation into one admission response,
reusing the shared validators: replicas floor, the image tag-or-digest rule, the
database mutual-exclusivity and Dynamic-requires-clusterRef rules, cache
mutual-exclusivity and its control-character guard, secret-store-ref shape, both
Keystone endpoint URL shapes, logging enums (including the per-logger-level map,
which has no schema-layer counterpart), the graceful-termination arithmetic
(`preStopSleepSeconds < terminationGracePeriodSeconds`, and `harakiri` strictly
inside the drain window), the `httpKeepAliveTimeout` pairing, the
`Recreate`-vs-`rollingUpdate` sanity check, autoscaling bounds (including the
implicit `minReplicas` default from `deployment.replicas`, and a non-zero
`spec.deployment.resources` request for each utilization target), network-policy
ingress, gateway hostname and `parentRef.name`, resource requests-vs-limits,
PriorityClass existence, topology-spread selectors (matching the `barbican` and
instance labels), the `spec.deployment.nodeSelector` label grammar and
`tolerations` (the API server's toleration rules), the `spec.jobs` block
(requests within limits, an existing priority class, and the same node selector
and toleration rules), and the policy-rule name/value guard.

Two checks are barbican's own. `spec.region`, the four `serviceUser` identity
fields, and `spec.gateway.hostname` are each rejected for a newline or carriage
return, because the renderer writes them verbatim and a newline would smuggle a
whole extra option past the ownership and catalog gates. The hostname is on that
list because it reaches the renderer as `[DEFAULT] host_href`, and `[DEFAULT]`
is rendered first, so an injected line lands in a section the operator never
writes again. `spec.dbClean` carries the second: `retentionDays` and
`batchSize` have a floor of one, `batchPauseMilliseconds` a floor of zero, and
`schedule` is parsed for cron grammar.

Two admission warnings describe what a change deletes, since neither is
recoverable and both are legitimate operational choices:

| Warning | When |
| --- | --- |
| Retention reduction | An update lowers the effective `retentionDays`. The next run hard-deletes every row that fell out of the window between the old and the new value |
| Brownfield first run | A CR is created against a brownfield database (`spec.database.host`) without `spec.dbClean.suspend`. The first firing applies the window retroactively to a backlog that has never been cleaned |

`spec.extraConfig` is a preserve-unknown-fields map CEL cannot constrain, so its
guards are webhook-only: an empty section name or option key, a newline or
carriage return in any section name, key, or value, and an override of a
`Rejected` owned key. The rejection list is driven by the `Rejected` flag in
`operators/barbican/api/v1alpha1/config_ownership.go` and holds three entries,
each a credential the operator delivers through an environment variable:

| Key | Owned by | Why the override is refused |
| --- | --- | --- |
| `[keystone_authtoken] password` | `spec.serviceUser.secretRef` | The middleware reads the password from `OS_KEYSTONE_AUTHTOKEN__PASSWORD`, so a file value is inert at runtime and only copies the service password into the config Secret every API pod mounts |
| `[vault_plugin] approle_secret_id` | the store's credentials Secret | Same shape: the secret ID arrives through `OS_VAULT_PLUGIN__APPROLE_SECRET_ID`, and rendering it would put the AppRole secret into that same Secret |
| `[vault_plugin] root_token_id` | operator-computed | The vault plugin prefers a root token over AppRole authentication, so a rendered one replaces the mount-scoped AppRole with an unscoped credential in plain text, and both are done the moment the pods load the file |

Every other owned key is honored and reported. The registry covers `[DEFAULT]`
(`db_auto_create`, `host_href`), `[database]` (`connection`, `max_retries`,
`connection_recycle_time`), the `[keystone_authtoken]` keys
`keystoneauth.Section` renders, the `[secretstore]` registry pair, the
`[vault_plugin]` options derived from the attached store, `[queue] enable`, and
`[oslo_policy]` (`enforce_new_defaults`, `policy_file`).
The registry includes conditionally rendered keys even when the renderer omits
them.
`[database] connection_parameters` is not in the registry and stays the user's.
While `spec.extraConfig.database` carries no `connection_parameters` key, the
API container carries `OS_DATABASE__CONNECTION_PARAMETERS` with the literal
value `connect_timeout=5&read_timeout=10&write_timeout=10`, a plain environment value with no
Secret behind it. With the key set, to any value including the empty string,
the operator renders that value into `barbican.conf` and sets no variable. See
[Database socket timeouts](../../guides/advanced-configuration.md#database-socket-timeouts).

`[keystone_authtoken] http_connect_timeout` is rendered as `10`.
keystonemiddleware sets no default, so without the key a token validation
against a Keystone that stops answering waits out the kernel's TCP
retransmission limit (`tcp_retries2 = 15`, about 15 minutes) and holds the
Barbican API worker that serves the request. With the bound, keystonemiddleware
retries a timed-out validation three times, 0.5, 1 and 2 seconds apart, so the
request fails within 43.5 seconds. A Keystone that takes longer than 10 seconds
for a validation sees it up to four times. The key is honored and reported:
`spec.extraConfig.keystone_authtoken.http_connect_timeout` raises the bound and
sets `ExtraConfigHealthy=False`. The operator upgrade that brings the key
changes the rendered config Secret once, so the pods that mount it roll once; a
value a deployment already sets through `spec.extraConfig` stays in force and is
reported from then on.

`spec.policyOverrides` rules sit on top of the secure-RBAC defaults that
`[oslo_policy] enforce_new_defaults = true` turns on (see
[Design decisions](./index.md#design-decisions)). Each override replaces the
one rule it names, and every other rule keeps its new default. A rule written
for the legacy `creator` role, such as `secrets:get: rule:admin_or_creator`,
grants a non-admin user nothing until the `creator` role is assigned in
Keystone. Neither the operator nor the ControlPlane assigns it.

The defaults grant `secret:get` and `secret:delete` to the bare `admin` role, so
a user holding `admin` on any project reads the metadata of and deletes secrets
in every project. An override that ties those two rules to the secret's project
also stops the cinder service user's key-delete fallback, which reaches the
volume owner's secret only through that term.

The catalog check re-runs on update only when one of its inputs changed
(`spec.extraConfig` or `spec.openStackRelease`), so an unrelated edit such as a
replica change cannot retroactively reject a CR whose `extraConfig` a
regenerated catalog has since invalidated.

The validating webhook also holds `spec.openStackRelease` to a release floor,
a rule with no schema counterpart because the floor moves with the operator
version. A value below `2026.1`, the oldest OpenStack release this operator
version supports, is rejected on create and whenever an update changes it, with
`must be 2026.1 or later: this operator version no longer supports OpenStack
releases below 2026.1`. An update that keeps a stored value below the floor is
admitted with a warning, so an unrelated edit never blocks the resource:
`spec.openStackRelease "2025.2" is below 2026.1, the oldest OpenStack release
this operator version supports; the unchanged value is admitted, but the
operator renders the 2026.1 configuration for it. Set spec.openStackRelease to
2026.1 or later.`

`spec.podDisruptionBudget` sets the budget of the API PodDisruptionBudget
(see [PodDisruptionBudgetSpec](../keystone/keystone-crd.md#poddisruptionbudgetspec)). A CEL rule on
the block, repeated by the validating webhook, admits exactly one of
`minAvailable` and `maxUnavailable`. Two rules are webhook-only: each value
must be an integer of zero or more or a percentage from `0%` to `100%`, and
the budget must allow one voluntary eviction at the lower replica bound,
`spec.autoscaling.minReplicas` while it is set and `spec.deployment.replicas`
otherwise. An update that lowers either below what the budget tolerates is
rejected.

## Status

| Field | Description |
| --- | --- |
| `conditions` | List-map keyed by `type`; see the [reconciler reference](./barbican-reconciler.md#conditions) for the vocabulary |
| `observedGeneration` | The `.metadata.generation` last reconciled |
| `endpoint` | The Barbican API URL: `https://{gateway.hostname}` when a gateway is set, otherwise the cluster-local Service URL. It is the same value the rendered `[DEFAULT] host_href` carries, so what barbican advertises in its API links and what the CR reports are one value |
| `installedRelease` | The OpenStack release whose schema is currently installed, promoted to `spec.openStackRelease` after a successful db-sync |
| `installedImage` | The `spec.image` reference that migrated the schema `installedRelease` names, recorded once the db-sync and db-index Jobs have both completed. A digest carries no parseable release, so without this field a `spec.openStackRelease` bump that left `spec.image` untouched would run no migration and still promote `installedRelease`; the release gate compares against it to refuse that transition. While it lags a promoted `installedRelease`, the gate also compares the image of the completed `{name}-db-sync` Job |
| `targetRelease` | The `spec.openStackRelease` a release bump is converging to. Stamped when the gate accepts the bump, cleared once `installedRelease` equals the spec release; empty in steady state |
| `projectedSecretStores` | The attached, credential-ready stores the last valid projection rendered into `barbican.conf`, in section order. A store dropping out of this set is what a detach is detected against |
| `projectedSecretStoreHosts` | The server URLs that same projection resolved. The NetworkPolicy egress set of an invalid projection is widened from this record and never re-derived from the live store specs, since `spec.openBao.server.url` is mutable and only scheme-checked |

While `spec.suspend` is `true`, `conditions` also holds `Suspended=True` with
reason `ReconciliationSuspended`, and the operator removes it once the field is
cleared. `Suspended` is never aggregated into `Ready`, which keeps the value of
the last full pass. See [Suspension](./barbican-reconciler.md#suspension).

The status carries no `upgradePhase`. Barbican runs no expand-migrate-contract
phase machine: its migrations apply in one `barbican-manage db upgrade` pass,
and the release rules the phased flow enforces on its way in (no downgrades, no
multi-release jumps) are checked by the release gate before any Job runs. See
[Database](./barbican-reconciler.md#database).

## Sub-Resource Naming Convention

Operator-managed sub-resources (Deployment, Service, PodDisruptionBudget,
HorizontalPodAutoscaler, NetworkPolicy, HTTPRoute, and the MariaDB
`Database`/`User`/`Grant`) use the bare CR name with no suffix, matching the
keystone convention. A Barbican CR named `barbican` in the `openstack` namespace
is therefore reachable in-cluster at
`http://barbican.openstack.svc.cluster.local:9311`, since the Service DNS name
is the CR name.

The content-addressed and derived resources are the exceptions:

| Resource | Name | Notes |
| --- | --- | --- |
| Config Secret | `{name}-config-<hash>` | Immutable, content-hashed `barbican.conf` and `barbican-api-paste.ini` (plus `policy.yaml` when applicable); 3 historical retained. A Secret rather than a ConfigMap, because the rendered `barbican.conf` carries the vault plugin's `approle_role_id` and barbican reads one configuration file |
| DB-connection Secret | `{name}-db-connection` | Derived pymysql DSN, stable name |
| DB-sync Job | `{name}-db-sync` | `barbican-manage db upgrade` |
| DB-index Job | `{name}-db-index` | Inline SQLAlchemy script that builds the `c5c3_<table>_project_id_deleted_created_at` indexes. The plain form holds for every admissible name; an inherited name that would push it past 63 characters collapses onto a hash |
| DB-clean CronJob | `{name}-db-clean` | `barbican-manage db clean`, projected on every Barbican. The plain form holds for every admissible name; an over-long inherited name collapses onto a hash |

The managed store's name determines its AppRole credentials Secret's name; see
[Retained Artefacts](./barbican-secret-store-crd.md#retained-artefacts).

## Example

```yaml
apiVersion: barbican.openstack.c5c3.io/v1alpha1
kind: Barbican
metadata:
  name: barbican
  namespace: openstack
spec:
  openStackRelease: "2026.1"
  deployment:
    replicas: 3
  image:
    repository: ghcr.io/c5c3/barbican
    tag: "2026.1"
  database:
    clusterRef:
      name: openstack-mariadb
    database: barbican
    secretRef:
      name: barbican-db
  cache:
    clusterRef:
      name: openstack-memcached
  keystoneEndpoint: http://keystone.openstack.svc.cluster.local:5000/v3
  serviceUser:
    secretRef:
      name: barbican-keystone
```

The CR reaches `Ready` once a `BarbicanSecretStore` attached to it is
credential-ready and marked `isDefault`; until then the API Deployment is not
created at all, because barbican resolves its secret store at process start and
exits when none is configured.
