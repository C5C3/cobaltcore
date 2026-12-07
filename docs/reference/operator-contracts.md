---
title: Operator Contracts
quadrant: operator
---

# Operator Contracts

Every controller builds on `internal/common`. This page states the resulting
contracts and where each controller departs from them. Glance is the reference
consumer; a new operator follows
[Adding a New Operator](../contributing/adding-a-new-operator.md#lifecycle-and-configuration-contracts).

## Inventory

A CR that names a target cluster also carries the
`openstack.c5c3.io/remote-children` finalizer, and its target condition reports
`TargetClusterUnavailable` while the cluster does not resolve. Short finalizer
names below carry the `<service>.openstack.c5c3.io/` prefix.

| CR | Pass driver | `spec.suspend` | `Ready` | Target condition | Own finalizer: cleanup |
| --- | --- | --- | --- | --- | --- |
| Keystone, Glance, Placement, Barbican, Neutron, Cinder, Nova | `lifecycle.Service` | yes | current generation | `SecretsReady` | `<service>.openstack.c5c3.io/finalizer`: delegated MariaDB cleanup; Keystone adds `openbao-finalizer`, the confirmed OpenBao backup purge |
| Horizon, OVNCentral | `lifecycle.Service` | yes | current generation | `SecretsReady`, OVNCentral `TLSReady` | none |
| NeutronMetadataAgent | `lifecycle.Service` | no | current generation | `ChassisReady` | none; the remote sweep also reaps its shared-secret copies |
| GlanceBackend, CinderBackupBackend | `internal/common/satellite` | no | current generation | `CredentialsReady` | none; the parent drops it from its projection |
| CinderBackend | `internal/common/satellite` | no | current generation | `CredentialsReady` | `service-remove`: confirmed `cinder-volume` removal ([Detaching a backend](./cinder/cinder-backend-crd.md#detaching-a-backend)) |
| BarbicanSecretStore | `internal/common/satellite` | no | current generation | `CredentialsReady` | remote only, while the parent projects onto a target: deletes the AppRole Secret |
| KeystoneIdentityBackend | own controller: its domain has a Keystone lifecycle | no | current generation, ignoring pass errors | n/a | `identitybackend`: confirmed de-projection and domain deletion policy |
| OVNChassis | hand-wired: installs a finalizer inside the pipeline | no | current generation | `CentralReady` | `fabric-frrconfigurations`: delegated FRRConfiguration delete |
| NovaCompute | hand-wired: the drain runs pipeline steps | no | current generation | `NovaReady` | `compute-drain`: confirmed node drain and compute-service delete |
| [ControlPlane](./c5c3/controlplane-reconciler.md) | hand-wired | yes | current generation | the failing step's | `c5c3.io/orc-teardown`: ordered teardown; remote once any target resolves |
| KeystoneService, the seven [order kinds](./c5c3/keystone-orders-reconciler.md#the-shared-scaffold) | hand-wired; orders share `reconcileOrder` | no | status only, KeystoneService current generation | n/a | `c5c3.io/<kind>-teardown`: confirmed while the ControlPlane exists, abandoned after |
| CredentialRotation; SizingProfile, SecretAggregate | hand-wired; no controller | no | n/a | n/a | none |

The ControlPlane gates each service with `deferUntilPrerequisitesReady` and
applies Keystone, Glance, Placement, Barbican, Neutron, Cinder and Nova through
`ProjectChild` and `serviceChildProjection`. It writes Horizon with
`CreateOrUpdate`, because the WebSSO and multi-domain blocks depend on the live
child, and only reads OVNCentral. `singleDBCredentialTarget` derives the DB
credential of the one-database services; Keystone and Nova build their own.

## Lifecycle stages

`lifecycle.Service.Reconcile` (`internal/common/lifecycle`) runs one pass:

1. Read the CR; `NotFound` runs `OnNotFound`.
2. Deletion before suspension, only while a finalizer of this controller is
   held: `Finalize`, then `Sweep`. An unresolved target requeues after 15 s;
   after `AbandonAfter` (5 minutes) both hooks get a nil client and abandon.
3. `GateSuspend` sets `Suspended=True` and ends the pass, touching nothing else.
4. Resolve the target, then install the service finalizers and the remote one,
   one per pass. A resolve failure installs none.
5. Run `Sync`, the `RunPipeline` table, until the first requeue or error, then
   aggregate `Ready`, set `status.observedGeneration` and write a changed status,
   also after an error. A 409 requeues after 1 s.

The hand-wired controllers keep this order. A second ControlPlane in a namespace
is held before any finalizer; the order kinds admit the order before their
finalizer and skip a cluster that no longer resolves.

## Configuration

An oslo-INI render (the seven services, NeutronMetadataAgent, NovaCompute)
resolves each key from the lowest layer up:

1. Operator defaults from the typed spec and dependencies; `RenderServiceINI`
   lets them win over plugin sections.
2. `spec.extraConfig`, merged key by key (`config.MergeDefaults`).
3. `[oslo_policy] policy_file`, injected after the merge for `policyOverrides`.
4. `OS_<GROUP>__<OPTION>` variables for the database connection, transport URL
   and service-user password, which override the file.

The ControlPlane merges its global blocks under the per-service ones
([Merge semantics](../guides/advanced-configuration.md#merge-semantics)); sizing
resolves base profile, `SizingProfile`, then `spec.sizing`. OVN takes no
free-form configuration; Horizon's flat Django settings may not collide with a
typed block. An `OwnedConfigKeys` entry marked `Rejected` is refused at
admission, any other owned-key override sets `ExtraConfigHealthy=False`, and the
webhook validates against the release's option catalog
([Admission checks](../guides/advanced-configuration.md#admission-checks)). The
reconciler resolves the same spec defaults as the defaulting webhook
(`ServiceUserSpec.WithDefaults`, `EffectiveLogging`).

| Situation | Behavior |
| --- | --- |
| Webhook rejection | Nothing is stored; the workloads are untouched |
| Dependency not ready | The step's condition turns `False` (`WaitingFor…`, `…NotReady`) and requeues; ControlPlane services wait for `KeystoneReady` (Keystone for `InfrastructureReady`), Neutron also `OVNReady`, Nova also `PlacementReady` |
| Render read fails, or no valid satellite projection | No new revision; the workload keeps its last working configuration (`ConfigError`) |
| Optional API absent | `GatewayAPINotInstalled` or `VPANotInstalled` when needed, `NotRequired` otherwise |
| Release downgrade | `DowngradeNotSupported` |

## Cleanup

| Policy | Released | Used by |
| --- | --- | --- |
| Confirmed | after the effect is observed | NovaCompute, CinderBackend, KeystoneIdentityBackend, the OpenBao purge (forced after 5 minutes), KeystoneService and orders while their ControlPlane exists |
| Delegated | once deletes are accepted | MariaDB `Database`/`User`/`Grant`, the [remote sweep](./target-clusters.md#ownership-and-teardown-on-the-target), FRRConfigurations |
| Abandoned | with a `RemoteChildrenAbandoned` event | targets unresolved past `AbandonAfter`, a BarbicanSecretStore without a recorded cluster, KeystoneService and orders after their ControlPlane |
| Garbage collection | no finalizer | local children with an owner reference |

MariaDB cleanup is delegated because waiting for the schema drop deadlocks on the
pods' connections (`database.FinalizeOwnedInstance`). Controllers delete only the
CRs they control, none for a brownfield database; Keystone releases at once, the
others hold one more pass after they issue a delete.

## Ready aggregation

`reconcile.Skeleton` sets `Ready` from the listed sub-conditions: all `True` at
`metadata.generation` with no pass error in current-generation mode
(`NotAllReady` names the first failing one), all `True` at any generation in
status-only mode. Every persisted pass sets `status.observedGeneration`, which
therefore means the spec was seen, not converged.

## Condition freshness

- `IsReady`/`AllTrue` read status alone, for foreign conditions such as MariaDB's
  and OpenBao's; `IsReadyAt`/`IsTrueAt`/`AllTrueAt`/`Observe` add the generation.
- Every condition a sub-reconciler writes carries the CR's generation, a step
  that fails before the aggregation flips its own with `MarkFailed`, and
  `Suspended` and `ExtraConfigHealthy` stay out of the aggregation.
- A suspended CR keeps its last `Ready`; setting `spec.suspend` changes the
  generation, so the ControlPlane reports `WaitingFor<Service>` until resume.
- The ControlPlane counts a child's `Ready` and its own prerequisites only at the
  current generation; orders and KeystoneService read `AdminCredentialReady` alone.
- Parents gate satellites on `CredentialsReady`, never `Ready`: at the current
  generation for Glance and Barbican, status alone for Cinder.

## Rollout, reload and immutable settings

| Change | Effect | Mechanism |
| --- | --- | --- |
| Rendered configuration | Rollout | Content-hashed immutable ConfigMap or Secret name in the pod template |
| Rendered configuration, db-sync Job | Re-run after the previous Job finishes | The Job mounts the hashed revision; `job.RunJob` re-creates it on a changed pod-template hash |
| Credential in the environment | Rollout | Digest annotation such as `glance.c5c3.io/authtoken-hash` |
| Keystone Fernet and credential keys, Secrets mounted without `subPath` | Reload | The kubelet refreshes the files |
| Keystone admin password | Bootstrap Job re-runs | Rerun key is the password digest |
| Any change while suspended | None | Applied on resume |
| Old config revisions | Pruned once the workloads run the new one | The three newest stay, none once their feature is gone; `PruneOptions.InUse` (`config.InUseLookup`) keeps what a Job still mounts, and only in Nova, NovaCompute and the Glance backends Secret what a live pod mounts. Horizon, NeutronMetadataAgent and the Keystone federation Secrets pin nothing and rely on the rollout gate |
| `spec.targetClusterRef` ([Target Clusters](./target-clusters.md)), satellite parent and `type`, identity-backend domain, secret-store mountpoint and mode, `centralRef`, `chassisRef`, `novaRef`, order and KeystoneService identity | Immutable | Re-create the CR |
| `spec.openStackRelease` below the floor | Rejected unless unchanged | `validation.OpenStackReleaseFloor` |
