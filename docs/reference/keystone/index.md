---
title: Keystone Operator
quadrant: operator
---

# Keystone Operator

The Keystone operator deploys and manages the OpenStack Identity Service as a
Kubernetes-native workload. It is the reference implementation for CobaltCore
OpenStack service operators. Horizon, Glance, Placement, Barbican, Neutron,
Cinder, Nova, and the OVN layer under Neutron reuse its CRD layout,
sub-reconciler chain, webhooks, finalizers, and instrumentation patterns.

This page is a feature catalogue and entry point. Each item links to the
in-depth reference doc for that area.

## Lifecycle and Reconciliation

The figure shows the pipeline one pass runs.
[Reconciliation Flow](./keystone-reconciler.md#reconciliation-flow) lists every
entry with its condition and its requeue interval.

![The sub-reconciler pipeline of the Keystone operator. A pass runs its entries one after another and ends at the first that returns a requeue or an error: Secrets, DatabaseTLS, DBConnectionSecret, IdentityBackends, Config, a parallel group of FernetKeys, CredentialKeys and NetworkPolicy, then Database, PolicyValidation, Deployment, an unnamed prune step, a second parallel group of HTTPRoute, HealthCheck, HPA, VPA, Bootstrap and TrustFlush, and PasswordRotation. Every member of a group starts, and the group returns the shortest requeue. Each step sets one condition; DBConnectionSecret and Config report through SecretsReady, and the prune step has none of its own. DBConnectionSecret hands the hash of the database connection to Deployment, IdentityBackends hands on the name of the domains Secret and the federation projection, Config hands on the name of the ConfigMap, and Deployment sets status.endpoint, which HealthCheck waits for. The early exit and the full pass both end in the status write, which aggregates Ready from the sub-conditions and writes the status only when it changed.](../../diagrams/service-reconciler-pipeline.svg)

- **Sub-reconciler chain.** A pipeline of sub-reconcilers: Secrets →
  DatabaseTLS → DBConnectionSecret → IdentityBackends → Config → FernetKeys /
  CredentialKeys / NetworkPolicy → Database → PolicyValidation → Deployment →
  HTTPRoute / HealthCheck / HPA / VPA / Bootstrap / TrustFlush →
  PasswordRotation. Each reports through a typed sub-condition that aggregates
  into `Ready`. See [Reconciler Architecture](./keystone-reconciler.md).
- **Two parallel groups.** FernetKeys, CredentialKeys and NetworkPolicy run
  concurrently via `errgroup`, and so do HTTPRoute, HealthCheck, HPA, VPA,
  Bootstrap and TrustFlush, to cut tail latency on cold reconciles.
- **Two finalizers, three on a target cluster.**
  `keystone.openstack.c5c3.io/finalizer` deletes the MariaDB `Database`,
  `User` and `Grant`; the OpenBao finalizer gates deletion on ESO `PushSecret`
  cleanup so Fernet/credential key backups in OpenBao stay consistent. A
  Keystone with `spec.targetClusterRef` also carries
  `openstack.c5c3.io/remote-children`, which sweeps the children that carry
  ownership labels in place of an owner reference.
- **Watch-driven reactivity.** Field-indexed `Secret` watches and a
  `PushSecret` name-match mapper with a predicate wake the workqueue when
  relevant fields change, filtering out ESO status-only sync updates.

## CRD Surface

- **Comprehensive spec.** Image, database, cache, fernet, credentialKeys,
  passwordRotation, trustFlush, bootstrap, federation, middleware, plugins,
  policy overrides, autoscaling, networkPolicy, gateway, uwsgi, logging,
  free-form `extraConfig`, a `deployment` block grouping the pod-level knobs
  (replicas, resources, rollout `strategy`, graceful-termination timings,
  topologySpreadConstraints, priorityClassName, nodeSelector, tolerations,
  affinity), and a `jobs` block that sizes, prioritizes and places every Job
  and CronJob.
- **Status with sub-conditions.** Sixteen typed sub-conditions plus
  `installedRelease`, `targetRelease`, `upgradePhase`, and `endpoint`.
  `Ready`, `Endpoint`, and `Release` appear as `kubectl get keystones`
  printer columns.
- **Validating + Defaulting webhooks.** CEL validation rules enforced by the
  API server (database/cache exclusivity, autoscaling targets, replica/key
  minimums, graceful-termination invariants) plus defaults injected by the
  webhook for replicas. Container resources and the graceful-termination
  fallbacks resolve when the reconciler renders the pod (see
  [Resource defaults](./keystone-crd.md#resource-defaults)).
- **Stable API resource naming.** The API Deployment and Service use the CR
  name with no `-api` suffix. With `spec.gateway` configured,
  `status.endpoint` uses `spec.bootstrap.publicEndpoint` when set and
  otherwise uses the Gateway hostname. Without a Gateway, it reports the
  cluster-local Service DNS name.

See [CRD API Reference](./keystone-crd.md) and
[Controller Events](./keystone-events.md).

## Identity Backends (LDAP/AD, OIDC, and SAML)

- **Attachable identity-backend CRD.** One `KeystoneIdentityBackend` CR
  describes an LDAP/AD domain or an OIDC or SAML federation backend. Attach
  it to Keystone with `spec.keystoneRef`.
- **Dedicated controller + keystone-side projection.** The backend
  controller owns finalization, domain provisioning (Manage/Adopt), and the
  per-backend conditions. The Keystone sub-reconciler projects LDAP
  configuration into a content-hashed domains Secret mounted by the
  Deployment and keystone-manage Jobs/CronJobs. It projects OIDC/SAML
  configuration into the federation Secret and sidecar.
- **Safety rails.** The `Default` domain is never external, domain names
  are unique per Keystone, and `deletionPolicy: Retain|Delete` (Retain
  default) governs managed-domain teardown. Adopted domains are always
  retained. For LDAP backends, `readOnly` forces write options off.

See [KeystoneIdentityBackend CRD](./identity-backend-crd.md) and the
[LDAP Domain Backend guide](../../guides/keystone/ldap-domain-backend.md).

## Encryption Key Management

- **Fernet token keys.** Per-CR CronJob with configurable schedule and
  `maxActiveKeys`; rotation script delivered via ConfigMap.
- **Credential keys.** Same rotation model, but each rotation is automatically
  followed by a `credential_migrate` step.
- **In-place key rotation, no rollout.** The operator replaces the data of the
  key Secret and the kubelet projects it into the running pods. The pod
  template carries no hash of the key Secrets. Its one hash annotation,
  `keystone.c5c3.io/db-connection-hash`, rolls the Deployment when the database
  connection string changes: a Dynamic credential or a new database route.
- **OpenBao backup via ESO PushSecret.** Keys are mirrored to OpenBao for
  disaster recovery; staging Secrets are owner-referenced for cache eviction
  on rotation.
- **Watch-driven backup finalizer.** A PushSecret watch filters status-only
  updates and reduces the ESO-adoption polling delay from up to 15 seconds
  to watch-event latency.

See the [Key Rotation Guide](../../guides/keystone/keystone-key-rotation.md).

## Database Lifecycle

- **Managed mode via mariadb-operator.** Operator emits
  `Database`/`User`/`Grant` CRs and waits for the upstream MariaDB cluster
  to report health before running `db_sync`.
- **Schema drift detection.** A read-only schema-check Job runs after
  `db_sync` and fails the reconcile if the database schema deviates from
  the expected Alembic head. See
  [Schema Drift Detection](./keystone-schema-drift-detection.md).
- **Preflight for an existing Keystone.** `hack/keystone-preflight.py` reads
  a Keystone that CobaltCore OpenStack does not run, stops when its release or
  schema differs from the ControlPlane's, and maps its configuration to
  ControlPlane fields. See [Keystone Preflight](./keystone-preflight.md).
- **Expand-migrate-contract upgrades.** When `spec.image.tag` advances to a
  new OpenStack release, the operator drives phased database migrations
  while keeping the API available. Sequential-only upgrade paths; patch
  revisions skip migration entirely. See
  [Upgrade Flow](./keystone-upgrade-flow.md).
- **oslo.config env-var overrides.** Database credentials and other runtime
  values are injected via `OS_<GROUP>__<OPTION>` env vars. Credential rotation
  therefore does not require a ConfigMap re-render.
- **Optional database TLS.** `spec.database.tls` enables encrypted MariaDB
  connections up to `verify-full`, with a cert-manager-issued client
  certificate in managed mode and a dedicated `DatabaseTLSReady`
  sub-condition. See the
  [Database TLS guide](../../guides/keystone/enable-keystone-database-tls.md).

## Networking and Exposure

- **Cluster-internal Service.** ClusterIP, named port, stable DNS at
  `<name>.<namespace>.svc.cluster.local:5000`.
- **Gateway API integration.** Optional `HTTPRoute` rendered from
  `spec.gateway`; presence of `gateway.networking.k8s.io/v1` is detected at
  startup via the manager's `RESTMapper` and the watch is registered only
  when the CRD is installed. `status.endpoint` reflects the Gateway hostname.
- **Per-CR NetworkPolicy.** Auto-derived egress allows DNS, the Kubernetes
  API, database, and cache traffic, plus federation IdP ports when configured.
  Configure ingress sources and additional egress rules in the CR.
- **Operator NetworkPolicy.** Chart-level, default-off, opt-in hardening of
  the operator pod itself with fail-closed render guards. See
  [Operator NetworkPolicy](./keystone-operator-networkpolicy.md) and the
  [enablement guide](../../guides/keystone/enable-keystone-operator-networkpolicy.md).

## Observability

- **Active HTTP health check.** An injectable HTTP client probes the
  cluster-local Keystone `/v3` Service URL and drives the `KeystoneAPIReady`
  condition.
- **Kubernetes Events.** The [Controller Events](./keystone-events.md)
  reference catalogues key lifecycle transitions such as bootstrap,
  `db_sync`, upgrade phases, key generation, and Deployment rollout.
- **Prometheus metrics + ServiceMonitor.** Reconcile duration, per-condition
  error counts, key rotation age, db_sync outcomes and duration.
  Contract-tested against this catalogue. See
  [Operator Metrics](../keystone-operator-metrics.md) and the
  [enablement guide](../../guides/keystone/enable-keystone-operator-metrics.md).

## Day-2 Operations

- **Bootstrap Job.** Idempotent `keystone-manage bootstrap` establishing the
  admin project/user/role, region and public endpoint.
- **Trust flush CronJob.** Optional periodic cleanup of expired trust
  delegations.
- **Admin password rotation.** Manual rotation at the OpenBao source with a
  digest-gated bootstrap re-run, plus an optional in-cluster scheduled
  rotation CronJob via `spec.passwordRotation`. See the
  [rotation](../../guides/keystone/keystone-admin-password-rotation.md) and
  [scheduled rotation](../../guides/keystone/keystone-admin-password-scheduled-rotation.md)
  guides.
- **Policy validation.** `oslopolicy-validator` Job blocks rollouts on
  invalid policy overrides.
- **Graceful-termination knobs.** `terminationGracePeriodSeconds`,
  `preStopSleepSeconds`, and rollout `strategy` exposed on the CR with
  webhook-enforced invariants.
- **HPA lifecycle.** HPA is created when `spec.autoscaling` is set, removed
  when cleared, with CPU and/or memory targets.
- **Topology spread + PriorityClass.** Defaults include a zone-spread
  constraint and preferred hostname anti-affinity. The webhook checks that
  a referenced PriorityClass exists.
- **ConfigMap rotation pruning.** Stale `<name>-config-<hash>` ConfigMaps
  are pruned once every API replica runs the current revision, keeping the
  current revision and the three newest before it for fast rollback, plus any
  revision an unfinished Job or a CronJob template still mounts.

## Owned resources

The figure groups what the operator creates for one Keystone CR and what it
only reads. [Owned Resources](./keystone-reconciler.md#owned-resources) lists
every object with the condition it exists under and names what each workload
mounts.

![What one Keystone resource creates, in four groups inside a frame of owned objects, and what it only reads. Serving: the Deployment, the Service and the PodDisruptionBudget, and with their spec fields a HorizontalPodAutoscaler, a VerticalPodAutoscaler, a NetworkPolicy and an HTTPRoute. Config and Secrets: the immutable config ConfigMap, the Fernet and credential key Secrets with a PushSecret each, the db-connection Secret, and with their spec fields the domains Secret, the federation Secret, the database client Certificate with its Secret, and the MariaDB Database, User and Grant. One-shot Jobs: db-sync, schema-check and bootstrap, the policy validation Job, and the three Jobs of a release upgrade. CronJobs: the two key rotations with a ServiceAccount, a Role, a RoleBinding and a staging Secret each, the trust flush, and with its spec field the admin password rotation with its staging Secret, its push source Secret and its PushSecret. The Deployment mounts the ConfigMap and the key Secrets and reads the database URL from the db-connection Secret. Every Job mounts the ConfigMap, the keystone-manage CronJobs mount the ConfigMap and the key Secrets, and each rotation CronJob patches only its staging Secret. Read and not owned: the database credentials Secret, the admin password Secret, the policy ConfigMap, the MariaDB cluster, the secret store, the Gateway, the ClusterIssuer of the database CA and the identity backends. Every owned object carries an owner reference to the Keystone; on a target cluster ownership labels take its place.](../../diagrams/service-owned-resources.svg)

## Where to go next

- New to the operator? Start with the [Quick Start](../../quick-start.md).
- Running it in production? Read
  [Day 2 Operations](../../guides/day-2-operations.md),
  [Observability & Diagnostics](../../guides/observability.md), and
  [Multi-Tenant Deployment](../../guides/multi-tenant-deployment.md).
- Diving into the code? Begin with
  [Reconciler Architecture](./keystone-reconciler.md) and follow the links
  into the individual sub-reconcilers.
