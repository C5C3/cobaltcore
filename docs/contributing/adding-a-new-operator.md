---
title: Adding a New Operator
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Adding a New Operator

This checklist captures everything a new service operator (e.g. Horizon)
touches beyond its own `operators/<op>/` module. The generic controller
scaffolding lives in `internal/common`. A new operator uses that scaffolding
and the remainder is a finite list of build, CI, and configuration tasks
enumerated per operator.

## Shared packages to consume

Build the operator on the shared scaffolding.
The keystone operator is the reference consumer for most packages listed (for
`pysettings` it is the horizon operator, for `lifecycle` the glance operator).

| Package | Provides |
| --- | --- |
| `internal/common/lifecycle` | `Service[T,S]`, the driver of one reconcile pass ([Lifecycle stages](../reference/operator-contracts.md#lifecycle-stages)) |
| `internal/common/types` | Shared CRD spec types (`DatabaseSpec`, `CacheSpec`, `GatewaySpec`, `ImageSpec`, `DeploymentSpec`, `AutoscalingSpec`, `NetworkPolicySpec`, `LoggingSpec`, `ServiceUserSpec`, ...) with their CEL rules, `Default()` methods and `ServiceUserSpec.WithDefaults`, which the defaulting webhook and the reconciler both resolve |
| `internal/common/naming` | Label keys and `CommonLabels`/`SelectorLabels`, the workload naming convention (and the cross-service endpoint contract, see below); the sub-resource name is the bare CR name, so each operator keeps its own one-line helper |
| `internal/common/reconcile` | Table-driven pipeline (`Step`/`RunPipeline`), parallel groups (`ParallelStep`/`RunParallelGroup`), non-short-circuiting sequential groups (`RunSequentialGroup`), `ShortestRequeue`, `SetAggregateReady`, the no-op-skipping `UpdateStatus`, `EnsureFinalizer` and `RemoveFinalizer` (which ends the pass on a 404 and requeues after `RequeueNextPass` on a 409), `SweepRemoteChildren` (the remote-children teardown of a CR on a target cluster), the shared requeue constants (`RequeueDeploymentPolling`/`RequeueSecretPolling`/`RequeueNextPass`), `GateSuspend` (the `spec.suspend` gate and its `Suspended` condition), the `Skeleton[T,S]` controller-skeleton glue (Ready aggregation, with `RequireCurrentGeneration` for the generation-aware mode, status write, `MarkFailed`, parallel-group), and `ProjectChild`/`DeleteOrphanedChild` for orchestrating operators that project child CRs |
| `internal/common/conditions` | `SetCondition` (a `LastTransitionTime`-preserving upsert), `GetCondition`, `IsReady`, `AllTrue` (status only), and the generation-aware `IsReadyAt`, `IsTrueAt`, `AllTrueAt` and `Observe` |
| `internal/common/watch` | `CRUpdatePredicate` for the `For(...)` watch, `SecretToOwnersMapper` + `RegisterSecretNameIndex`, `StoreRefFanOut` (enqueues only the CRs whose effective `spec.secretStoreRef` matches a changed cluster-scoped `ClusterSecretStore` or namespaced `SecretStore`), `ClusterRefMapper` (database-cluster reference to owning CRs), `ParentRefIndexer`/`RegisterParentRefIndex` (the satellite parent-reference index), `SatelliteToParentMapper`/`ParentToSatellitesMapper`/`SecretToParentsViaSatellitesMapper` (the three satellite event mappers) |
| `internal/common/satellite` | Satellite-CRD mechanics: `ResolveParentChildren` (parent Get plus target-cluster resolve, holding the pass on the satellite's gate condition), `SectionProjected`/`SecretNameForVolume`/`SectionPresent` (projection observation through the parent's Deployment), `Collect` (sort-skip-gate-default collection); `GlanceBackend` is the reference consumer, and Keystone's satellite controller stays in the keystone operator by design |
| `internal/common/bootstrap` | `Run`/`ManagerConfig` manager bootstrap and the `SetupOptions` its `SetupFunc` receives (register the reconcilers under `opts.Controllers`, the webhooks under `opts.Webhooks`), `NewScheme` scheme assembly (client-go baseline first, then the per-operator extras), `ControllerOptions` (concurrency + tuned rate limiter), `DetectOperatorNamespace` |
| `internal/common/instrumentation` | Sub-reconciler duration/error metrics; declare a `NewSubReconcilerInstrumenter("<op>_operator", conditionTypes)` in the operator and pass its bound `Instrument` method to the reconcile pipeline, then register it from a `RegisterMetrics()` wired into `main.go` (registration returns an error instead of panicking) |
| `internal/common/deployment` | SSA ensure primitives, `BuildWorkload`/`BuildService` (shared pod-template and Service assembly), `BuildDaemonSet`/`EnsureDaemonSet` for node-level workloads, `RestrictedSecurityContext` beside the `CapabilitySecurityContext`/`PrivilegedSecurityContext` escapes, PDB/HPA builders, `ReconcileHPA` flow, replica normalization, pod-default helpers |
| `internal/common/apply` | The SSA apply primitives under every ensure helper: `EnsureObject` (owner-referenced), `EnsureObjectIfChanged` (the same for a kind the operator may get, skipping a no-op apply) and `EnsureUnownedObject` |
| `internal/common/networkpolicy` | `Ensure`/`Delete`, the auto-derived egress rules (`DNSEgressRule`/`DatabaseEgressRule`/`CacheEgressRule`/`CacheEgressPorts`), `IngressPeers`, and the three-path `Reconcile` flow with the fail-closed empty-ingress guard |
| `internal/common/gateway` | `IsGVKAvailable` CRD probe, HTTPRoute builder/acceptance/ensure/delete over the shared `GatewaySpec`, and the three-path `ReconcileHTTPRoute` flow |
| `internal/common/secrets` | ESO primitives, `OpenBaoClusterStoreName`, per-CR store-ref resolution (`EffectiveStoreRef`, `IsStoreRefReady`, `ESOSecretStoreRef`, `PushSecretStoreRefs`), the `GateSyncedSecret` ladder, the `GateStoreReady` store-ref gate and `GateCredential`/`GateCredentials` condition-reporting loop |
| `internal/common/validation` | Shared webhook validators (DB/cache XOR, dynamic-credentials rule, cron parse, TSC selector, PriorityClass lookup), `AttachedSiblings` (the List-and-filter skeleton the cross-CR sibling rules share), `ExtraOptions` with `ExtraOptionsRules`/`DefaultExtraOptionKeyPattern` (the extraOptions validator), `HasControlChars` |
| `internal/common/webhook` | `NoopDeleteValidator` (the never-invoked `ValidateDelete` embed for webhooks that guard create and update only) |
| `internal/common/database`, `internal/common/cache` | MariaDB CR apply, `BuildDatabase`/`BuildUser`/`BuildGrant` provisioning builders, host/port/username resolution, pymysql DSN + TLS params + rollout digest, memcache server resolution; plus the reconcile flows layered on top: `ReconcileProvision` (cluster gate + Database/User/Grant ensure + Dynamic-credentials skip, `AdditionalDatabaseNames` for a block's extra schemas), `ReconcileSyncJobs` (db-sync + schema-check via the parameterized `JobSetParams` table, `InstalledRelease` tracking), `ReconcileConnectionSecret` + `ConnectionEnvVar`/`ConnectionSecretName` (derived `<name>-db-connection` Secret + DSN digest), and the finalizer cleanup `FinalizeOwnedResources`/`FinalizeOwnedInstance`, which deletes only the MariaDB CRs the owner controls |
| `internal/common/rotation` | Split-compute-write credential rotation: `EnsureStagingSecret`, `CommitStaged`/`CommitSpec`, `EnsureRBAC`, `CompletedAt`/`ObserveAge`, `BuildCronJob`/`CronJobParams` |
| `internal/common/tls` | `EnsureCertificate` for cert-manager Certificate objects |
| `internal/common/release` | OpenStack release parsing and upgrade/downgrade classification |
| `internal/common/healthcheck` | `HTTPDoer` seam, probe-error classifier, TTL probe cache, the shared timing constants, the `ReconcileProbe` flow, and `ScheduleReprobe`, which a new operator's `Sync` hook calls after `RunPipeline` so a Ready CR re-probes its API when the probe-cache entry expires |
| `internal/common/job` | `RunJob`/`RunJobWithRerunKey`/`EnsureCronJob`/`DeleteCronJob`, the `BuildMigrationJob` skeleton, and the at-most-once `RecordJobTerminalState` recorder |
| `internal/common/config` | oslo INI rendering + immutable-ConfigMap lifecycle (`CreateImmutableConfigMap`/`CreateImmutableSecret`, `PruneImmutableConfigMaps`/`PruneImmutableSecrets` with an `InUse` pin, and `InUseLookup` over `JobReferences`/`PodReferences` for that pin), the extraConfig overlay (`MergeDefaults`) with owned-key health tracking (`OwnedKey`, `FindOwnedOverrides`, `RecordExtraConfigHealth`), the option-catalog machinery (`ParseOptionCatalog`, `MustParseEmbeddedCatalogs`, `CatalogExemptions`, `KeyExemptionsFromRegistry`, and `OptionCatalog.ValidateOverrides`, which turns catalog findings into admission errors and warnings), and `CheckNoControlChars`/`IsControlCharError` (the typed `ControlCharError` guard renderers run on assembled sections); see the design decisions below for non-INI services |
| `internal/common/keystoneauth` | `[keystone_authtoken]` section rendering without the password (`Section`) plus the `OS_KEYSTONE_AUTHTOKEN__PASSWORD` env-var injection (`PasswordEnvVar`) |
| `internal/common/policy` | oslo policy handling: `LoadPolicyFromConfigMap`, `RenderPolicyYAML`, `MergePolicies`, `ValidatePolicyRules` |
| `internal/common/plugins` | Paste-pipeline and middleware/plugin config rendering for services with a paste-deploy stack |
| `internal/common/pysettings` | Python-settings rendering for non-INI services (Django `local_settings.py`); see the design decisions below |
| `internal/common/testutil/envtest` | envtest bootstrap, `BuildScheme`, `CommonExternalSchemes`, `CommonFakeCRDDirs`, `StartManagedEnvTest`, `SetupEnvTestWithCRDs` (webhook-less), `SetupUnstartedManager`, and `Operator` (an operator's CRD and webhook paths, sibling CRDs and controller schemes, with the `Setup`, `SetupNoWebhook`, `SetupWithController` and `SetupMinimal` setups) |
| `internal/common/testutil` | Contract checks every operator runs: `AssertOperatorDashboard` (the Grafana dashboard against the registered metrics), `AssertRemoteChildKindsRegistered` (the remote child kinds against the binary's scheme), `AssertChartAdmitsServiceTargetPort` (the chart's NetworkPolicy egress hook against a Service target port); `testutil/multicluster` adds `AssertSetupFailsOnUnprobeableKinds` for the optional-kind probes |

A second database block on one CR passes a derived instance name (`<cr>-api`)
to `ReconcileProvision`, `ReconcileConnectionSecret` and `FinalizeOwnedInstance`, so
it gets its own Database, User, Grant and `<cr>-api-db-connection` Secret from
the naming convention alone. It reaches its own config section through
`ConnectionEnvVarForSection`; placement's `placement_database` section is the
consumer to copy. `ReconcileConnectionSecret` returns a second DSN digest, which
the operator threads into the pod-template hash annotation beside the first.
Extra schemas on the same SQL user go in `AdditionalDatabaseNames`, which ensures
one more Database per schema and, in `Static` credentials mode, one more Grant on
that user. The db-sync Job stays a single Job. It chains both commands in one
`SyncCommand` (the glance chain in `glanceJobSetParams`,
`operators/glance/internal/controller/reconcile_database.go`) and carries both
connection env vars in `JobSetParams.Env` (the two-entry env in
`neutronJobSetParams`, `operators/neutron/internal/controller/reconcile_database.go`). The
block's OpenBao engine role is one row of `SERVICE_TENANTS` in
`deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh`.

## Lifecycle and configuration contracts

Copy Glance and meet each contract on
[Operator Contracts](../reference/operator-contracts.md): drive the pass with
`lifecycle.Service`, aggregate `Ready` with `RequireCurrentGeneration: true`,
delete MariaDB CRs with `database.FinalizeOwnedResources`, and project from the
ControlPlane with the helpers its inventory names. Beyond that page:

- Drop per-CR metrics and probe-cache entries in `OnNotFound` and `Finalize`.
- Ship `spec.suspend` with a `Suspended` printer column in the first release.
- Sort every map the render iterates, because the content hash names the
  revision, and mark `Rejected` the owned keys an override would weaken or the
  environment overrides.
- Name a credential digest annotation `<service>.c5c3.io/<credential>-hash`.
- Test the hooks, not the shared ordering (`lifecycle_test.go`), and run the
  integration tests through the production controller registration, as
  `operators/glance/internal/controller/integration_test.go` does.

## Residual touch list

Everything below is still enumerated per operator. Work through it top to
bottom when scaffolding `operators/<op>/`:

- **`go.work`:** add `./operators/<op>`; keep the Go directive and the
  controller-runtime/k8s.io dependency versions in lockstep with the other
  modules (see [Dependency Management](./dependency-management.md)).
- **`operators/<op>/vendor.json`:** run `make nix-lock` after the module
  builds and commit the file. The flake builds `<op>-operator-image` for every
  `operators/<op>/go.mod` and needs no edit
  ([Operator images](../reference/ci-cd/nix-image-build.md#operator-images)).
- **`Makefile`:** append the operator to the `OPERATORS ?=` list; every
  build/test/generate/lint target iterates it, provided the chart lives at
  `operators/<op>/helm/<op>-operator/`.
- **Helm chart:** scaffold `operators/<op>/helm/<op>-operator/` consuming the
  `operator-library` chart: every shared manifest (deployment, certificate,
  service, serviceaccount, rolebindings, PDB, ServiceMonitor,
  webhook-configuration) is a one-line `include`; per-operator content is
  `Chart.yaml`, `values.yaml`, the `<op>-operator.rbacRules` and
  `<op>-operator.webhookRbacRules` helpers, and the helm-unittest suite. Each
  read a webhook performs is declared with a `+kubebuilder:rbac` marker ending
  in `roleName=<op>-webhook` beside the webhook, and `make sync-helm-rbac`
  turns those markers into `templates/_webhook-rbac-rules.tpl`, the
  ClusterRole of a `webhook.standalone` release.
- **Option catalog** (oslo-INI services only): map the service to its
  upstream oslo-config-generator config in `hack/gen-option-catalog.sh`, add
  it to the service loops of the `gen-option-catalogs` and
  `verify-option-catalogs` Makefile targets, and commit the generated
  per-release catalogs under `operators/<op>/api/v1alpha1/catalogs/` with a
  `go:embed` accessor. The validating webhook checks `spec.extraConfig`
  against these catalogs; both targets need docker and the published service
  images.
- **`.github/ci-filters.yaml` and `.github/workflows/ci.yaml`:** add three paths
  filters to `ci-filters.yaml`: `<op>` for `operators/<op>/**`, `tests_e2e_<op>`
  for the operator's suites, and, when the operator ships a service image,
  `image_<op>` for `images/<op>/**` and `patches/<op>/**`. The resolver reads a
  filter by its name, so no other line wires it. Then add the operator to
  `ALL_OPERATORS` in `ci.yaml`, and to `SERVICE_OPERATORS` when it has a service
  image.
  The unit and integration test matrices, the e2e matrix and the
  `build-e2e-images` build set are all derived from those lists, so none of them
  needs editing. `tests/unit/ci/change_classes_wiring.bats` fails when a step
  is missed, and `SERVICE_OPERATORS` is pinned to the keys in
  `releases/*/source-refs.yaml` that name an operator in `ALL_OPERATORS`, so a
  service image landing a phase before its operator stays out of the list until
  the operator is added.
- **`.github/workflows/build-images.yaml`:** nothing to do for the operator
  image: it is a flake attribute, which the CI workflow builds. A new service
  image is an `images/<service>/image.nix` over `nix/lib/service-image.nix`,
  built from the locks `make nix-lock` writes under `nix/locks/`
  ([Nix Image Build](../reference/ci-cd/nix-image-build.md)). It needs three
  edits in the `changes` job: a `svc_<service>` paths filter, its
  `FILTER_svc_<service>` env line, and the name in `ALL_SERVICES`. The build
  matrix itself still follows `releases/*/source-refs.yaml`.
  `tests/unit/ci/build_images_services_lockstep.bats` fails when one of the
  three is missed.
- **`.github/workflows/cleanup-images.yaml`:** nothing to do. The GHCR
  cleanup jobs build their matrix from `hack/ci-generate-cleanup-matrix.sh`,
  which reads `images/` and `operators/`, so a new operator picks up its
  retention coverage from the directory you already created. The
  service-parity audit asserts the generator emits `<op>-operator` and
  `<op>`.
- **`.codecov.yml`:** add the five per-operator flag blocks, `unit-<op>`,
  `integration-<op>`, `e2e-<op>`, `chaos-<op>` and `tempest-<op>`, and the
  `unit-<op>` and `integration-<op>` names to the `flags` of the project and
  patch statuses. The `e2e-`, `chaos-` and `tempest-` flags only report; the
  components section auto-scales via `operators/*` globs.
- **Dashboards:** ship `operators/<op>/dashboards/<op>-operator.json` with a
  `dashboard_test.go` that calls `testutil.AssertOperatorDashboard`. It checks
  that the JSON parses, carries the panel set, and references only metrics the
  operator registers. Only the keystone dashboard is staged into the kind
  Prometheus stack; no deploy change is needed.
- **Tests:** `operators/<op>/internal/testutil/envtest_setup.go` declares a
  `commonenvtest.Operator` with the module directory, any sibling CRDs, and the
  external schemes the reconciler registers. It re-exports the operator's
  setups as `Setup<Op>EnvTest`, `Setup<Op>EnvTestNoWebhook` and
  `Setup<Op>EnvTestWithController`. `main_test.go`, `setup_probe_test.go` and
  `chart_networkpolicy_test.go` call the shared contract checks listed above.
  E2E suites live under `tests/e2e/<op>/` (one directory per feature,
  mirroring `tests/e2e/keystone/`), plus at least one chaos suite under
  `tests/e2e-chaos/`.
- **Deploy stack:** a flux HelmRelease under `deploy/bases/operators/releases/`
  with the matching kind-overlay suspend patch, plus the literal lists in
  `hack/deploy-infra.sh` (the un-suspend step and the ServiceMonitor toggle)
  and the target tuple in `hack/refresh-operator-image-digests.sh`. An
  operator missing from the un-suspend list wedges the ControlPlane cache
  sync.
- **Docs:** a CRD reference and reconciler reference under
  `docs/reference/<op>/`, wired into the sidebar in `docs/.vitepress/sidebar.ts`,
  a row for every CR in the inventory of
  [Operator Contracts](../reference/operator-contracts.md#inventory), and, for a
  user-facing option, a guide under `docs/guides/<op>/` per the
  [guide conventions](./guide-conventions.md), plus a naming-convention test in
  `tests/unit/docs/` (discovered by glob, so nothing fails while it is
  missing).

## Design decisions the shared scaffolding encodes

Five cross-service decisions were settled as the scaffolding grew. New
operators inherit them:

- **Cross-service endpoint discovery is convention-based.** Consumers derive a
  service URL from the naming convention (`internal/common/naming`):
  `http://<name>.<namespace>.svc.cluster.local:<port>` over the Service, which
  is named after the CR itself. Keystone publishes `Status.Endpoint` for human
  consumers only; no machine consumer reads it, and no status-based resolve
  helper or cross-CR watch exists. If a new operator needs endpoint shapes the
  convention cannot express, add the helper when that need arises.
- **Periodic maintenance belongs to the operator, from the first release
  on.** OpenStack services expect somebody to run their housekeeping
  commands on a schedule: `glance-manage db purge`,
  `keystone-manage trust_flush`, cache pruning, expiry sweeps. A package
  deployment answers that with a cron entry on a controller node; a
  Kubernetes deployment has no such place, so a task the operator does not
  project as a CronJob never runs at all, silently: the workload stays
  Ready, every probe passes, and the only symptom is a table or a cache
  that keeps growing. Model each task in the spec (`spec.dbPurge` on
  Glance, `spec.trustFlush` on Keystone), project it from a sub-reconciler
  via `internal/common/job`'s `EnsureCronJob`, and give it a `<Task>Ready`
  condition that reports the result of the newest terminal run. Scaffold this
  with the operator: the first
  CronJob added later also has to bound `metadata.name`, since Kubernetes
  caps a CronJob name at 52 characters and an immutable field can only be
  bounded on create. Otherwise CRs admitted before the limit may collide on a
  hash-collapse fallback in the controller.
- **Non-INI configuration rendering gets its own package.**
  `internal/common/config` renders oslo INI only and stays that way. A service
  that renders Python settings (e.g. Horizon's Django `local_settings.py`)
  gets a separate shared renderer package for Python output.
  `internal/common/pysettings` now exists, implemented
  with its first consumer, the horizon-operator.
- **Multi-workload operators.** An operator may project more than one kind of
  Deployment. Every non-API pod template then takes its own
  `app.kubernetes.io/component` value from `naming.ComponentLabels`, and both
  the API Service and the API PodDisruptionBudget select on `component=api`, so
  a scheduler or a maintenance pod stays out of both. Cinder is the reference:
  one CR owns four Deployment kinds (the API, the scheduler, one
  `cinder-volume` per backend, and `cinder-backup`) beside the `db-purge` and
  `service-remove` pods. An operator shaped that way narrows its selectors on
  the first pass, because no unlabelled pod of its own predates the component
  key. `tests/e2e/cinder/maintenance-endpoint-isolation` checks the result
  against the endpoints controller.
- **Satellite finalizers.** A satellite whose detach needs work inside the
  parent gets a finalizer of its own: the satellite controller adds it, and a
  sub-reconciler of the parent releases it, since the database and the workload
  belong to the parent. `CinderBackend` is the reference, held by
  `cinder.openstack.c5c3.io/service-remove`. The release runs in stages, one
  pass each. The backend's `cinder-volume` Deployment is deleted first, because
  a running service re-registers itself every few seconds. The delete uses
  foreground propagation: a background delete makes the Deployment NotFound
  while its pods still run. A later pass finds the Deployment gone and runs a
  `service-remove` Job, tolerating exit code 2.
  The backend's projected Secrets are swept, and the finalizer goes last.
  `Owns(&batchv1.Job{})` on the parent's controller is what wakes the next
  stage once that Job finishes. See
  [Detaching a backend](../reference/cinder/cinder-backend-crd.md#detaching-a-backend).

## Node-level workloads

Service operators normally project API Deployments onto nodes selected by the
scheduler. A node-level workload works differently: the OVN chassis (issue
#903) runs one pod per node, needs kernel access the Restricted posture forbids,
and reads part of its configuration from the node. Issues #903 and #905
implement against the rules below.

### Container posture

`RestrictedSecurityContext` stays the posture for every API Deployment, Job and
CronJob, guarded by the `pod-security-restricted` suites under
`tests/e2e/<op>/`. `internal/common/deployment` has two escapes beside it,
added with the OVN chassis (#903), and a container takes the weaker one that
still works:

- `CapabilitySecurityContext(caps...)` keeps the Restricted fields and adds
  named capabilities. `ovn-controller` needs `NET_ADMIN`; `ovs-vswitchd` also
  needs `SYS_NICE` to raise its polling-thread priority. `ovsdb-server` needs no
  capability and stays Restricted.
- `PrivilegedSecurityContext()` is for a container that cannot run any other
  way: the `SYS_MODULE` init container that loads modules from the host's
  module tree, and the metadata agent, which reaches into `/run/netns`.

A DaemonSet that uses either one lives in a namespace labelled
`pod-security.kubernetes.io/enforce: privileged`. On a target cluster the label
comes from the access chart's `privilegedNamespaces` value, which also gates the
`daemonsets` grant, and which gives the chassis a namespace of its own: without
PodSecurity enforcement, `create` on a workload there reaches node root, so
nothing else may be placed in it. See
[Target Clusters](../reference/target-clusters.md) for what that costs. On a kind
devstack no label is needed: PodSecurity admission defaults to the `privileged`
level there, so an unlabelled namespace admits the pods as they are.

### Per-node values

Identity the kubelet already knows comes through the downward API: `NODE_NAME`
from `spec.nodeName`, `NODE_IP` from `status.hostIP`. An init container applies
it before the daemon starts.

```bash
ovs-vsctl set open . external_ids:hostname="$NODE_NAME" external_ids:ovn-encap-ip="$NODE_IP"
```

A value that depends on cluster state the pod cannot see (the gateway role, the
bridge mappings derived from node labels) travels in a ConfigMap. The operator
renders one per chassis, `<name>-nodes`, with a key per selected node holding
that node's `SYSTEM_ID=`, `GATEWAY=`, `BRIDGE_MAPPINGS=` and `ENCAP_TYPE=` as
shell assignments. The pod mounts it as a volume at `/etc/ovn-chassis/nodes`,
and the init container sources the key named after its own node.

Nothing in the pod calls the API server for this, so it needs no Role: the OVN
image carries no HTTP client to make the call with. A changed value reaches a
running pod anyway, because the kubelet refreshes a mounted ConfigMap within its
sync period.

Stable identity, the OVN `system-id`, must persist across pod restarts, so the
operator stores it in the same namespaced per-node object and reads it back on
the next pass. A Node annotation would be the other candidate, and it is the
wrong one: writing it needs `patch` on `nodes`, Kubernetes cannot narrow that
verb to one annotation key, and the labels and taints it carries with it are
enough to lift `node-role.kubernetes.io/control-plane:NoSchedule` and put a
privileged chassis pod on the control-plane node. The access chart therefore
grants `nodes` read-only and has no `patch` opt-in at all. The chassis pod holds
no cluster-scoped grant of its own either, and the chart grants it no ClusterRole
or ClusterRoleBinding write.

### Placement and teardown

A DaemonSet placed on a target cluster is a remote child like any other. It
carries the ownership labels described under "Ownership and teardown on the
target" in [Target Clusters](../reference/target-clusters.md), so the
placed-namespace sweep reclaims it when the owning CR goes away.

### CI substrate

`KIND_CONFIG=hack/kind-config-multinode.yaml` on `make deploy-infra` brings up
one control-plane node plus two workers. The default single-node config binds
the same host ports, so only one of the two clusters can exist on a host at a
time. `WITH_OVN_KERNEL_MODULES=true` makes `hack/deploy-infra.sh` load
`openvswitch` and `geneve` on the host first; the `setup-e2e-infra` action
threads the flag through for CI. Which of those a job may block on is settled in
[Kernel-module-dependent suites](../reference/ci-cd/ci-workflow.md#kernel-module-dependent-suites).
