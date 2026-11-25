---
title: Barbican Operator
quadrant: operator
---

# Barbican Operator

The Barbican operator deploys and manages the OpenStack Key Manager service as
a Kubernetes-native workload. It is the fifth service operator built on the
shared scaffolding the Keystone operator established (`internal/common`, the
`operator-library` Helm chart, the parameterized operator image), after
Keystone, Horizon, Glance, and Placement.

Barbican keeps secret metadata in its own MariaDB schema and hands the secret
material itself to a secret-store plugin. That store is modeled out-of-band as
a [`BarbicanSecretStore`](./barbican-secret-store-crd.md) CR attached through
`spec.barbicanRef`, the same inverted attachment `GlanceBackend` uses, so a
store is added or replaced without editing the Barbican CR. Phase 1 ships one
store type, `OpenBao`.

## Design decisions

The v1 operator resolves the onboarding decisions as follows:

- **No message bus.** The rendered config carries `[queue] enable = false`. The
  only workload the operator projects is the API Deployment: there is no
  `barbican-worker` consumer behind the queue, and no retry or keystone-listener
  daemon either. The queue only moves asynchronous order processing to such a
  worker, so with none deployed an enabled queue would leave orders pending
  instead of failing them. The key is therefore operator-owned, and an
  `extraConfig` override of it is reported through `ExtraConfigHealthy`.
- **Secure-RBAC policy defaults on.** The rendered config carries
  `[oslo_policy] enforce_new_defaults = true` for every Barbican, which replaces
  Barbican's legacy `creator`/`observer`/`audit` rules with its secure-RBAC
  defaults. Up to 2026.1 `enforce_scope` stays at Barbican's default (off) and
  can be set through `extraConfig`. oslo.policy 6.0 (2026.2) removed the option
  and always checks token scope, so the 2026.2 catalog rejects an
  `enforce_scope` override. `enforce_new_defaults` is operator-owned, and an
  `extraConfig` override of it is honored and reported through
  `ExtraConfigHealthy`. The defaults are on for Cinder's volume encryption
  (decision D9a of issue [#979](https://github.com/C5C3/cobaltcore/issues/979)).
  Under the legacy rules the member creating a volume's key needs the `creator`
  role, which nothing assigns, and the cinder service user's project-scoped
  key-delete fallback fails. The new rules also let the bare `admin` role act
  across projects: `secret:get` and `secret:delete` accept `admin` held on any
  project, so its holder reads the metadata of and deletes secrets in every
  project, while `secret:decrypt` and `secret:put` still require the secret's
  own project. The cinder fallback passes only through that term, because its
  token is scoped to the service user's project, never to the volume owner's.
- **One OpenBao store per Barbican.** The vault plugin reads its server URL,
  its AppRole and its mount from the process-global `[vault_plugin]` section,
  which every store in one `barbican.conf` shares. A second OpenBao store would
  not get a second server: both `[secretstore:<name>]` sections would resolve to
  the same plugin configuration and whichever rendered last would decide where
  the other one's secrets are written. `validateSiblingOpenBaoUniqueness` in
  `operators/barbican/api/v1alpha1/barbicansecretstore_webhook.go` rejects the
  second store at admission, and the aggregation step carries the fail-closed
  backstop for a CR that reached etcd without the webhook
  (`SecretStoresReady=False / MultipleOpenBaoStores`).
- **No upgrade phase machine.** The CR has no `upgradePhase` status field. A
  release bump runs the one `{name}-db-sync` Job, which chains nothing:
  `barbican-manage db upgrade` is a single alembic upgrade to head that applies
  every pending revision in one pass. Status tracks the release through
  `installedRelease`, `installedImage`, and `targetRelease`, the same posture
  the Placement operator uses. Upgrade paths stay sequential and a downgrade is
  refused before any Job runs. The `{name}-db-index` Job that follows db-sync
  builds the operator's list-query indexes outside Alembic and is no migration
  phase.
- **Config mounted at `/etc/barbican`.** Barbican accepts no `--config-dir` and
  resolves both of its startup files by name: oslo.config loads `barbican.conf`
  from its fixed search path, and the API app looks `barbican-api-paste.ini` up
  the same way. `/etc/barbican` is the one directory that can carry either, so
  the rendered config Secret mounts as that whole directory
  (`barbicanConfigDir` in `operators/barbican/internal/controller/reconcile_config.go`)
  and shadows the image's own copy. The db-sync Job and the clean-up CronJob
  mount it at the same path and therefore pass no `--config-file`. The db-index
  Job carries the same mount, though its script reads only the connection URL.
- **The clean-up CronJob is projected after config is ready.** Barbican never
  hard-deletes: deleting a secret, container, or order flips its row to deleted,
  so the tables grow for the lifetime of the deployment. After a
  credential-ready default store produces config, the operator projects the
  `{name}-db-clean` CronJob. `spec.dbClean` controls its retention window,
  schedule, extra passes, batch size and pause, and suspension. If cleanup is
  suspended or runs keep failing, soft-deleted rows continue to accumulate.

## Owned resources

The figure under
[Owned Resources](../keystone/keystone-reconciler.md#owned-resources) of the
Keystone operator draws the baseline this list follows: serving objects, config
and Secrets, Jobs and CronJobs.

For a Barbican CR named `{name}` the operator manages:

| Resource | Name | Purpose |
| --- | --- | --- |
| Deployment | `{name}` | The Barbican API pods (port 9311) |
| Service | `{name}` | ClusterIP in front of the API pods on port 9311 |
| PodDisruptionBudget | `{name}` | The budget [`spec.podDisruptionBudget`](../keystone/keystone-crd.md#poddisruptionbudgetspec) sets; unset, `minAvailable: 1` (or `maxUnavailable: 1` at a lower replica bound of one, which is the HPA's `minReplicas` while `spec.autoscaling` is set); the selector excludes Job pods |
| HorizontalPodAutoscaler | `{name}` | Only when `spec.autoscaling` is set |
| NetworkPolicy | `{name}` | Only when `spec.networkPolicy` is set |
| HTTPRoute | `{name}` | Only when `spec.gateway` is set |
| Secret | `{name}-config-<hash>` | Immutable, content-hashed `barbican.conf` and `barbican-api-paste.ini` (plus `policy.yaml` when applicable; 3 historical retained) |
| Secret | `{name}-db-connection` | Derived pymysql DSN, consumed via `OS_DATABASE__CONNECTION` |
| Job | `{name}-db-sync` | Schema migration (`barbican-manage db upgrade`) |
| Job | `{name}-db-index` | The list-query indexes on `secrets`, `orders` and `containers`, built after each db-sync |
| CronJob | `{name}-db-clean` | The recurring `barbican-manage db clean` sweep |
| MariaDB `Database` / `User` / `Grant` | `{name}` | Managed mode only (`spec.database.clusterRef`); a brownfield database is left alone |

The AppRole credentials Secret of a managed store, `<store>-approle`, is owned
by its `BarbicanSecretStore` and not by the Barbican; see
[Retained Artefacts](./barbican-secret-store-crd.md#retained-artefacts).

## Reference pages

- [Barbican CRD](./barbican-crd.md): the full `spec`/`status` contract
- [BarbicanSecretStore CRD](./barbican-secret-store-crd.md): the attached
  secret store, its credentials, and its conditions
- [Controller Events](./barbican-events.md): the Kubernetes events the two
  controllers emit
- [Reconciler Architecture](./barbican-reconciler.md): the sub-reconciler
  pipeline, conditions, and requeue semantics
